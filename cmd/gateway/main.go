// Command gateway is the Varroa Connection Gateway. It terminates mTLS/gRPC
// connections from mite sidecars and bridges each CommandStream to the NATS
// bus. It does not reconcile controllers — that is the operator's job.
//
// The gateway loads the shared CA from the varroa-ca Secret (created by the
// operator), connects to NATS, and starts the mite gRPC server. Inbound mite
// messages are published to mite.<ns>.<name>.in; operator messages published
// to mite.<ns>.<name>.out are forwarded to the live stream.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/bootsecret"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/ca"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/logging"
	mitesrv "github.com/varroaci/varroa-jenkins/internal/mite"
	"github.com/varroaci/varroa-jenkins/internal/pgdial"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
)

func main() {
	busURL := flag.String("bus-url", "", "NATS bus URL (defaults to nats://localhost:4222)")
	busUser := flag.String("bus-user", "gateway", "NATS bus username")
	busPassFile := flag.String("bus-pass-file", "", "Path to NATS bus password file (overrides BUS_PASSWORD env)")
	busCAFile := flag.String("bus-ca-file", "", "Path to NATS bus CA certificate file")
	grpcPort := flag.Int("grpc-port", 9090, "gRPC listen port for mite connections")
	verifyPort := flag.Int("verify-port", 9092, "HTTP listen port for apikey verify endpoint")
	gatewayEndpoint := flag.String("gateway-endpoint", "", "Gateway endpoint returned to mites on Register (e.g. gateway.varroa.svc.cluster.local:9090)")
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFormat := flag.String("log-format", "text", "Log format: text, json")
	flag.Parse()

	level, err := logging.ParseLevel(*logLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --log-level %q: %v\n", *logLevel, err)
		os.Exit(1)
	}
	logger := logging.New(level, *logFormat, os.Stderr).With("binary", "gateway")
	slog.SetDefault(logger)

	cluster, err := bus.ClusterFromEnv()
	if err != nil {
		logger.Error("invalid cluster name", "error", err)
		os.Exit(1)
	}
	logger.Info("cluster identity", "cluster", cluster)

	_ = os.Setenv("VARROA_SERVICE_NAME", "varroa-gateway")
	telemetryShutdown := telemetry.InitTelemetry(context.Background())
	if !telemetry.Disabled() {
		logger = telemetry.LogHandler(logger)
		slog.SetDefault(logger)
	}
	defer func() {
		if err := telemetryShutdown(context.Background()); err != nil {
			logger.Warn("telemetry shutdown failed", "error", err)
		}
	}()

	// --- Bus connection ---
	if *busURL == "" {
		if u := os.Getenv("VARROA_BUS_URL"); u != "" {
			*busURL = u
		}
	}

	// Bus credentials: the file path is the production form because it is
	// re-read on every reconnect and so follows a rotated Secret; the env var
	// is the fallback for local runs with no mounted file.
	busCfg := bus.Config{
		Username:    *busUser,
		CAFile:      *busCAFile,
		InboxPrefix: "_INBOX_gateway",
		Logger:      logger,
	}
	if *busPassFile != "" {
		busCfg.PasswordFile = *busPassFile
	} else {
		busCfg.Password = os.Getenv("BUS_PASSWORD")
	}
	busConn, err := bus.Connect(*busURL, busCfg)
	if err != nil {
		logger.Error("failed to connect to bus", "error", err)
		os.Exit(1)
	}
	defer busConn.Close()
	meterProvider := otel.GetMeterProvider()
	if err := busConn.RegisterMetrics(meterProvider.Meter("varroa-gateway"), "gateway"); err != nil {
		logger.Warn("failed to register bus metrics", "error", err)
	}
	// JetStream replica count for KV buckets and the imperative command stream
	// (from the NATS cluster size, clamped 1..3 by the chart). Hive-mode
	// gateways read the core's replica count via this env. Values < 1 are clamped
	// to 1 by SetReplicas.
	busConn.SetReplicas(jetStreamReplicasFromEnv())
	logger.Info("connected to NATS bus", "url", busConn.NATSConn().ConnectedUrl(), "jetStreamReplicas", busConn.Replicas())

	// --- CA: the gateway needs the operator's CA to verify mite certs. ---
	operatorNamespace := controller.ResolveOperatorNamespace(logger)
	var k8sClient kubernetes.Interface
	if cs := newK8sClientset(); cs != nil {
		k8sClient = cs // assign only a non-nil pointer: a nil *Clientset in an interface is not nil
	}
	certAuth, err := loadGatewayCA(context.Background(), k8sClient, operatorNamespace,
		os.Getenv("VARROA_ALLOW_EPHEMERAL_CA") == "true", caSecretWaitTimeout, caSecretPollInterval, logger)
	if err != nil {
		logger.Error("failed to load the CA", "namespace", operatorNamespace, "error", err)
		os.Exit(1)
	}

	// --- Token signer (shared with operator via CA private key) ---
	tokenSigner := mitesrv.NewTokenSigner(certAuth.BootstrapHMACKey())

	// --- gRPC server ---
	endpoint := *gatewayEndpoint
	if endpoint == "" {
		if ep := os.Getenv("VARROA_GATEWAY_ENDPOINT"); ep != "" {
			endpoint = ep
		}
	}

	// Include the gateway endpoint hostname as a SAN so that mite TLS clients
	// can verify the server certificate against the advertised DNS name.
	var extraSANs []string
	if endpoint != "" {
		host, _, err := net.SplitHostPort(endpoint)
		if err != nil {
			logger.Warn("gateway SplitHostPort failed, using full endpoint as SAN", "error", err, "endpoint", endpoint)
			host = endpoint
		}
		if host != "" {
			extraSANs = append(extraSANs, host)
		}
	}

	// --- Bus handler ---
	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 5*time.Minute)
	if err != nil {
		logger.Error("failed to create snapshot KV", "error", err)
		os.Exit(1)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, bus.PresenceTTL)
	if err != nil {
		logger.Error("failed to create presence KV", "error", err)
		os.Exit(1)
	}
	// --- Activity publisher (mode-agnostic, publishes to activity.* subjects) ---
	actPub := activity.NewPublisherFromEnv(os.Getenv, cluster, busConn, activity.AckedOptions{
		Logger: logger, Meter: meterProvider.Meter("varroa-gateway"), Component: "gateway"})
	defer actPub.Close(activity.CloseTimeout)

	handler, err := mitesrv.NewBusHandler(meterProvider, cluster, busConn, snapshotKV, presenceKV, actPub)
	if err != nil {
		logger.Error("failed to create the mite stream handler", "error", err)
		os.Exit(1)
	}
	defer handler.Close()
	handler.SetIdentityRelay(os.Getenv("VARROA_SECRETS_ENGINE") == "1")
	handler.AgentTasks = os.Getenv("VARROA_AGENT_TASKS") == "1"

	srv := mitesrv.NewServer(certAuth, tokenSigner, handler, extraSANs...)
	srv.ServerEndpoint = endpoint
	// Cross-replica bootstrap-token single-use. Bucket TTL must be >= the 15m
	// token TTL (minted in controller_controller.go) so consumed entries outlive
	// their token before evicting. EnsureKV does not retro-update the TTL of a
	// bucket created by an earlier deployment (same caveat as the buckets above).
	// Unlike the buckets above this one is non-fatal: without it the server
	// falls back to its per-replica in-memory store.
	consumedKV, err := busConn.EnsureKV(bus.KVConsumedTokensBucket, 16*time.Minute)
	if err != nil {
		logger.Warn("failed to create consumed-token KV; cross-replica bootstrap single-use disabled, per-replica in-memory store in effect", "error", err)
	} else {
		srv.SetConsumedTokenStore(mitesrv.NewKVConsumedStore(consumedKV, logger))
	}
	logger.Info("gateway using bus transport for mite streams", "endpoint", endpoint)

	// --- Blob store (build-log externalization) ---
	// Opened unconditionally so a postgres-mode misconfiguration (a DSN
	// with no blob URL) is caught at startup, not on the first log chunk.
	recordStoreDSN := os.Getenv("VARROA_RECORDSTORE_DSN")
	var recordStorePool *pgxpool.Pool
	if recordStoreDSN != "" {
		p, err := pgdial.NewPool(context.Background(), recordStoreDSN)
		if err != nil {
			logger.Error("failed to open record store pool", "error", err)
			os.Exit(1)
		}
		recordStorePool = p
		defer recordStorePool.Close()
	}
	logStore, err := openGatewayBlobStore(context.Background(), recordStoreDSN, os.Getenv("VARROA_BLOBSTORE_URL"), recordStorePool)
	if err != nil {
		logger.Error("failed to open blob store", "error", err)
		os.Exit(1)
	}
	// The failed-trigger record rides the builds stream, which exists only
	// with a record store. The blob store is the one signal that is true
	// exactly then: the chart gives the gateway VARROA_RECORDSTORE_DSN only
	// in postgres blob mode, and VARROA_BLOBSTORE_URL in every mode. A
	// discriminator read from the DSN is therefore false on an s3-mode
	// install, which would acknowledge every failed trigger with no record.
	// A gateway with no record store gets neither variable, and records
	// nothing.
	handler.SetRecordStoreEnabled(logStore != nil)
	if logStore != nil {
		handler.SetLogStore(logStore, logPendingBytesFromEnv(), logFinalizeWaitFromEnv(), runOwnerCacheSizeFromEnv())
		// The listener reads the owner cache that SetLogStore installs, so
		// it starts after that call and before the gateway serves.
		if err := handler.WatchOwnerMoves(); err != nil {
			logger.Error("failed to subscribe to the owner move signal", "error", err)
			os.Exit(1)
		}
		logger.Info("gateway log writer enabled")
	}

	// --- Start gateway ---
	port := flagOrEnv("VARROA_GATEWAY_PORT", fmt.Sprintf("%d", *grpcPort))
	listener, err := net.Listen("tcp", net.JoinHostPort("", port))
	if err != nil {
		logger.Error("failed to listen", "error", err)
		os.Exit(1)
	}

	// Separate metrics listener on the next port (gRPC port + 1)
	if !telemetry.Disabled() {
		metricsPort := *grpcPort + 1
		metricsListener, err := net.Listen("tcp", fmt.Sprintf(":%d", metricsPort))
		if err != nil {
			logger.Warn("failed to start metrics listener", "port", metricsPort, "error", err)
		} else {
			metricsMux := http.NewServeMux()
			metricsMux.Handle("/metrics", telemetry.MetricsAuthMiddleware(promhttp.Handler()))
			metricsMux.Handle("/healthz", telemetry.HealthzHandlerWithBus(busConn.Connected))
			go func() {
				_ = http.Serve(metricsListener, metricsMux)
			}()
		}
	}

	// --- Verify endpoint ---
	var verifyServer *http.Server
	verifyPortStr := flagOrEnv("VARROA_VERIFY_PORT", fmt.Sprintf("%d", *verifyPort))
	kclient, err := controller.NewClientsetClient()
	if err != nil {
		logger.Warn("verify endpoint disabled: failed to create clientset", "error", err)
	} else {
		// *ClientsetClient implements crdstore.Backend, so the same client
		// that backs the verify endpoint also backs the real CellTenantResolver
		// (design.md D14) — replacing the single-tenant placeholder with one
		// that reads Controller and Tenant placement.
		handler.SetCellTenantResolver(mitesrv.NewCellTenantResolver(kclient))

		verifier := apikey.NewVerifier(gatewayKeyStore{kclient, kclient}, operatorNamespace)
		verifyMux := http.NewServeMux()
		verifyMux.Handle("/v1/verify-apikey", apikey.VerifyHandler(verifier, logger))

		var verifySANs []string
		if endpoint != "" {
			host, _, err := net.SplitHostPort(endpoint)
			if err != nil {
				logger.Warn("SplitHostPort failed for verify SAN", "error", err, "endpoint", endpoint)
				host = endpoint
			}
			if host != "" {
				verifySANs = append(verifySANs, host)
			}
		}
		verifySANs = append(verifySANs, "localhost")
		verifyCert, err := certAuth.IssueServerCert(verifySANs...)
		if err != nil {
			logger.Warn("verify endpoint disabled: failed to issue cert", "error", err)
		} else {
			verifyListener, err := net.Listen("tcp", fmt.Sprintf(":%s", verifyPortStr))
			if err != nil {
				logger.Warn("verify endpoint disabled: failed to listen", "port", verifyPortStr, "error", err)
			} else {
				tlsConfig := &tls.Config{
					Certificates: []tls.Certificate{verifyCert},
					MinVersion:   tls.VersionTLS13,
				}
				verifyServer = &http.Server{
					Handler:   verifyMux,
					TLSConfig: tlsConfig,
				}
				tlsListener := tls.NewListener(verifyListener, tlsConfig)
				go func() {
					logger.Info("verify endpoint listening", "port", verifyPortStr)
					if err := verifyServer.Serve(tlsListener); err != nil {
						logger.Warn("verify endpoint serve error", "error", err)
					}
				}()
			}
		}
	}

	go func() {
		logger.Info("gateway gRPC server listening", "addr", listener.Addr())
		if err := srv.GRPCServer().Serve(listener); err != nil {
			logger.Error("gRPC server error", "error", err)
			os.Exit(1)
		}
	}()
	_ = telemetryShutdown // ensure no unused warning

	// --- Wait for shutdown ---
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("gateway shutting down...")
	if verifyServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := verifyServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("verify endpoint shutdown error", "error", err)
		}
		cancel()
	}
	srv.GRPCServer().GracefulStop()
}

// flagOrEnv returns the env var value if set, otherwise the default.
func flagOrEnv(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return def
}

// jetStreamReplicasFromEnv reads VARROA_JETSTREAM_REPLICAS, defaulting to 1
// when unset or unparseable. Values < 1 are treated as 1 (SetReplicas clamps).
func jetStreamReplicasFromEnv() int {
	v := os.Getenv("VARROA_JETSTREAM_REPLICAS")
	if v == "" {
		return 1
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 1
	}
	return n
}

const (
	caSecretName         = "varroa-ca"
	caSecretWaitTimeout  = 3 * time.Minute
	caSecretPollInterval = 3 * time.Second
)

// waitForCASecret reads the operator-created varroa-ca Secret until it exists
// with both keys, or until timeout. It returns an error that wraps
// bootsecret.ErrNotFound when the last answer was not-found. A read error is
// never absence. The gateway never writes the Secret.
func waitForCASecret(ctx context.Context, k8s kubernetes.Interface, namespace string, timeout, poll time.Duration, logger *slog.Logger) (*ca.CA, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := bootsecret.Wait(ctx, k8s,
		bootsecret.Ref{Namespace: namespace, Name: caSecretName, Keys: []string{"tls.crt", "tls.key"}},
		bootsecret.Options{Poll: poll, Logger: logger})
	if err != nil {
		return nil, err
	}
	return ca.LoadCA(data["tls.crt"], data["tls.key"])
}

// loadGatewayCA returns the operator's CA. It mints an ephemeral CA only when
// the Secret is confirmed absent and allowEphemeral is set. A read error never
// mints, even with allowEphemeral.
func loadGatewayCA(ctx context.Context, k8s kubernetes.Interface, namespace string, allowEphemeral bool,
	timeout, poll time.Duration, logger *slog.Logger) (*ca.CA, error) {
	const refuse = "refusing to start with an ephemeral CA, which splits the CA and breaks mite mTLS; " +
		"set VARROA_ALLOW_EPHEMERAL_CA=true only for local work without an operator"
	if k8s != nil {
		authority, err := waitForCASecret(ctx, k8s, namespace, timeout, poll, logger)
		if err == nil {
			logger.Info("loaded existing CA from Secret", "namespace", namespace)
			return authority, nil
		}
		if !errors.Is(err, bootsecret.ErrNotFound) {
			return nil, err
		}
		if !allowEphemeral {
			return nil, fmt.Errorf("%w; %s", err, refuse)
		}
	} else if !allowEphemeral {
		return nil, fmt.Errorf("no Kubernetes client; %s", refuse)
	}
	authority, err := ca.NewCA()
	if err != nil {
		return nil, fmt.Errorf("create ephemeral CA: %w", err)
	}
	logger.Warn("using ephemeral CA (VARROA_ALLOW_EPHEMERAL_CA=true; no varroa-ca Secret found)")
	return authority, nil
}

// newK8sClientset creates a Kubernetes clientset from in-cluster config or
// kubeconfig. Returns nil if no cluster is reachable (development mode).
func newK8sClientset() *kubernetes.Clientset {
	config, err := rest.InClusterConfig()
	if err != nil {
		config, err = clientcmd.BuildConfigFromFlags("", "")
		if err != nil {
			return nil
		}
	}
	controller.TuneClientRates(config)
	cs, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil
	}
	return cs
}

// gatewayKeyStore adapts *ClientsetClient + crdstore.Backend to apikey.keyStore.
type gatewayKeyStore struct {
	client *controller.ClientsetClient
	store  crdstore.Backend
}

func (s gatewayKeyStore) GetUserCRD(ctx context.Context, name, namespace string) (*v1alpha1.User, error) {
	return crdstore.Get[v1alpha1.User](ctx, s.store, name, namespace)
}
func (s gatewayKeyStore) GetSecret(ctx context.Context, name, namespace string) (map[string][]byte, error) {
	return s.client.GetSecret(ctx, name, namespace)
}
func (s gatewayKeyStore) CreateSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error {
	return s.client.CreateSecretExclusive(ctx, name, namespace, labels, data)
}
func (s gatewayKeyStore) PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error {
	return s.client.PatchSecretData(ctx, name, namespace, data)
}
func (s gatewayKeyStore) DeleteSecret(ctx context.Context, name, namespace string) error {
	return s.client.DeleteSecret(ctx, name, namespace)
}
func (s gatewayKeyStore) ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error) {
	return s.client.ListSecrets(ctx, namespace, labelSelector)
}
func (s gatewayKeyStore) ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error) {
	return crdstore.List[v1alpha1.Group](ctx, s.store, "", "")
}
