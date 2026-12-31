// Command operator is the Varroa controller reconciler. It drives the phase
// state machine (Pending→Provisioning→Running→Connected→Failed) over the NATS
// bus. It also serves the hibernation wake interstitial over HTTP; API, gRPC,
// and OIDC remain in the BFF and Gateway tiers. Controller work is distributed
// through active/active sharding.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks/tokenendpoint"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/controller/tenantagents"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/hibernation/wakeserver"
	"github.com/varroaci/varroa-jenkins/internal/keylock"
	"github.com/varroaci/varroa-jenkins/internal/logging"
	mitesrv "github.com/varroaci/varroa-jenkins/internal/mite"
	"github.com/varroaci/varroa-jenkins/internal/preflight"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
	"github.com/varroaci/varroa-jenkins/internal/tenancy"
	"github.com/varroaci/varroa-jenkins/internal/transport"
	"github.com/varroaci/varroa-jenkins/internal/updatecenter/ucmeta"
)

var version = "dev"

func main() {
	busURL := flag.String("bus-url", "", "NATS bus URL (defaults to VARROA_BUS_URL env)")
	busUser := flag.String("bus-user", "operator", "NATS bus username")
	busPassFile := flag.String("bus-pass-file", "", "Path to NATS bus password file (overrides BUS_PASSWORD env)")
	busCAFile := flag.String("bus-ca-file", "", "Path to NATS bus CA certificate file")
	kubeconfigPath := flag.String("kubeconfig", "", "Kubeconfig path (bypasses in-cluster config)")
	oidcIssuer := flag.String("oidc-issuer", envDefault("VARROA_OIDC_ISSUER", ""), "OIDC issuer URL (for bundle variable injection)")
	oidcClientID := flag.String("oidc-client-id", envDefault("VARROA_OIDC_CLIENT_ID", "varroa"), "OIDC client ID")
	authMode := flag.String("auth-mode", envDefault("VARROA_AUTH_MODE", "oidc"), "Auth mode: oidc, local, or ldap")
	bffURL := flag.String("bff-url", envDefault("VARROA_BFF_URL", ""), "BFF URL (required when auth-mode=local or ldap, or with --local-accounts)")
	localAccounts := flag.Bool("local-accounts", envBool("VARROA_LOCAL_ACCOUNTS", false), "Accept declared local accounts beside OIDC (auth-mode=oidc only)")
	oidcClientSecret := flag.String("oidc-client-secret", envDefault("VARROA_OIDC_CLIENT_SECRET", ""), "OIDC client secret")
	oidcRedirectURL := flag.String("oidc-redirect-url", envDefault("VARROA_OIDC_REDIRECT_URL", ""), "OIDC redirect URL (for Varroa login link)")
	oidcUserClaim := flag.String("oidc-user-claim", envDefault("VARROA_OIDC_USER_CLAIM", "preferred_username,sub"), "comma-separated JWT claims for kind:User bindings")
	oidcGroupClaim := flag.String("oidc-group-claim", envDefault("VARROA_OIDC_GROUP_CLAIM", "groups"), "comma-separated JWT claims for kind:Group bindings inside Jenkins")
	defaultRead := flag.Bool("default-read", false, "Allow any authenticated user to read controllers without explicit binding")
	tenantAgents := flag.Bool("tenant-agents", envBool("VARROA_TENANT_AGENTS", false), "Reconcile Tenant agent role bindings (core install only)")
	agentTasks := flag.Bool("agent-tasks", envBool("VARROA_AGENT_TASKS", false), "Reconcile agent task role bindings and serve the agent task writes (core install only)")
	assistantConfig := flag.Bool("assistant", envBool("VARROA_ASSISTANT", false), "Serve the AssistantConfig write route and reconcile its keys and egress (core install only)")
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFormat := flag.String("log-format", "text", "Log format: text, json")
	maxConcurrent := flag.Int("max-concurrent-reconciles", envInt("VARROA_MAX_CONCURRENT_RECONCILES", 8), "Max concurrent Controller reconciles")
	shardCount := flag.String("shard-count", envDefault("VARROA_SHARD_COUNT", "256"), "Number of virtual shards for active/active controller sharding (must match across replicas)")
	wakePort := flag.Int("wake-port", envInt("VARROA_WAKE_PORT", 8082), "Hibernation wake HTTP server port")
	flag.Parse()

	var err error
	level, err := logging.ParseLevel(*logLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --log-level %q: %v\n", *logLevel, err)
		os.Exit(1)
	}
	logger := logging.New(level, *logFormat, os.Stderr).With("binary", "operator")
	slog.SetDefault(logger)
	if *wakePort < 1 || *wakePort > 65535 {
		logger.Error("invalid wake server port", "port", *wakePort)
		os.Exit(1)
	}
	wakeEnabled := envBool("VARROA_WAKE_ENABLED", true)

	var cluster string
	cluster, err = bus.ClusterFromEnv()
	if err != nil {
		logger.Error("invalid cluster name", "error", err)
		os.Exit(1)
	}
	logger.Info("cluster identity", "cluster", cluster)

	if *localAccounts && (*authMode != "oidc" || *bffURL == "") {
		logger.Error("--local-accounts needs auth-mode=oidc and --bff-url", "authMode", *authMode)
		os.Exit(1)
	}

	controllerIss, err := controllerIssuer(*authMode, *oidcIssuer, *bffURL)
	if err != nil {
		logger.Error("invalid auth configuration", "error", err)
		os.Exit(1)
	}

	if *authMode == "oidc" && strings.TrimSpace(*oidcClientSecret) == "" {
		logger.Error("VARROA_OIDC_CLIENT_SECRET must be set when auth mode is oidc (no default is provided)")
		os.Exit(1)
	}

	_ = os.Setenv("VARROA_SERVICE_NAME", "varroa-operator")
	telemetryShutdown := telemetry.InitTelemetry(context.Background())
	if !telemetry.Disabled() {
		logger = telemetry.LogHandler(logger)
		slog.SetDefault(logger)
	}
	defer func() {
		if telemetryShutdown != nil {
			if err := telemetryShutdown(context.Background()); err != nil {
				logger.Warn("telemetry shutdown failed", "error", err)
			}
		}
	}()
	// Every operator instrument reads this provider. InitTelemetry installs
	// it above, so read it only after that call.
	meterProvider := otel.GetMeterProvider()
	ledgerMetrics, err := newLedgerActionMetrics(meterProvider)
	if err != nil {
		logger.Error("failed to create ledger action metrics", "error", err)
		os.Exit(1)
	}
	heartbeatCounter, err := newClusterHeartbeatCounter(meterProvider)
	if err != nil {
		logger.Error("failed to create cluster heartbeat counter", "error", err)
		os.Exit(1)
	}

	if *busURL == "" {
		if u := os.Getenv("VARROA_BUS_URL"); u != "" {
			*busURL = u
		}
	}

	operatorNamespace := controller.ResolveOperatorNamespace(logger)
	gatewayEndpoint := os.Getenv("VARROA_OPERATOR_ENDPOINT")
	if gatewayEndpoint == "" {
		gatewayEndpoint = "varroa-varroa-gateway.varroa-system.svc.cluster.local:9090"
	}

	// --- Resource client ---
	var clientsetClient *controller.ClientsetClient
	if *kubeconfigPath != "" {
		clientsetClient, err = controller.NewClientsetClientWithKubeconfig(*kubeconfigPath)
	} else {
		clientsetClient, err = controller.NewClientsetClient()
	}
	if err != nil {
		logger.Error("failed to create clientset client", "error", err)
		os.Exit(1)
	}

	// --- CA & token signer ---
	// The CA and the mite signing key are read or created at start. A read
	// error retries and then exits; the operator never replaces a stored key.
	certAuth, miteTokenSigner, err := loadStartupSecrets(clientsetClient.Clientset(), operatorNamespace, logger)
	if err != nil {
		logger.Error("failed to load the startup Secrets; exiting so Kubernetes restarts the operator",
			"namespace", operatorNamespace, "error", err)
		os.Exit(1)
	}
	tokenSigner := mitesrv.NewTokenSigner(certAuth.BootstrapHMACKey())

	// --- NATS bus ---
	// Bus credentials: the file path is the production form because it is
	// re-read on every reconnect and so follows a rotated Secret; the env var
	// is the fallback for local runs with no mounted file.
	busCfg := bus.Config{
		Username:    *busUser,
		CAFile:      *busCAFile,
		InboxPrefix: "_INBOX_operator",
		Logger:      logger,
	}
	if *busPassFile != "" {
		busCfg.PasswordFile = *busPassFile
	} else {
		busCfg.Password = os.Getenv("BUS_PASSWORD")
	}
	busConn, err := bus.Connect(*busURL, busCfg)
	if err != nil {
		logger.Error("failed to connect to bus", "url", *busURL, "error", err)
		os.Exit(1)
	}
	defer busConn.Close()
	if err := busConn.RegisterMetrics(meterProvider.Meter("varroa-operator"), "operator"); err != nil {
		logger.Warn("failed to register bus metrics", "error", err)
	}
	// JetStream replica count for streams and KV buckets (from the NATS
	// cluster size, clamped 1..3 by the chart). Streams/KV created below and by
	// downstream consumers replicate to this count so they survive a single
	// NATS pod loss. Values < 1 are clamped to 1 by SetReplicas.
	busConn.SetReplicas(envInt("VARROA_JETSTREAM_REPLICAS", 1))
	logger.Info("connected to NATS bus", "url", *busURL, "jetStreamReplicas", busConn.Replicas())

	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 5*time.Minute)
	if err != nil {
		logger.Error("failed to ensure KV bucket", "bucket", bus.KVSnapshotBucket, "error", err)
		os.Exit(1)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, bus.PresenceTTL)
	if err != nil {
		logger.Error("failed to ensure KV bucket", "bucket", bus.KVPresenceBucket, "error", err)
		os.Exit(1)
	}
	clustersKV, err := busConn.EnsureKV(bus.KVClustersBucket, bus.ClusterEntryTTL)
	if err != nil {
		logger.Error("failed to ensure KV bucket", "bucket", bus.KVClustersBucket, "error", err)
		os.Exit(1)
	}

	miteTransport := transport.NewBusTransport(cluster, busConn, snapshotKV, presenceKV)
	miteTransport.Logger = logger

	// --- Bundle resolver ---
	resolver := bundle.NewResolver(meterProvider, "/tmp/varroa-bundles")
	resolver.Logger = logger
	if controllerIss != "" {
		resolver.SetOIDCConfig(controllerIss, *oidcClientID, *oidcClientSecret)
		resolver.SetOIDCClaims(*oidcUserClaim, *oidcGroupClaim)
		logger.Info("controller issuer configured", "authMode", *authMode, "issuer", controllerIss)
	}
	// Jenkins pods accept the local account sessions that the BFF issues.
	// They discover the keys from the BFF and check each session with it.
	if localIss := controllerLocalIssuer(*authMode, *localAccounts, *bffURL); localIss != "" {
		resolver.SetLocalIssuer(localIss)
		logger.Info("local account issuer configured", "authMode", *authMode, "localIssuer", localIss)
	}

	// Create Composer for composed bundles (catalog-driven).
	composer := bundle.NewComposer(storeItemLookupAdapter{clientsetClient}, resolver, "/tmp/varroa-composed", operatorNamespace)

	// Create catalog reconciler for CatalogSource sync and ComposedBundle
	// status updates. Uses the resolver's GitCloner for authenticated clones.
	var cloneCache *bundle.CloneCache
	if dir := os.Getenv("VARROA_GIT_CACHE_DIR"); dir != "" {
		maxRepos := envInt("VARROA_GIT_CACHE_MAX_REPOS", 50)
		maxSizeMiB := int64(envInt("VARROA_GIT_CACHE_MAX_SIZE_MIB", 2048))
		cc, err := bundle.NewCloneCache(meterProvider, dir, maxRepos, maxSizeMiB, logger)
		if err != nil {
			logger.Warn("git clone cache disabled", "dir", dir, "error", err)
		} else {
			cloneCache = cc
			resolver.UseCloneCache(cloneCache)
			logger.Info("git clone cache enabled", "dir", dir, "maxRepos", maxRepos, "maxSizeMiB", maxSizeMiB)
		}
	}
	// The catalog reconciler needs the update-center base URL for the reserved
	// varroa-update-center source, and its OWN timed HTTP client: the catalog
	// ticker is leader-only and reconciles every source serially, so a hung
	// fetch through an untimed client would stop all catalog syncing.
	catalogReconciler := controller.NewCatalogReconciler(
		clientsetClient, clientsetClient, resolver.Cloner(), resolver, cloneCache,
		"/tmp/varroa-catalogs", logger, operatorNamespace,
		os.Getenv("VARROA_UPDATE_CENTER_URL"), &http.Client{Timeout: 30 * time.Second})
	// The BFF reads each composed bundle's content ConfigMap outside the release
	// namespace, where its ServiceAccount holds no permission. The operator
	// grants that read per bundle. An empty name means this deployment runs no
	// BFF, so it writes no grant.
	catalogReconciler.SetBFFServiceAccount(os.Getenv("VARROA_BFF_SERVICE_ACCOUNT"))
	catalogReconciler.SetWebhookSecrets(clientsetClient)

	// Create JenkinsVersionProfile reconciler for plugin set materialization.
	versionProfileReconciler := controller.NewJenkinsVersionProfileReconciler(clientsetClient, clientsetClient, operatorNamespace, logger)

	// Create VersionProfileSeedReconciler to seed the ship-time default
	// JenkinsVersionProfile CRs and their pluginset ConfigMaps from
	// operator-embedded content (replaces the Helm-chart-templated versions).
	versionProfileSeedReconciler := controller.NewVersionProfileSeedReconciler(clientsetClient, clientsetClient, operatorNamespace, logger)

	// Create Tenant reconciler for composing Tenants into Group + VarroaRoleBinding.
	tenantReconciler := controller.NewTenantReconciler(clientsetClient, clientsetClient, operatorNamespace, logger)

	// --- RBAC informers ---
	dynamicClient := clientsetClient.DynamicClient()

	roleGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "varroaroles"}
	roleInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(roleGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(roleGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0, cache.Indexers{},
	)
	if err := roleInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, _ := obj.(*unstructured.Unstructured)
		if u == nil {
			return obj, nil
		}
		role := &v1alpha1.VarroaRole{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, role); err != nil {
			return nil, err
		}
		return role, nil
	}); err != nil {
		logger.Error("failed to set transform on role informer", "error", err)
		os.Exit(1)
	}

	roleBindingGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "varroarolebindings"}
	roleBindingInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(roleBindingGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(roleBindingGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0,
		cache.Indexers{rbac.BySubjectIndex: rbac.SubjectIndexFunc},
	)
	if err := roleBindingInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, _ := obj.(*unstructured.Unstructured)
		if u == nil {
			return obj, nil
		}
		binding := &v1alpha1.VarroaRoleBinding{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, binding); err != nil {
			return nil, err
		}
		return binding, nil
	}); err != nil {
		logger.Error("failed to set transform on role binding informer", "error", err)
		os.Exit(1)
	}

	controllerGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "controllers"}
	controllerInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(controllerGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(controllerGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0, cache.Indexers{},
	)
	if err := controllerInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, _ := obj.(*unstructured.Unstructured)
		if u == nil {
			return obj, nil
		}
		ctrl := &v1alpha1.Controller{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, ctrl); err != nil {
			return nil, err
		}
		return ctrl, nil
	}); err != nil {
		logger.Error("failed to set transform on controller informer", "error", err)
		os.Exit(1)
	}

	// A change of a cell's per-tenant seed answer wakes the Tenant ticker on
	// every replica. Only the leader runs that ticker, and it reads the same
	// answers from its own informer cache.
	tenantWakeCh := make(chan struct{}, 1)
	if _, err := controllerInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, _ := oldObj.(*v1alpha1.Controller)
			n, _ := newObj.(*v1alpha1.Controller)
			if o != nil && n != nil && controller.CellSeedStateChanged(o, n) {
				notifyWake(tenantWakeCh)
			}
		},
	}); err != nil {
		logger.Error("failed to add event handler on controller informer", "error", err)
		os.Exit(1)
	}

	// CellPool informer. Its only job is to wake the pool ticker, so a
	// scale edit takes effect at once rather than after the 60-second
	// backstop. The channel holds one token and the send never blocks, so
	// no writer can ever stall on it.
	cellPoolWakeCh := make(chan struct{}, 1)
	cellPoolWake := (<-chan struct{})(cellPoolWakeCh)
	cellPoolGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "cellpools"}
	cellPoolInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(cellPoolGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(cellPoolGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0, cache.Indexers{},
	)
	if _, err := cellPoolInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(interface{}) { notifyWake(cellPoolWakeCh) },
		UpdateFunc: func(interface{}, interface{}) { notifyWake(cellPoolWakeCh) },
		DeleteFunc: func(interface{}) { notifyWake(cellPoolWakeCh) },
	}); err != nil {
		logger.Error("failed to add event handler on cell pool informer", "error", err)
		os.Exit(1)
	}

	// JenkinsRole informer
	jenkinsRoleGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "jenkinsroles"}
	jenkinsRoleInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(jenkinsRoleGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(jenkinsRoleGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0, cache.Indexers{},
	)
	if err := jenkinsRoleInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, _ := obj.(*unstructured.Unstructured)
		if u == nil {
			return obj, nil
		}
		jr := &v1alpha1.JenkinsRole{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, jr); err != nil {
			return nil, err
		}
		return jr, nil
	}); err != nil {
		logger.Error("failed to set transform on jenkins role informer", "error", err)
		os.Exit(1)
	}

	// JenkinsRoleBinding informer
	jenkinsRoleBindingGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "jenkinsrolebindings"}
	jenkinsRoleBindingInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(jenkinsRoleBindingGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(jenkinsRoleBindingGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{}, 0,
		cache.Indexers{rbac.JenkinsBySubjectIndex: rbac.JenkinsSubjectIndexFunc},
	)
	if err := jenkinsRoleBindingInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, _ := obj.(*unstructured.Unstructured)
		if u == nil {
			return obj, nil
		}
		binding := &v1alpha1.JenkinsRoleBinding{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, binding); err != nil {
			return nil, err
		}
		return binding, nil
	}); err != nil {
		logger.Error("failed to set transform on jenkins role binding informer", "error", err)
		os.Exit(1)
	}

	// Tenant informer: the Jenkins member role of each tenant reads the
	// Tenant-membership path, so the operator needs the same Tenant cache the
	// BFF builds.
	tenantGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "tenants"}
	tenantInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(tenantGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(tenantGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{},
		0,
		cache.Indexers{},
	)
	if err := tenantInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}
		tenant := &v1alpha1.Tenant{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, tenant); err != nil {
			return nil, err
		}
		return tenant, nil
	}); err != nil {
		logger.Error("failed to set transform on tenant informer", "error", err)
		os.Exit(1)
	}

	// User informer: the member role resolves each User subject to the
	// Jenkins principal of its person, read from the idp-managed User objects.
	userGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "users"}
	userInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(userGVR).Namespace(operatorNamespace).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(userGVR).Namespace(operatorNamespace).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{},
		0,
		cache.Indexers{},
	)
	if err := userInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}
		user := &v1alpha1.User{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, user); err != nil {
			return nil, err
		}
		return user, nil
	}); err != nil {
		logger.Error("failed to set transform on user informer", "error", err)
		os.Exit(1)
	}

	userClaims := auth.ParseClaimNames(*oidcUserClaim)
	rbacResolver := rbac.NewResolver(roleInformer, roleBindingInformer, jenkinsRoleInformer, jenkinsRoleBindingInformer, controllerInformer, tenantInformer,
		*defaultRead, userClaims)
	rbacResolver.SetUserDirectory(userInformer.GetIndexer(), operatorNamespace)
	rbacGen := rbac.NewGenerator(rbacResolver)
	rbacGen.Logger = logger

	// --- Reconciler ---
	reconciler := controller.NewReconciler(meterProvider, resolver, clientsetClient, clientsetClient, miteTransport, tokenSigner, rbacGen, composer)
	reconciler.SetClusterName(cluster)
	// A desired-state result that applies a rehydration seed wakes the
	// owned Controller at once, so the drain applies it without a tick.
	miteTransport.OnCommandResult = reconciler.NotifyCommandResult
	reconciler.SetMiteTokenSigner(miteTokenSigner)
	reconciler.SetCAPEM(string(certAuth.CAPEM()))
	// Wire the bus-mode token-grant path: a mite's TokenRefreshRequest
	// (forwarded over the bus) is answered with a freshly minted TokenGrant.
	// Without this the BusTransport's handleTokenRefresh is a no-op and mites
	// never obtain a Jenkins token, falling through to anonymous (HTTP 403).
	if miteTokenSigner != nil {
		miteTransport.TokenGrantFunc = func(ns, name string) (string, int64, error) {
			return reconciler.MintMiteTokenForce(ns + "/" + name)
		}
		logger.Info("operator bus token-grant path wired (force-mint)")
	} else {
		logger.Warn("operator bus token-grant path NOT wired (no mite token signer)")
	}
	reconciler.SetVarroaEndpoint(gatewayEndpoint)
	reconciler.SetOperatorNamespace(operatorNamespace)
	// claimGate, blobstoreURL, and artifactSecretBase feed the reconciler,
	// the tenant reconciler's pipelines gates, and the warm-pool reconciler's
	// fill gate, so they are read once here (design D4).
	claimGate := envDefault("VARROA_CLAIM_GATE", "0")
	blobstoreURL := os.Getenv("VARROA_BLOBSTORE_URL")
	artifactSecretBase := os.Getenv("VARROA_ARTIFACT_SECRET")
	artifactSTS, err := artifactSTSConfigFromEnv(artifactSecretBase)
	if err != nil {
		logger.Error("artifact STS configuration", "error", err)
		os.Exit(1)
	}
	reconciler.SetClaimGate(claimGate)
	reconciler.SetSyncAnnouncer(controller.NewNATSSyncAnnouncer(busConn))
	reconciler.SetRecordsFunc(controller.NewNATSSyncRecordsRequester(busConn))
	reconciler.SetHomesFunc(controller.NewNATSSyncHomesRequester(busConn))
	reconciler.SetBlobstoreURL(blobstoreURL)
	reconciler.SetArtifactSecretBase(artifactSecretBase)
	reconciler.SetArtifactSTS(artifactSTS)
	if raw := os.Getenv("VARROA_CLAIM_TIMEOUT_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err != nil {
			logger.Warn("VARROA_CLAIM_TIMEOUT_MS: parse error, leaving claim timeouts unset", "value", raw, "error", err)
		} else {
			reconciler.SetClaimTimeoutMS(ms)
		}
	}
	if raw := os.Getenv("VARROA_MITE_TELEMETRY_ENV"); raw != "" {
		var env []corev1.EnvVar
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			logger.Warn("VARROA_MITE_TELEMETRY_ENV: parse error, the mites export no telemetry", "value", raw, "error", err)
		} else {
			reconciler.SetMiteTelemetryEnv(env)
		}
	}
	reconciler.SetWakeServerPort(int32(*wakePort), wakeEnabled)
	managedNamespaces := os.Getenv("MANAGED_NAMESPACES")
	set := tenancy.NewManagedSet(managedNamespaces, operatorNamespace)
	reconciler.SetTenancy(tenancy.NewClassifier(clientsetClient, set))
	tenantReconciler.SetManagedSet(set)
	reconciler.SetVarroaRedirectURL(*oidcRedirectURL)
	cellsConfig := controller.ParseCellsConfigFromEnv(logger)
	reconciler.SetCellsConfig(cellsConfig)
	reconciler.Logger = logger
	// SetupWithManager reads the setting for the watch of the engine.
	secretsEngineOn := envBool("VARROA_SECRETS_ENGINE", false)
	engineEgress := secretsEngineCells(secretsEngineOn, reconciler, clientsetClient, clientsetClient, miteTransport, logger)
	agentTasksCells(*agentTasks, reconciler, miteTransport, logger)

	// --- Pipelines placement pass wiring (design D4): the Tenant reconciler
	// needs its own cluster identity, gate values, and cells tunables before
	// it can place a tenant. A Tenant with no spec.pipelines never reads any
	// of these.
	tenantReconciler.SetClusterIdentity(cluster)
	tenantReconciler.SetPipelinesGates(claimGate, blobstoreURL)
	tenantReconciler.SetCellsConfig(cellsConfig)
	tenantReconciler.SetPurgeRequester(controller.NewNATSPurgeRequester(busConn))
	tenantReconciler.SetSyncAnnouncer(controller.NewNATSSyncAnnouncer(busConn))

	// --- Activity publisher (mode-agnostic, publishes to activity.* subjects) ---
	actPub := activity.NewPublisherFromEnv(os.Getenv, cluster, busConn, activity.AckedOptions{
		Logger: logger, Meter: meterProvider.Meter("varroa-operator"), Component: "operator"})
	defer actPub.Close(activity.CloseTimeout)
	reconciler.SetActivityPublisher(actPub)
	tenantReconciler.SetActivityPublisher(actPub)

	// jenkinsUpstream is the Jenkins upstream host. "" turns off every read from
	// it: the upgrade tracker, candidate metadata, and the Jenkins JVM flags.
	jenkinsUpstream := controller.JenkinsUpstreamURLFromEnv(os.LookupEnv)
	reconciler.SetJenkinsUpstreamURL(jenkinsUpstream)

	upgradeTrackerReconciler := controller.NewUpgradeTrackerReconciler(clientsetClient, actPub, jenkinsUpstream, logger)

	// Create ProfileCandidateReconciler to resolve, verify, and pre-flight
	// ProfileCandidates the upgrade tracker creates. Without this nothing ever
	// clears a candidate's Pending phase, so promotion can never succeed.
	profileCandidateReconciler := controller.NewProfileCandidateReconciler(
		clientsetClient, clientsetClient, operatorNamespace,
		os.Getenv("VARROA_UPDATE_CENTER_URL"), jenkinsUpstream, actPub, logger)

	// One cache of tiers.json per upstream host, shared by the update-center and
	// candidate reconcilers. Each maps an LTS core to its stable metadata tier.
	upstreamTiers := ucmeta.NewTierIndex(&http.Client{Timeout: 30 * time.Second}, time.Hour, logger)
	profileCandidateReconciler.SetUpstreamTiers(upstreamTiers)

	// --- Controller-runtime manager ---
	scheme := managerScheme()

	// Route controller-runtime's internal logging (reconciler errors,
	// reflector failures) through our slog logger — without this every
	// reconcile error is silently discarded.
	crlog.SetLogger(logr.FromSlogHandler(logger.Handler()))

	// In managedNamespaces mode the operator holds only per-namespace RBAC, so
	// the informers for the namespaced resources it Owns (BroodSchedule owns
	// CronJob + Secret) must be scoped to those namespaces — a cluster-wide
	// list/watch would be forbidden. Cluster-scoped and Controller watches are
	// left untouched.
	cacheOpts := crcache.Options{}
	if nsList := set.Namespaces(); len(nsList) > 0 {
		byNs := make(map[string]crcache.Config, len(nsList))
		for _, ns := range nsList {
			byNs[ns] = crcache.Config{}
		}
		cacheOpts.ByObject = map[crclient.Object]crcache.ByObject{
			&batchv1.CronJob{}: {Namespaces: byNs},
			&corev1.Secret{}:   {Namespaces: byNs},
		}
		logger.Info("scoped CronJob/Secret informer cache to managed namespaces", "namespaces", nsList)
	}

	mgr, err := manager.New(clientsetClient.RESTConfig(), withManagerClient(withLeaderElection(manager.Options{
		Scheme:                 scheme,
		Cache:                  cacheOpts,
		HealthProbeBindAddress: ":8090",
	}, operatorNamespace)))
	if err != nil {
		logger.Error("failed to create manager", "error", err)
		os.Exit(1)
	}

	reconciler.SetMaxConcurrentReconciles(*maxConcurrent)

	if err := reconciler.SetupWithManager(mgr); err != nil {
		logger.Error("failed to set up reconciler with manager", "error", err)
		os.Exit(1)
	}

	// --- BroodOperation reconciler ---
	broodRec := controller.NewBroodOperationReconciler(
		mgr.GetClient(),
		scheme,
		operatorNamespace,
		clientsetClient,
		clientsetClient,
		func(namespace, name string) { reconciler.WakeController(cluster, namespace, name) },
		func(namespace, name string) { reconciler.Reprovision(cluster, namespace, name) },
		actPub,
		logger,
	)
	if err := broodRec.SetupWithManager(mgr); err != nil {
		logger.Error("failed to set up brood operation reconciler", "error", err)
		os.Exit(1)
	}
	broodRec.SetOperatorTokenSigner(miteTokenSigner)

	// --- BroodSchedule reconciler ---
	schedRec := controller.NewBroodScheduleReconciler(
		mgr.GetClient(),
		mgr.GetAPIReader(),
		scheme,
		operatorNamespace,
		miteTokenSigner,
		logger,
	)
	if err := schedRec.SetupWithManager(mgr); err != nil {
		logger.Error("failed to set up brood schedule reconciler", "error", err)
		os.Exit(1)
	}

	// --- Shard manager (active/active controller sharding) ---
	n, err := strconv.Atoi(*shardCount)
	if err != nil || n < 1 {
		logger.Warn("invalid shard-count, using default", "value", *shardCount, "default", sharding.DefaultShards)
		n = sharding.DefaultShards
	}
	ring := sharding.NewRing(n)
	shardSet := sharding.NewShardSet()
	reconciler.SetShardOwnership(ring, shardSet)

	identity, hostErr := os.Hostname()
	if hostErr != nil {
		identity = fmt.Sprintf("operator-%d", os.Getpid())
		logger.Warn("failed to get hostname for shard manager identity", "error", hostErr, "fallback", identity)
	}
	sm, err := sharding.NewShardManager(
		meterProvider,
		clientsetClient.Clientset().CoordinationV1().Leases(operatorNamespace),
		operatorNamespace,
		identity,
		ring,
		shardSet,
		reconciler.EnqueueShards,
		func([]int) { reconciler.ForgetUnowned() },
		logger,
	)
	if err != nil {
		logger.Error("failed to create shard manager", "error", err)
		os.Exit(1)
	}
	if err := mgr.Add(sm); err != nil {
		logger.Error("failed to add shard manager", "error", err)
		os.Exit(1)
	}
	logger.Info("shard manager registered", "shardCount", n, "identity", identity)

	// --- Lifecycle store for drain state ---
	lifecycleStore := controller.NewLifecycleStore(clientsetClient.Clientset(), operatorNamespace, logger.With("component", "lifecycle"))
	if _, err := lifecycleStore.Load(context.Background()); err != nil {
		logger.Warn("lifecycle store initial load failed", "error", err)
	}

	// Register BFF command subscribers as a leader-elected runnable so only
	// the active replica processes reconcile and wake requests. Approve
	// restart and approve deletion are served on every replica by
	// approveRestartRunner and approveDeletionRunner.
	crud := &controller.CommandCRUD{
		Client:            clientsetClient,
		Store:             clientsetClient,
		OperatorNamespace: operatorNamespace,
		ManagedNamespaces: managedNamespaces,
		Lifecycle:         lifecycleStore,
		Logger:            logger.With("component", "command_crud"),
		Controllers:       controller.NewCacheControllerListSource(mgr.GetCache()),
		Activity:          actPub,
	}
	crud.PreflightCheck = func(ctx context.Context, deps controller.PreflightDepsInterface, draft *v1alpha1.Controller, inlineBundle *v1alpha1.ComposedBundleSpec, opts controller.PreflightOptions) []bus.Check {
		pres := preflight.Run(ctx, deps, draft, inlineBundle, opts)
		result := make([]bus.Check, len(pres))
		for i, c := range pres {
			result[i] = bus.Check{ID: c.ID, Status: c.Status, Message: c.Message}
		}
		return result
	}
	// Pre-declare hbRunner so the operatorCommandRunner can reference its BeatNow method.
	// The struct value is assigned after the command runner block, so beatNow must be a
	// closure over the hbRunner variable — a bare `hbRunner.BeatNow` method value would
	// bind the nil receiver captured here and panic on every call.
	var hbRunner *clusterHeartbeatRunner
	broodOps := controller.NewCommandBroodOps(mgr.GetClient(), operatorNamespace, logger)
	broodSchedules := controller.NewCommandBroodSchedules(mgr.GetClient(), operatorNamespace, logger)
	configCrud := controller.NewConfigCRUD(clientsetClient, clientsetClient, composer, operatorNamespace, logger.With("component", "config_crud"))
	configCrud.Grants = rbacResolver
	if miteTokenSigner != nil {
		configCrud.Linter = &controller.JenkinsCellLinter{Signer: miteTokenSigner, ServiceURL: runners.CellServiceURL}
	}
	// assistantWake runs one assistant reconcile at once after a config or key
	// write. The 30s ticker stays as the backstop.
	assistantWake := make(chan struct{}, 1)
	configCrud.OnAssistantConfigChange = func() { notifyWake(assistantWake) }
	assistantKeys := &controller.AssistantKeys{
		Store:     clientsetClient,
		Secrets:   clientsetClient,
		Namespace: operatorNamespace,
		OnChange:  func() { notifyWake(assistantWake) },
		Logger:    logger.With("component", "assistant_keys"),
	}
	if *assistantConfig {
		assistantReconciler := &controller.AssistantReconciler{
			Store:                clientsetClient,
			Secrets:              clientsetClient,
			Namespace:            operatorNamespace,
			NetworkPolicyEnabled: envBool("VARROA_NETWORKPOLICY_ENABLED", false),
			EngineEgress:         engineEgress,
			Logger:               logger.With("component", "assistant_reconciler"),
		}
		if err := mgr.Add(&tickerRunnable{
			name:      "assistant",
			interval:  30 * time.Second,
			immediate: true,
			tick: func(ctx context.Context) {
				if err := assistantReconciler.Tick(ctx); err != nil {
					logger.Warn("assistant reconciler tick", "error", err)
				}
			},
			wake:   (<-chan struct{})(assistantWake),
			logger: logger,
		}); err != nil {
			logger.Error("failed to add assistant reconciler runnable", "error", err)
			os.Exit(1)
		}
	}
	engineKeys, identityIssuer := identityKeys(clientsetClient.Clientset(), operatorNamespace)
	if err := mgr.Add(secretsEngineRunnable(secretsEngineOn, clientsetClient, clientsetClient, engineEgress,
		engineKeys, coreIdentity(busConn, cluster), identityIssuer, operatorNamespace, envBool("VARROA_NETWORKPOLICY_ENABLED", false), logger)); err != nil {
		logger.Error("failed to add secrets engine runnable", "error", err)
		os.Exit(1)
	}
	forgeAnswerer := forgeops.New(clientsetClient, clientsetClient, forge.NewHTTPClient(), logger.With("component", "forgeops"))
	forgeAnswerer.AgentTasks = *agentTasks
	forgeAnswerer.Engine = forgeEngine(secretsEngineOn, clientsetClient, busConn, cluster, actPub.Publish, logger.With("component", "secrets_engine"))
	if *agentTasks {
		maxBundle, err := taskbundle.MaxBytesFromEnv()
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		forgeAnswerer.Bundles = agenttasks.NewBundles(os.Getenv(taskbundle.EnvWorkDir), bundleObjects{busConn}, maxBundle)
		forgeAnswerer.PullRequestOpened = func(req forgeapi.PullRequestRequest, reply forgeapi.PullRequestReply) {
			actPub.Publish(taskPullRequestEvent(cluster, req, reply))
		}
		forgeAnswerer.PullRequestUpdated = func(u forgeops.PullRequestUpdate) {
			actPub.Publish(taskPullRequestUpdatedEvent(cluster, u))
		}
	}
	reconciler.SetRepoGoneProber(forgeAnswerer)
	if err := mgr.Add(&operatorCommandRunner{
		busConn:        busConn,
		cluster:        cluster,
		reconciler:     reconciler,
		ledgerMetrics:  ledgerMetrics,
		crud:           crud,
		configCrud:     configCrud,
		assistantKeys:  assistantKeys,
		broodOps:       broodOps,
		broodSchedules: broodSchedules,
		lifecycle:      lifecycleStore,
		activity:       actPub,
		beatNow:        func() { hbRunner.BeatNow() },
		forge:          forgeAnswerer,
		assistant:      *assistantConfig,
		secretsEngine:  secretsEngineOn,
		logger:         logger,
	}); err != nil {
		logger.Error("failed to add operator command runner", "error", err)
		os.Exit(1)
	}

	// Approve restart runs on every replica; only the shard owner replies.
	if err := mgr.Add(&approveRestartRunner{
		busConn:    busConn,
		cluster:    cluster,
		reconciler: reconciler,
		logger:     logger,
	}); err != nil {
		logger.Error("failed to add approve restart runner", "error", err)
		os.Exit(1)
	}

	// Approve deletion runs on every replica; only the shard owner replies.
	if err := mgr.Add(&approveDeletionRunner{
		busConn:    busConn,
		cluster:    cluster,
		reconciler: reconciler,
		logger:     logger,
	}); err != nil {
		logger.Error("failed to add approve deletion runner", "error", err)
		os.Exit(1)
	}

	// Forge check, read, issue, and pullrequest run on every replica; only the Tenant's shard owner replies.
	enterTenant := func(ctx context.Context, key string) (context.Context, func(), bool) {
		return shardSet.Enter(ctx, ring.ShardFor(key))
	}
	forgePullRequestLocks := keylock.New()
	for _, r := range []*forgeRunner{
		{busConn: busConn, cluster: cluster, verb: forgeapi.VerbCheck, limit: forgeConcurrency, logger: logger,
			handle: func(ctx context.Context, d []byte) []byte {
				return handleForgeCheck(ctx, logger, forgeAnswerer, enterTenant, d)
			}},
		{busConn: busConn, cluster: cluster, verb: forgeapi.VerbRead, limit: forgeConcurrency, logger: logger,
			handle: func(ctx context.Context, d []byte) []byte {
				return handleForgeRead(ctx, logger, forgeAnswerer, enterTenant, d)
			}},
		{busConn: busConn, cluster: cluster, verb: forgeapi.VerbIssue, limit: forgeConcurrency, logger: logger,
			handle: func(ctx context.Context, d []byte) []byte {
				return handleForgeIssue(ctx, logger, forgeAnswerer, enterTenant, operatorNamespace, d)
			}},
		{busConn: busConn, cluster: cluster, verb: forgeapi.VerbPullRequest, limit: forgeConcurrency, logger: logger,
			handle: func(ctx context.Context, d []byte) []byte {
				return handleForgePullRequest(ctx, logger, forgeAnswerer, enterTenant, forgePullRequestLocks, d)
			}},
		{busConn: busConn, cluster: cluster, verb: forgeapi.VerbPermission, limit: forgeConcurrency, logger: logger,
			handle: func(ctx context.Context, d []byte) []byte {
				return handleForgePermission(ctx, logger, forgeAnswerer, enterTenant, d)
			}},
	} {
		if err := mgr.Add(r); err != nil {
			logger.Error("failed to add forge runner", "verb", r.verb, "error", err)
			os.Exit(1)
		}
	}

	// Agent task writes run on every replica; only the Tenant's shard owner replies.
	if *agentTasks {
		taskOps := agentTaskOps{store: clientsetClient, cluster: clientsetClient, logger: logger.With("component", "agenttask_ops")}
		for _, r := range []*agentTaskRunner{
			{busConn: busConn, cluster: cluster, verb: taskapi.VerbApply, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleAgentTaskApply(ctx, taskOps, enterTenant, d)
				}},
			{busConn: busConn, cluster: cluster, verb: taskapi.VerbDelete, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleAgentTaskDelete(ctx, taskOps, enterTenant, d)
				}},
		} {
			if err := mgr.Add(r); err != nil {
				logger.Error("failed to add agent task runner", "verb", r.verb, "error", err)
				os.Exit(1)
			}
		}
		for _, r := range []*forgeRunner{
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbPullInfo, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgePullInfo(ctx, logger, forgeAnswerer, enterTenant, d)
				}},
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbPullUpdate, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgePullUpdate(ctx, logger, forgeAnswerer, enterTenant, forgePullRequestLocks, d)
				}},
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbReviewInfo, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgeReviewInfo(ctx, logger, forgeAnswerer, enterTenant, d)
				}},
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbMergeCheck, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgeMergeCheck(ctx, logger, forgeAnswerer, enterTenant, d)
				}},
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbReview, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgeReview(ctx, logger, forgeAnswerer, enterTenant, d)
				}},
			{busConn: busConn, cluster: cluster, verb: forgeapi.VerbBundleCheck, limit: forgeConcurrency, logger: logger,
				handle: func(ctx context.Context, d []byte) []byte {
					return handleForgeBundleCheck(ctx, logger, forgeAnswerer, enterTenant, d)
				}},
		} {
			if err := mgr.Add(r); err != nil {
				logger.Error("failed to add forge runner", "verb", r.verb, "error", err)
				os.Exit(1)
			}
		}
	}

	// Register cluster heartbeat runner (leader-elected, 30s tick).
	hbRunner = &clusterHeartbeatRunner{
		clusterName:       cluster,
		version:           version,
		operatorNamespace: operatorNamespace,
		clustersKV:        clustersKV,
		client:            clientsetClient,
		store:             clientsetClient,
		lifecycle:         lifecycleStore,
		beatNow:           make(chan struct{}, 1),
		logger:            logger,
		heartbeats:        heartbeatCounter,
	}
	if err := mgr.Add(hbRunner); err != nil {
		logger.Error("failed to add cluster heartbeat runner", "error", err)
		os.Exit(1)
	}

	// Register cluster drain runner (leader-elected, 15s tick).
	if err := mgr.Add(&clusterDrainRunner{
		clusterName: cluster,
		lifecycle:   lifecycleStore,
		client:      clientsetClient,
		store:       clientsetClient,
		activity:    actPub,
		beatNow:     hbRunner.BeatNow,
		logger:      logger.With("component", "drain_runner"),
	}); err != nil {
		logger.Error("failed to add cluster drain runner", "error", err)
		os.Exit(1)
	}

	// Register health/readiness checks for k8s probes.
	if err := mgr.AddHealthzCheck("healthz", func(_ *http.Request) error { return nil }); err != nil {
		logger.Error("failed to add healthz check", "error", err)
		os.Exit(1)
	}
	// Readiness follows the bus: an operator that cannot publish desired state
	// must not look healthy. Liveness stays unconditional so a bus outage does
	// not turn into a restart loop.
	if err := mgr.AddReadyzCheck("readyz", func(_ *http.Request) error {
		if !busConn.Connected() {
			return errors.New("bus disconnected")
		}
		return nil
	}); err != nil {
		logger.Error("failed to add readyz check", "error", err)
		os.Exit(1)
	}

	// --- Start ---
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Start RBAC informers.
	go roleInformer.Run(ctx.Done())
	go roleBindingInformer.Run(ctx.Done())
	go jenkinsRoleInformer.Run(ctx.Done())
	go jenkinsRoleBindingInformer.Run(ctx.Done())
	go controllerInformer.Run(ctx.Done())
	go tenantInformer.Run(ctx.Done())
	go userInformer.Run(ctx.Done())
	// The cell-pool informer runs on every replica. The channel it feeds is
	// in-process, so a non-leader replica's informer wakes nothing.
	go cellPoolInformer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(),
		roleInformer.HasSynced,
		jenkinsRoleInformer.HasSynced,
		jenkinsRoleBindingInformer.HasSynced,
		roleBindingInformer.HasSynced,
		controllerInformer.HasSynced,
		tenantInformer.HasSynced,
		userInformer.HasSynced,
	) {
		logger.Error("failed to sync RBAC informer caches")
		os.Exit(1)
	}
	logger.Info("RBAC informers synced")

	// --- Auxiliary reconciler runnables (leader-elected) ---
	// These replace the pre-leader-gating raw goroutines: each ticks only
	// while this replica holds the leader lease, instead of running
	// unconditionally in every replica.

	// 1. Catalog reconciler (catalog sources + composed bundles, 15s).
	if err := mgr.Add(&tickerRunnable{
		name:     "catalog",
		interval: 15 * time.Second,
		tick: func(ctx context.Context) {
			sources, err := crdstore.List[v1alpha1.CatalogSource](ctx, clientsetClient, "", "")
			if err != nil {
				logger.Warn("failed to list catalog sources", "error", err)
			} else {
				for _, src := range sources {
					catalogReconciler.Reconcile(ctx, src)
				}
			}
			bundles, err := crdstore.List[v1alpha1.ComposedBundle](ctx, clientsetClient, "", "")
			if err != nil {
				logger.Warn("failed to list composed bundles", "error", err)
			} else {
				for _, cb := range bundles {
					catalogReconciler.ReconcileComposedBundle(ctx, cb)
				}
			}
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add catalog runnable", "error", err)
		os.Exit(1)
	}

	// 1b. Starter bundle seeder (60s, immediate). Runs ahead of the catalog tick
	// on interval only by luck, which is fine: the catalog ticker composes
	// whatever ComposedBundles exist when it fires, so a bundle seeded a moment
	// later is simply composed on the following pass.
	starterReconciler := controller.NewStarterReconciler(clientsetClient, operatorNamespace, logger)
	if err := mgr.Add(&tickerRunnable{
		name:      "starter-bundle",
		interval:  60 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			if err := starterReconciler.Reconcile(ctx); err != nil {
				logger.Warn("starter bundle seeder tick", "error", err)
			}
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add starter bundle runnable", "error", err)
		os.Exit(1)
	}

	// 1c. Version profile seeder (60s, immediate). Wired like starter-bundle
	// above: a periodic reseed is safe here because once a profile's
	// ownership label is promoted away, the reconciler's ownership check
	// permanently no-ops that entry instead of overwriting it.
	if err := mgr.Add(&tickerRunnable{
		name:      "version-profile-seed",
		interval:  60 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			versionProfileSeedReconciler.Reconcile(ctx)
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add version-profile-seed runnable", "error", err)
		os.Exit(1)
	}

	// 1d. Upgrade tracker (6h, immediate, leader-gated — everyReplica defaults
	// to false). Discovers upstream Jenkins LTS patch/line movement and turns a
	// same-line newer patch into a ProfileCandidate. Not registered when the
	// upstream host is off, so no tick runs.
	if jenkinsUpstream == "" {
		logger.Info("upgrade tracker off: jenkins upstream URL is empty")
	} else if err := mgr.Add(&tickerRunnable{
		name:      "upgrade-tracker",
		interval:  controller.UpgradeTrackerInterval,
		immediate: true,
		tick: func(ctx context.Context) {
			upgradeTrackerReconciler.Reconcile(ctx)
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add upgrade-tracker runnable", "error", err)
		os.Exit(1)
	}

	// 2. JenkinsVersionProfile reconciler (30s, immediate).
	if err := mgr.Add(&tickerRunnable{
		name:      "version-profile",
		interval:  30 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			reconcileAllVersionProfiles(ctx, clientsetClient, versionProfileReconciler, logger)
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add version-profile runnable", "error", err)
		os.Exit(1)
	}

	// 2b. ProfileCandidate reconciler (30s, immediate) — resolves each
	// Pending candidate's closure and pre-flight status, keyed like the
	// JenkinsVersionProfile reconciler above.
	//
	// profileCandidateBackoff is created once here, outside the tick closure,
	// so it persists across ticks: a map declared inside
	// reconcileAllProfileCandidates would reset on every call and the
	// RequeueAfter a retryable Reconcile returns would never be honored.
	profileCandidateBackoff := newProfileCandidateBackoff()
	if err := mgr.Add(&tickerRunnable{
		name:      "profile-candidate",
		interval:  30 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			reconcileAllProfileCandidates(ctx, clientsetClient, profileCandidateReconciler, profileCandidateBackoff, logger)
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add profile-candidate runnable", "error", err)
		os.Exit(1)
	}

	// 3. Tenant reconciler (30s, immediate). The brood subscriber and the
	// Controller informer handler above wake it, so a confirmed cell loss
	// and a new seed answer take effect without waiting for the interval.
	// The channel holds one token and the send never blocks, so no
	// publisher can stall on it.
	if err := mgr.Add(&tickerRunnable{
		name:      "tenant",
		interval:  30 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			reconcileAllTenants(ctx, clientsetClient, tenantReconciler, logger)
		},
		wake:   (<-chan struct{})(tenantWakeCh),
		logger: logger,
	}); err != nil {
		logger.Error("failed to add tenant runnable", "error", err)
		os.Exit(1)
	}

	// 3a. Brood subscriber. A mite stream death reaches the operator in
	// about 40 seconds, which is faster than any reconcile interval. The
	// event only removes latency and decides nothing: the Controller
	// reconcile it enqueues performs the pod read that proves the loss.
	broodSub, err := startBroodWatch(busConn, cluster, reconciler, tenantWakeCh, logger)
	if err != nil {
		logger.Error("failed to subscribe to the brood subject", "error", err)
		os.Exit(1)
	}
	defer func() { _ = broodSub.Unsubscribe() }()

	// 3b. Cell-pool reconciler (60s), sizing and reporting every CellPool
	// (design D5). It is the only creator of a cell and the only writer of
	// CellPool.status. It writes no Controller status, so it never races
	// the Controller reconciler's own status.cell writes. The chart values
	// below seed a pool the operator creates; they configure no live pool.
	warmPoolReconciler := &cells.WarmPoolReconciler{
		Store:             clientsetClient,
		OperatorNamespace: operatorNamespace,
		Config: cells.WarmPoolConfig{
			Enabled:              cellsConfig.WarmPoolEnabled,
			PerProfile:           cellsConfig.WarmPoolPerProfile,
			MaxTenantsPerCell:    cellsConfig.MaxTenantsPerCell,
			UnreadyGracePeriod:   cellsConfig.UnreadyGracePeriod,
			CellTemplate:         cellsConfig.CellTemplate,
			ClaimGate:            claimGate,
			BlobTierS3:           controller.BlobstoreIsS3(blobstoreURL),
			ArtifactSecretBase:   artifactSecretBase,
			ArtifactIssuerSecret: artifactSTS.IssuerSecret,
		},
		Logger:       logger,
		Secrets:      clientsetClient,
		Plugins:      reconciler,
		SecretWriter: clientsetClient,
	}
	if err := mgr.Add(&tickerRunnable{
		name:     "warm-pool",
		interval: 60 * time.Second,
		tick: func(ctx context.Context) {
			if err := warmPoolReconciler.Reconcile(ctx); err != nil {
				logger.Warn("cell-pool reconciler tick", "error", err)
			}
		},
		wake:   cellPoolWake,
		logger: logger,
	}); err != nil {
		logger.Error("failed to add warm-pool runnable", "error", err)
		os.Exit(1)
	}

	// 3c. Runner reconciler (60s, immediate, leader-elected — design D2). It
	// is the only writer of Runner.status; no everyReplica, so it needs the
	// lease. Each tick reports every cell that hosts a runner and every cell
	// a runner left, and this closure wakes each one through the Controller
	// reconciler's own reconcile-event channel so the next desired-state
	// assembly picks up the change without waiting for that cell's own
	// periodic tick.
	runnerReconciler := &runners.Reconciler{
		Backend:     clientsetClient,
		Secrets:     clientsetClient,
		HTTPClient:  &http.Client{Timeout: 10 * time.Second},
		TokenSigner: miteTokenSigner,
		Logger:      logger,
	}
	if err := mgr.Add(&tickerRunnable{
		name:      "runner",
		interval:  60 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			result := runnerReconciler.Tick(ctx)
			for _, cell := range result.TouchedCells {
				reconciler.WakeController(cell.Cluster, cell.Namespace, cell.Name)
			}
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add runner runnable", "error", err)
		os.Exit(1)
	}

	// 3d. Tenant agent bindings (30s, immediate, leader-elected). The bindings
	// grant each accepted TenantAgent its developer role on its Tenant. The
	// ticker runs only on a core install, behind --tenant-agents.
	if *tenantAgents {
		tenantAgentReconciler := &tenantagents.Reconciler{
			Backend:          clientsetClient,
			ReleaseNamespace: operatorNamespace,
			Logger:           logger,
		}
		if err := mgr.Add(&tickerRunnable{
			name:      "tenantagent",
			interval:  30 * time.Second,
			immediate: true,
			tick: func(ctx context.Context) {
				if err := tenantAgentReconciler.Tick(ctx); err != nil {
					logger.Warn("tenant agent binding reconcile failed", "error", err)
				}
			},
			logger: logger,
		}); err != nil {
			logger.Error("failed to add tenantagent runnable", "error", err)
			os.Exit(1)
		}
	}

	// 3e. Agent task bindings (60s, immediate, leader-elected), behind
	// --agent-tasks. The bindings grant the principal of each accepted AgentTask
	// its developer role on its Tenant.
	if *agentTasks {
		maxPerTenant, err := taskaccept.MaxPerTenantFromEnv()
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		agentTaskReconciler := &agenttasks.Reconciler{Backend: clientsetClient, MaxPerTenant: maxPerTenant, Logger: logger}
		if err := mgr.Add(&tickerRunnable{
			name:      "agenttask",
			interval:  60 * time.Second,
			immediate: true,
			tick: func(ctx context.Context) {
				if err := agentTaskReconciler.Tick(ctx); err != nil {
					logger.Warn("agent task binding reconcile failed", "error", err)
				}
			},
			logger: logger,
		}); err != nil {
			logger.Error("failed to add agenttask runnable", "error", err)
			os.Exit(1)
		}

		// The sandbox verbs run on every replica; only the Tenant's shard owner replies.
		taskOptions, err := validate.OptionsFromEnv()
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		sandboxRuntime, substrateRuntime := newSandboxRuntime(os.Getenv, logger)
		sandboxes := &sandboxServer{
			runtime: sandboxRuntime,
			forge:   forgeAnswerer,
			store:   clientsetClient,
			secrets: clientsetClient,
			enter:   enterTenant,
			rules:   agenttasks.RuleOptions{DashboardHost: taskOptions.DashboardHost, AllowedInternalHosts: taskOptions.AllowedInternalHosts},
			locks:   keylock.New(),
			now:     time.Now,
			logger:  logger.With("component", "sandbox"),
		}
		for _, r := range sandboxes.runners(busConn, cluster) {
			if err := mgr.Add(r); err != nil {
				logger.Error("failed to add sandbox runner", "verb", r.verb, "error", err)
				os.Exit(1)
			}
		}

		// The token endpoint of the egress gateway runs on every replica.
		tasksCA, err := loadAgentTasksCA(clientsetClient.Clientset(), operatorNamespace, logger)
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		taskSecrets, workspaceSecrets := taskEngine(forgeAnswerer.Engine, clientsetClient, busConn, cluster, actPub.Publish, logger.With("component", "secrets_engine"))
		tokens, err := newTokenListener(tasksCA, os.Getenv(envTokenService), &tokenendpoint.Handler{
			Cluster: cluster,
			Actors:  newActorVerifier(os.Getenv("VARROA_AGENT_TASKS_SUBSTRATE_NAMESPACE"), os.Getenv("VARROA_AGENT_TASKS_SUBSTRATE_ATESPACE")),
			Runs:    tokenapi.Relay{Conn: busConn},
			Tenants: clientsetClient,
			Forge:   forgeAnswerer.WithEngine(workspaceSecrets),
			Secrets: clientsetClient,
			Engine:  taskSecrets,
			Logger:  logger.With("component", "agenttask_token"),
		}, logger)
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		if err := mgr.Add(tokens); err != nil {
			logger.Error("failed to add agent task token listener", "error", err)
			os.Exit(1)
		}
		if managesTrustBundle() {
			if err := mgr.Add(&tickerRunnable{
				name:      "agenttasktrustbundle",
				interval:  trustBundleInterval,
				immediate: true,
				tick: func(ctx context.Context) {
					wrote, err := agenttasks.ApplyTrustBundle(ctx, clientsetClient.DynamicClient(), tasksCA.CAPEM())
					switch {
					case err != nil:
						logger.Warn("agent task trust bundle failed", "error", err)
					case wrote:
						logger.Info("agent task trust bundle written; restart the atenet-egress pods", "name", agenttasks.TrustBundleName)
					}
				},
				logger: logger,
			}); err != nil {
				logger.Error("failed to add agenttasktrustbundle runnable", "error", err)
				os.Exit(1)
			}
		}

		// The deadline guard stops a sandbox that no agent runner stops.
		if substrateRuntime != nil {
			if err := mgr.Add(&tickerRunnable{
				name:      "agenttasksweep",
				interval:  60 * time.Second,
				immediate: true,
				tick:      func(ctx context.Context) { sweepSandboxes(ctx, substrateRuntime, logger) },
				logger:    logger,
			}); err != nil {
				logger.Error("failed to add agenttasksweep runnable", "error", err)
				os.Exit(1)
			}
		}
	}

	// 4. Built-in role reconciler (60s, immediate).
	roleRec := controller.NewRoleReconciler(clientsetClient, clientsetClient)
	roleRec.Logger = logger
	if err := mgr.Add(&tickerRunnable{
		name:      "role",
		interval:  60 * time.Second,
		immediate: true,
		tick: func(ctx context.Context) {
			if err := roleRec.Reconcile(ctx); err != nil {
				logger.Warn("role reconciler tick", "error", err)
			}
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add role runnable", "error", err)
		os.Exit(1)
	}

	// 5–6. Local account reconcilers and the local-mode admin bootstrap.
	runLocalReconcilers, bootstrapAdmin := localAuthPlan(*authMode, *localAccounts)
	if runLocalReconcilers {
		userRec := controller.NewUserReconciler(clientsetClient, clientsetClient, operatorNamespace)
		userRec.Logger = logger
		var userSetup func(ctx context.Context) error
		if bootstrapAdmin {
			userSetup = func(ctx context.Context) error {
				return controller.BootstrapLocalAdmin(ctx, clientsetClient, clientsetClient, operatorNamespace, logger)
			}
		}
		if err := mgr.Add(&tickerRunnable{
			name:     "user",
			interval: 15 * time.Second,
			setup:    userSetup,
			tick: func(ctx context.Context) {
				if err := userRec.Reconcile(ctx); err != nil {
					logger.Warn("user reconciler tick", "error", err)
				}
			},
			logger: logger,
		}); err != nil {
			logger.Error("failed to add user runnable", "error", err)
			os.Exit(1)
		}

		groupRec := controller.NewGroupReconciler(clientsetClient, clientsetClient, operatorNamespace)
		groupRec.Logger = logger
		if err := mgr.Add(&tickerRunnable{
			name:     "group",
			interval: 60 * time.Second,
			tick: func(ctx context.Context) {
				if err := groupRec.Reconcile(ctx); err != nil {
					logger.Warn("group reconciler tick", "error", err)
				}
			},
			logger: logger,
		}); err != nil {
			logger.Error("failed to add group runnable", "error", err)
			os.Exit(1)
		}
	}

	// 7. UpdateCenter reconciler (30s, immediate, leader-elected) — wired only
	// when the in-cluster update center is enabled (VARROA_UPDATE_CENTER_URL is
	// injected by the chart operator deployment when updateCenter.enabled). It
	// reconciles the singleton UpdateCenter CR (storage readiness, seed import,
	// coverage gaps, phase) and points the Controller reconciler at the UC so it
	// rewires each controller's plugins-init JENKINS_UC* env.
	if ucURL := os.Getenv("VARROA_UPDATE_CENTER_URL"); ucURL != "" {
		ucRec := controller.NewUpdateCenterReconciler(clientsetClient, clientsetClient, operatorNamespace, ucURL, logger)
		ucRec.SetUpstreamTiers(upstreamTiers)
		if err := ucRec.SetupWithManager(mgr); err != nil {
			logger.Error("failed to set up update-center reconciler", "error", err)
			os.Exit(1)
		}
		reconciler.SetUpdateCenterBaseURL(ucURL)
		logger.Info("update-center integration enabled", "url", ucURL)
	}

	// 8. ProvisioningDefaults refresh (30s, immediate). Runs on EVERY replica:
	// the sharded Controller reconciler reconciles on non-leaders too, and
	// each replica needs its own defaults cache (read-only fetch, no writes).
	if err := mgr.Add(&tickerRunnable{
		name:         "provisioning-defaults",
		interval:     30 * time.Second,
		immediate:    true,
		everyReplica: true,
		tick: func(ctx context.Context) {
			d, err := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, clientsetClient, "varroa-defaults", "")
			if err != nil {
				logger.Warn("provisioning defaults refresh", "error", err)
				return
			}
			reconciler.SetProvisioningDefaults(d)
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add provisioning-defaults runnable", "error", err)
		os.Exit(1)
	}

	// 9. Shard resync safety net (10m, every replica): re-enqueues owned
	// controllers so a shard acquisition that raced a failed list or full
	// event channel cannot strand its controllers indefinitely. It also
	// forgets the mite of each controller that this replica does not own,
	// because a reconcile in flight during a shard release can subscribe
	// to that mite again after the release hook ran.
	if err := mgr.Add(&tickerRunnable{
		name:     "shard-resync",
		interval: 10 * time.Minute,
		// De-phase from the 10s shard-rebalance loop and from other replicas
		// so resync relists and acquisition enqueues don't storm together.
		jitter:       time.Minute,
		everyReplica: true,
		tick: func(_ context.Context) {
			reconciler.ForgetUnowned()
			reconciler.ResyncOwned()
		},
		logger: logger,
	}); err != nil {
		logger.Error("failed to add shard-resync runnable", "error", err)
		os.Exit(1)
	}

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", telemetry.MetricsAuthMiddleware(promhttp.Handler()))
	metricsMux.Handle("/healthz", telemetry.HealthzHandler())
	metricsSrv := &http.Server{Addr: ":9091", Handler: metricsMux}
	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server error", "error", err)
		}
	}()
	defer func() {
		if err := metricsSrv.Shutdown(context.Background()); err != nil {
			logger.Warn("metrics server shutdown error", "error", err)
		}
	}()

	if wakeEnabled {
		primeWakeRootDomain(ctx, clientsetClient, reconciler, logger)
		wakeSrv := &http.Server{
			Addr: ":" + strconv.Itoa(*wakePort),
			Handler: &wakeserver.Server{
				Lister:     controllerStoreLister{store: controllerInformer.GetStore()},
				Waker:      reconciler,
				RootDomain: reconciler.RootDomain,
				Logger:     logger.With("component", "wake_server"),
			},
		}
		go func() {
			if err := wakeSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("wake server error", "error", err)
			}
		}()
		defer func() {
			if err := wakeSrv.Shutdown(context.Background()); err != nil {
				logger.Warn("wake server shutdown error", "error", err)
			}
		}()
	}

	logger.Info("operator starting", "namespace", operatorNamespace, "bus", *busURL)
	if err := mgr.Start(ctx); err != nil {
		logger.Error("manager exited with error", "error", err)
		os.Exit(1)
	}
	logger.Info("operator shut down")
}

// operatorCommandRunner subscribes to NATS request-reply subjects for BFF
// commands (reconcile, reprovision, wake, hibernate) and controller
// CRUD operations.
// It implements manager.LeaderElectionRunnable so only the elected leader
// processes requests; non-leaders leave the queue group, letting NATS route
// commands exclusively to the active replica.
type operatorCommandRunner struct {
	busConn        *bus.Conn
	cluster        string
	reconciler     *controller.Reconciler
	ledgerMetrics  *ledgerActionMetrics
	crud           *controller.CommandCRUD
	configCrud     *controller.ConfigCRUD
	broodOps       *controller.CommandBroodOps
	broodSchedules *controller.CommandBroodSchedules
	lifecycle      *controller.LifecycleStore
	activity       *activity.Publisher
	beatNow        func()
	// forge writes the commit statuses that the recorder's ledger actions ask for.
	forge commitStatusWriter
	// assistant serves the AssistantConfig write route and the key subjects. Set by -assistant.
	assistant     bool
	assistantKeys *controller.AssistantKeys
	// secretsEngine serves tenants.secrets. Set by VARROA_SECRETS_ENGINE.
	secretsEngine bool
	logger        *slog.Logger
}

func (r *operatorCommandRunner) NeedLeaderElection() bool { return true }

// hibernationCommandRunner is the narrow slice of *controller.Reconciler the
// authenticated hibernate and wake bus handlers need, kept as an interface so
// the error-code mapping is unit-testable without a full Reconciler.
type hibernationCommandRunner interface {
	HibernateController(ctx context.Context, namespace, name string) error
	WakeControllerAction(ctx context.Context, namespace, name string) error
}

// controllerActionErrorCode maps a controller action error to a bus error
// code. ErrControllerStopped is a conflict (hard power beats hibernation); a
// missing Controller is 404, matching the route contract in
// api/openapi/paths/controllers.yaml; everything else is internal.
func controllerActionErrorCode(err error) string {
	switch {
	case errors.Is(err, controller.ErrControllerStopped):
		return bus.CodeConflict
	case apierrors.IsNotFound(err):
		return bus.CodeNotFound
	default:
		return bus.CodeInternal
	}
}

// handleHibernate implements the operator.<cluster>.hibernate request-reply
// handler.
func handleHibernate(ctx context.Context, logger *slog.Logger, rec hibernationCommandRunner, data []byte) []byte {
	var req bus.HibernateRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("hibernate request decode failed", "error", err)
		resp, _ := json.Marshal(bus.HibernateResponse{Error: "invalid request", Code: bus.CodeInvalid})
		return resp
	}
	if err := rec.HibernateController(ctx, req.Namespace, req.Name); err != nil {
		logger.Warn("hibernate failed",
			"controller", req.Namespace+"/"+req.Name,
			"error", err)
		resp, _ := json.Marshal(bus.HibernateResponse{Error: err.Error(), Code: controllerActionErrorCode(err)})
		return resp
	}
	resp, _ := json.Marshal(bus.HibernateResponse{})
	return resp
}

// handleWake implements the operator.<cluster>.wake request-reply handler.
func handleWake(ctx context.Context, logger *slog.Logger, rec hibernationCommandRunner, data []byte) []byte {
	var req bus.WakeRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("wake request decode failed", "error", err)
		resp, _ := json.Marshal(bus.WakeResponse{Error: "invalid request", Code: bus.CodeInvalid})
		return resp
	}
	if err := rec.WakeControllerAction(ctx, req.Namespace, req.Name); err != nil {
		logger.Warn("wake failed",
			"controller", req.Namespace+"/"+req.Name,
			"error", err)
		resp, _ := json.Marshal(bus.WakeResponse{Error: err.Error(), Code: controllerActionErrorCode(err)})
		return resp
	}
	resp, _ := json.Marshal(bus.WakeResponse{})
	return resp
}

// controllerRequestAction is the step of a reconcile or reprovision request.
type controllerRequestAction func(ctx context.Context, namespace, name string) error

// handleReconcileRequest implements the operator.<cluster>.reconcile and
// operator.<cluster>.reprovision request-reply handlers. It replies after act
// ends. A failed act replies with the error text and its bus code.
func handleReconcileRequest(ctx context.Context, logger *slog.Logger, op string, act controllerRequestAction, data []byte) []byte {
	var req bus.ReconcileRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn(op+" request decode failed", "error", err)
		resp, _ := json.Marshal(bus.ReconcileResponse{Error: "invalid request", Code: bus.CodeInvalid})
		return resp
	}
	if err := act(ctx, req.Namespace, req.Name); err != nil {
		logger.Warn(op+" failed",
			"controller", req.Namespace+"/"+req.Name,
			"error", err)
		resp, _ := json.Marshal(bus.ReconcileResponse{Error: err.Error(), Code: controllerActionErrorCode(err)})
		return resp
	}
	resp, _ := json.Marshal(bus.ReconcileResponse{})
	return resp
}

func (r *operatorCommandRunner) Start(ctx context.Context) error {
	const operatorQueue = "operator-workers"

	stopResponders, err := serveCommandResponders(r.busConn, operatorQueue, r.commandResponders(ctx), r.logger)
	if err != nil {
		return err
	}
	defer stopResponders()

	// Hibernation wake: the BFF publishes at-most-once on wake.<cluster>.<ns>.<ctrl>
	// (nil payload; identity is in the subject). It does not fit the request/reply
	// subscription table above — it is a wildcard fire-and-forget subject whose
	// handler needs the subject to recover ns/name. Queue-subscribed so a single
	// leader replica services each wake.
	wakeHibernateSub, err := subscribeHibernationWake(r.busConn, r.cluster, operatorQueue,
		func(ns, name string) {
			r.reconciler.WakeHibernatedController(context.Background(), ns, name)
		}, r.logger)
	if err != nil {
		return fmt.Errorf("subscribe hibernation wake: %w", err)
	}
	defer func() {
		if err := wakeHibernateSub.Unsubscribe(); err != nil {
			r.logger.Warn("unsubscribe hibernation wake failed", "error", err)
		}
	}()

	// Ledger actions: the recorder publishes at-most-once on
	// varroa.ledger.actions.<cluster>. Each operator subscribes to the
	// subject of its own cluster only. The queue group spreads the actions
	// of one cluster across the replicas of that cluster's operator.
	ledgerActionSub, err := subscribeLedgerActions(r.busConn, r.cluster, operatorQueue,
		func(subject string, data []byte) {
			handleLedgerAction(context.Background(), r.logger, r.ledgerMetrics, subject, r.cluster, r.reconciler, r.forge, data)
		})
	if err != nil {
		return fmt.Errorf("subscribe ledger actions: %w", err)
	}
	defer func() {
		if err := ledgerActionSub.Unsubscribe(); err != nil {
			r.logger.Warn("unsubscribe ledger actions failed", "error", err)
		}
	}()

	r.logger.Info("operator command subscribers registered (leader)")

	// Webhook replay: drain queued webhooks for hibernated-then-woken controllers
	// and deliver them to the mite. Leader-gated (this runnable only starts on the
	// leader); the durable JetStream consumer survives failover. Runs until ctx is
	// cancelled (leadership lost / shutdown).
	replayDone := make(chan struct{})
	go func() {
		defer close(replayDone)
		if err := r.reconciler.RunWebhookReplay(ctx, r.busConn, r.cluster, r.busConn.Replicas()); err != nil && ctx.Err() == nil {
			r.logger.Error("webhook replay consumer exited", "error", err)
		}
	}()

	<-ctx.Done()
	<-replayDone
	r.logger.Info("operator command subscribers unregistered (lost leadership)")
	return nil
}

// subscribeHibernationWake queue-subscribes to the wake subjects of
// cluster and calls wake with the namespace and name of each well-formed
// subject. The Listener subscribes again after NATS denies the
// subscription, so a pod that starts before an authorization reload
// receives wakes after it.
func subscribeHibernationWake(conn *bus.Conn, cluster, queue string, wake func(ns, name string), logger *slog.Logger) (*bus.Listener, error) {
	return conn.Listen(bus.WakeSubjectWildcard(cluster), queue, func(subject string, _ []byte) {
		ns, name, ok := bus.ParseWakeSubject(subject)
		if !ok {
			logger.Warn("ignoring malformed wake subject", "subject", subject)
			return
		}
		wake(ns, name)
	})
}

func envDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Default().Warn("envInt: parse error, using fallback", "key", key, "value", v, "error", err)
		return fallback
	}
	return n
}

// localAuthPlan decides which local account runnables the operator starts.
// The user and group reconcilers run for local mode and for local accounts
// beside OIDC. The admin bootstrap runs only in local mode: beside OIDC, a
// break-glass account exists only when an operator declares it.
func localAuthPlan(authMode string, localAccounts bool) (reconcilers, bootstrapAdmin bool) {
	if authMode == "local" {
		return true, true
	}
	return localAccounts && authMode == "oidc", false
}

// controllerIssuer selects the issuer that Jenkins controllers trust for
// dashboard sessions. In local and ldap modes the BFF signs the sessions, so
// the BFF URL is the issuer and the controllers fetch its JWKS. Any other mode
// uses the configured OIDC issuer, which can be empty.
func controllerIssuer(authMode, oidcIssuer, bffURL string) (string, error) {
	switch authMode {
	case "local", "ldap":
		if bffURL == "" {
			return "", fmt.Errorf("auth-mode %s needs --bff-url: the BFF issues the sessions that controllers verify", authMode)
		}
		return bffURL, nil
	default:
		return oidcIssuer, nil
	}
}

// controllerLocalIssuer selects the issuer of local account sessions that
// Jenkins controllers check with the BFF. The BFF issues them in local mode
// and with local accounts beside OIDC. An LDAP session has no User object,
// so ldap mode answers "" and its sessions keep the offline check.
func controllerLocalIssuer(authMode string, localAccounts bool, bffURL string) string {
	if authMode == "local" || (authMode == "oidc" && localAccounts) {
		return bffURL
	}
	return ""
}

func envBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		slog.Default().Warn("envBool: parse error, using fallback", "key", key, "value", v, "error", err)
		return fallback
	}
	return b
}

type controllerStoreLister struct {
	store cache.Store
}

type provisioningDefaultsSetter interface {
	SetProvisioningDefaults(defaults *v1alpha1.ProvisioningDefaults)
}

func primeWakeRootDomain(ctx context.Context, store crdstore.Backend, setter provisioningDefaultsSetter, logger *slog.Logger) {
	d, err := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, store, "varroa-defaults", "")
	if err != nil {
		logger.Warn("initial provisioning defaults fetch for wake server", "error", err)
		return
	}
	if d != nil {
		setter.SetProvisioningDefaults(d)
	}
}

func (l controllerStoreLister) ListControllers() []*v1alpha1.Controller {
	items := l.store.List()
	controllers := make([]*v1alpha1.Controller, 0, len(items))
	for _, item := range items {
		if cr, ok := item.(*v1alpha1.Controller); ok {
			controllers = append(controllers, cr)
		}
	}
	return controllers
}

// reconcileAllVersionProfiles lists all JenkinsVersionProfile CRDs and
// reconciles each one via the profile reconciler.
func reconcileAllVersionProfiles(ctx context.Context, store crdstore.Backend, rec *controller.JenkinsVersionProfileReconciler, logger *slog.Logger) {
	profiles, err := crdstore.List[v1alpha1.JenkinsVersionProfile](ctx, store, "", "")
	if err != nil {
		logger.Warn("failed to list JenkinsVersionProfiles", "error", err)
		return
	}
	for _, p := range profiles {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: p.Name}}
		if _, err := rec.Reconcile(ctx, req); err != nil {
			logger.Warn("failed to reconcile JenkinsVersionProfile", "profile", p.Name, "error", err)
		}
	}
}

// profileCandidateBackoff tracks, per candidate name, the earliest time it
// is next eligible for reconciliation. It survives across ticks by design:
// reconcileAllProfileCandidates is called fresh on every tick, so any state
// declared inside it would reset each call and could never honor a
// RequeueAfter that ProfileCandidateReconciler.Reconcile asks for on a
// retryable path. The profile-candidate ticker runs single-threaded (leader
// gated, one tick at a time), so the map needs no synchronization.
type profileCandidateBackoff struct {
	next map[string]time.Time
	now  func() time.Time
}

func newProfileCandidateBackoff() *profileCandidateBackoff {
	return &profileCandidateBackoff{next: make(map[string]time.Time), now: time.Now}
}

// ready reports whether name is currently eligible for reconciliation.
func (b *profileCandidateBackoff) ready(name string) bool {
	until, backedOff := b.next[name]
	return !backedOff || !b.now().Before(until)
}

// record applies the RequeueAfter from a Reconcile result: a positive value
// defers the next attempt by that duration, and a zero value clears any
// existing backoff so the candidate reconciles on every tick again.
func (b *profileCandidateBackoff) record(name string, result reconcile.Result) {
	if result.RequeueAfter > 0 {
		b.next[name] = b.now().Add(result.RequeueAfter)
		return
	}
	delete(b.next, name)
}

// prune drops entries for candidates that no longer exist, so the map
// cannot grow without bound across a long-lived operator process.
func (b *profileCandidateBackoff) prune(present map[string]struct{}) {
	for name := range b.next {
		if _, ok := present[name]; !ok {
			delete(b.next, name)
		}
	}
}

// reconcileAllProfileCandidates lists all ProfileCandidate CRDs and
// reconciles each one due for reconciliation via the candidate reconciler,
// skipping any still inside a backoff window recorded from a prior
// RequeueAfter.
func reconcileAllProfileCandidates(ctx context.Context, store crdstore.Backend, rec reconcile.Reconciler, backoff *profileCandidateBackoff, logger *slog.Logger) {
	candidates, err := crdstore.List[v1alpha1.ProfileCandidate](ctx, store, "", "")
	if err != nil {
		logger.Warn("failed to list ProfileCandidates", "error", err)
		return
	}
	present := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		present[c.Name] = struct{}{}
		if !backoff.ready(c.Name) {
			continue
		}
		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: c.Name}}
		result, err := rec.Reconcile(ctx, req)
		if err != nil {
			logger.Warn("failed to reconcile ProfileCandidate", "candidate", c.Name, "error", err)
		}
		backoff.record(c.Name, result)
	}
	backoff.prune(present)
}

// reconcileAllTenants lists all Tenant CRDs and reconciles each one via the
// tenant reconciler.
func reconcileAllTenants(ctx context.Context, store crdstore.Backend, rec *controller.TenantReconciler, logger *slog.Logger) {
	tenants, err := crdstore.List[v1alpha1.Tenant](ctx, store, "", "")
	if err != nil {
		logger.Warn("failed to list Tenants", "error", err)
		return
	}
	for _, t := range tenants {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: t.Name}}
		if _, err := rec.Reconcile(ctx, req); err != nil {
			logger.Warn("failed to reconcile Tenant", "tenant", t.Name, "error", err)
		}
	}
}

// serialResponder is the limit of a subject whose handler runs one request
// at a time.
const serialResponder = 1

// composeConcurrency limits the bundle compose requests that the leader runs
// at a time on each compose subject. Each subject has its own slots, so the
// two compose subjects together can run twice this number. A compose can
// wait a long time on a git clone or an OCI pull. While a slot is free, the
// next compose starts at once. When every slot is in use, the next compose
// waits for a free slot.
const composeConcurrency = 4

// cellLintConcurrency limits the cells.lint requests that run at a time. One
// lint can wait 20 seconds on Jenkins, so a single slot would queue every
// other lint behind it.
const cellLintConcurrency = 4

// tenantDoorConcurrency limits the tenants.door requests that run at a time. A
// forge can send many deliveries at once, and each one waits for an API read.
const tenantDoorConcurrency = 4

// tenantSecretsConcurrency limits the tenants.secrets requests that run at a
// time. Each open tenant page sends one, and the BFF waits at most 2 seconds.
const tenantSecretsConcurrency = 4

// catalogDoorConcurrency limits the catalog.sourcedoor requests that run at a
// time. A stranger can send requests, and each one waits for two API reads.
const catalogDoorConcurrency = 4

// controllerLogsConcurrency limits the controllers.logs requests that run at
// a time. One read can wait 5 seconds on the kubelet, so a single slot would
// queue every other log read behind it.
const controllerLogsConcurrency = 4

// controllerPreviewConcurrency limits the controllers.preview requests that run
// at a time. The spec editor sends one after each pause in the typing, and one
// preview makes several API reads.
const controllerPreviewConcurrency = 4

// commandResponder is one request-reply subject of the operator command
// runner. A limit above serialResponder serves the subject through
// ServeRequestsConcurrently with that number of slots.
type commandResponder struct {
	name    string
	subject string
	handler bus.RequestHandler
	limit   int
}

// serveCommandResponders subscribes every responder in queue and returns a
// function that stops all of them. On a subscribe error it stops the
// responders that it already started and returns the error.
func serveCommandResponders(conn *bus.Conn, queue string, responders []commandResponder, logger *slog.Logger) (func(), error) {
	started := make([]*bus.Responder, 0, len(responders))
	names := make([]string, 0, len(responders))
	stop := func() {
		for i, sub := range started {
			if err := sub.Unsubscribe(); err != nil {
				logger.Warn("unsubscribe "+names[i]+" failed", "error", err)
			}
		}
	}
	for _, cr := range responders {
		var (
			sub *bus.Responder
			err error
		)
		if cr.limit > serialResponder {
			sub, err = conn.ServeRequestsConcurrently(cr.subject, queue, cr.limit, cr.handler)
		} else {
			sub, err = conn.ServeRequests(cr.subject, queue, cr.handler)
		}
		if err != nil {
			stop()
			return nil, fmt.Errorf("subscribe %s: %w", cr.name, err)
		}
		started = append(started, sub)
		names = append(names, cr.name)
	}
	return stop, nil
}

// commandResponders lists the request-reply subjects that the leader serves
// in the operator-workers queue group, with the handler and the concurrency
// limit of each subject. Only the leader runs this runner, so the queue group
// has one member. A serial subject holds each request until the request
// before it on that subject ends, for the whole cluster. Give a row a limit
// above serialResponder only after you make sure that its handler is safe
// for concurrent calls.
func (r *operatorCommandRunner) commandResponders(ctx context.Context) []commandResponder {
	responders := []commandResponder{
		{"reconcile", bus.OperatorReconcileSubject(r.cluster), func(data []byte) []byte {
			return handleReconcileRequest(ctx, r.logger, "reconcile", r.reconciler.ReconcileAction, data)
		}, serialResponder},
		{"hibernate", bus.OperatorHibernateSubject(r.cluster), func(data []byte) []byte {
			return handleHibernate(ctx, r.logger, r.reconciler, data)
		}, serialResponder},
		{"wake", bus.OperatorWakeSubject(r.cluster), func(data []byte) []byte {
			return handleWake(ctx, r.logger, r.reconciler, data)
		}, serialResponder},
		{"reprovision", bus.OperatorReprovisionSubject(r.cluster), func(data []byte) []byte {
			return handleReconcileRequest(ctx, r.logger, "reprovision", r.reconciler.ReprovisionAction, data)
		}, serialResponder},
		{"controllers.list", bus.OperatorControllersSubject(r.cluster, "list"), r.crud.HandleList, serialResponder},
		{"controllers.get", bus.OperatorControllersSubject(r.cluster, "get"), r.crud.HandleGet, serialResponder},
		{"controllers.create", bus.OperatorControllersSubject(r.cluster, "create"), r.crud.HandleCreate, serialResponder},
		{"controllers.update", bus.OperatorControllersSubject(r.cluster, "update"), r.crud.HandleUpdate, serialResponder},
		{"controllers.delete", bus.OperatorControllersSubject(r.cluster, "delete"), r.crud.HandleDelete, serialResponder},
		{"controllers.deletepod", bus.OperatorControllersSubject(r.cluster, "deletepod"), r.crud.HandleDeletePod, serialResponder},
		{"controllers.logs", bus.OperatorControllersSubject(r.cluster, "logs"), r.crud.HandleLogs, controllerLogsConcurrency},
		{"controllers.preview", bus.OperatorControllersSubject(r.cluster, "preview"), r.reconciler.HandlePreview, controllerPreviewConcurrency},
		{"cluster.drain", bus.OperatorClusterSubject(r.cluster, "drain"), func(data []byte) []byte {
			var req bus.ClusterDrainRequest
			if err := json.Unmarshal(data, &req); err != nil {
				resp, _ := json.Marshal(bus.ClusterDrainResponse{Error: "invalid request", Code: bus.CodeInvalid})
				return resp
			}
			bctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			st, err := r.lifecycle.Load(bctx)
			if err != nil {
				r.logger.Warn("cluster.drain: load failed", "error", err)
				resp, _ := json.Marshal(bus.ClusterDrainResponse{Error: err.Error(), Code: bus.CodeInternal})
				return resp
			}

			if st.State == bus.ClusterStateActive {
				if err := r.lifecycle.SetDraining(bctx, req.RequestedBy); err != nil {
					r.logger.Warn("cluster.drain: set draining failed", "error", err)
					resp, _ := json.Marshal(bus.ClusterDrainResponse{Error: err.Error(), Code: bus.CodeInternal})
					return resp
				}

				// Count controllers for activity event
				ctrlCount := 0
				if ctrls, listErr := crdstore.List[v1alpha1.Controller](bctx, r.crud.Store, "", ""); listErr == nil {
					ctrlCount = len(ctrls)
				}

				if r.activity != nil {
					r.activity.Publish(activity.Event{
						Type:    "cluster.drain.started",
						Source:  "operator",
						Actor:   req.RequestedBy,
						Message: fmt.Sprintf("cluster drain started (%d controllers)", ctrlCount),
					})
				}
				if r.beatNow != nil {
					r.beatNow()
				}
				resp, _ := json.Marshal(bus.ClusterDrainResponse{State: bus.ClusterStateDraining})
				return resp
			}

			// Idempotent: already draining/drained, reply current state with no side effects.
			resp, _ := json.Marshal(bus.ClusterDrainResponse{State: st.State})
			return resp
		}, serialResponder},
		{"cluster.draincancel", bus.OperatorClusterSubject(r.cluster, "draincancel"), func(data []byte) []byte {
			var req bus.ClusterDrainCancelRequest
			if err := json.Unmarshal(data, &req); err != nil {
				resp, _ := json.Marshal(bus.ClusterDrainCancelResponse{Error: "invalid request", Code: bus.CodeInvalid})
				return resp
			}
			bctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			st, err := r.lifecycle.Load(bctx)
			if err != nil {
				r.logger.Warn("cluster.draincancel: load failed", "error", err)
				resp, _ := json.Marshal(bus.ClusterDrainCancelResponse{Error: err.Error(), Code: bus.CodeInternal})
				return resp
			}

			if st.State == bus.ClusterStateActive {
				resp, _ := json.Marshal(bus.ClusterDrainCancelResponse{
					Error: "cluster is not draining",
					Code:  bus.CodeConflict,
				})
				return resp
			}

			// draining or drained → set active
			if err := r.lifecycle.SetActive(bctx); err != nil {
				r.logger.Warn("cluster.draincancel: set active failed", "error", err)
				resp, _ := json.Marshal(bus.ClusterDrainCancelResponse{Error: err.Error(), Code: bus.CodeInternal})
				return resp
			}

			if r.activity != nil {
				r.activity.Publish(activity.Event{
					Type:    "cluster.drain.canceled",
					Source:  "operator",
					Actor:   req.RequestedBy,
					Message: "cluster drain canceled",
				})
			}
			if r.beatNow != nil {
				r.beatNow()
			}
			resp, _ := json.Marshal(bus.ClusterDrainCancelResponse{State: bus.ClusterStateActive})
			return resp
		}, serialResponder},
		// BroodOps command handlers per design §3 (F2 cross-cluster brood ops).
		{"broodops.create", bus.OperatorBroodOpsSubject(r.cluster, "create"), r.broodOps.HandleCreate, serialResponder},
		{"broodops.get", bus.OperatorBroodOpsSubject(r.cluster, "get"), r.broodOps.HandleGet, serialResponder},
		{"broodops.list", bus.OperatorBroodOpsSubject(r.cluster, "list"), r.broodOps.HandleList, serialResponder},
		{"broodops.cancel", bus.OperatorBroodOpsSubject(r.cluster, "cancel"), r.broodOps.HandleCancel, serialResponder},
		{"broodops.suspend", bus.OperatorBroodOpsSubject(r.cluster, "suspend"), r.broodOps.HandleSuspend, serialResponder},
		{"broodops.preview", bus.OperatorBroodOpsSubject(r.cluster, "preview"), r.broodOps.HandlePreview, serialResponder},
		// BroodSchedules command handlers.
		{"broodschedules.create", bus.OperatorBroodSchedulesSubject(r.cluster, "create"), r.broodSchedules.HandleCreate, serialResponder},
		{"broodschedules.get", bus.OperatorBroodSchedulesSubject(r.cluster, "get"), r.broodSchedules.HandleGet, serialResponder},
		{"broodschedules.list", bus.OperatorBroodSchedulesSubject(r.cluster, "list"), r.broodSchedules.HandleList, serialResponder},
		{"broodschedules.delete", bus.OperatorBroodSchedulesSubject(r.cluster, "delete"), r.broodSchedules.HandleDelete, serialResponder},
		{"broodschedules.suspend", bus.OperatorBroodSchedulesSubject(r.cluster, "suspend"), r.broodSchedules.HandleSuspend, serialResponder},
		// Config CRUD handlers (bundles, catalog, rbac) — 27 subjects.
		{"bundles.list", bus.OperatorBundlesSubject(r.cluster, "list"), r.configCrud.HandleBundlesList, serialResponder},
		{"bundles.get", bus.OperatorBundlesSubject(r.cluster, "get"), r.configCrud.HandleBundlesGet, serialResponder},
		{"bundles.create", bus.OperatorBundlesSubject(r.cluster, "create"), r.configCrud.HandleBundlesCreate, serialResponder},
		{"bundles.update", bus.OperatorBundlesSubject(r.cluster, "update"), r.configCrud.HandleBundlesUpdate, serialResponder},
		{"bundles.delete", bus.OperatorBundlesSubject(r.cluster, "delete"), r.configCrud.HandleBundlesDelete, serialResponder},
		{"bundles.preview", bus.OperatorBundlesSubject(r.cluster, "preview"), r.configCrud.HandleBundlesPreview, composeConcurrency},
		{"bundles.pause", bus.OperatorBundlesSubject(r.cluster, "pause"), r.configCrud.HandleBundlesPause, serialResponder},
		{"bundles.resume", bus.OperatorBundlesSubject(r.cluster, "resume"), r.configCrud.HandleBundlesPause, serialResponder},
		{"bundles.tenantcontent", bus.OperatorBundlesSubject(r.cluster, "tenantcontent"), r.configCrud.HandleBundlesTenantContent, serialResponder},
		{"catalog.itemlist", bus.OperatorCatalogSubject(r.cluster, "itemlist"), r.configCrud.HandleItemsList, serialResponder},
		{"catalog.itemget", bus.OperatorCatalogSubject(r.cluster, "itemget"), r.configCrud.HandleItemsGet, serialResponder},
		{"catalog.sourcelist", bus.OperatorCatalogSubject(r.cluster, "sourcelist"), r.configCrud.HandleSourcesList, serialResponder},
		{"catalog.sourceget", bus.OperatorCatalogSubject(r.cluster, "sourceget"), r.configCrud.HandleSourcesGet, serialResponder},
		{"catalog.sourcecreate", bus.OperatorCatalogSubject(r.cluster, "sourcecreate"), r.configCrud.HandleSourcesCreate, serialResponder},
		{"catalog.sourceupdate", bus.OperatorCatalogSubject(r.cluster, "sourceupdate"), r.configCrud.HandleSourcesUpdate, serialResponder},
		{"catalog.sourcedelete", bus.OperatorCatalogSubject(r.cluster, "sourcedelete"), r.configCrud.HandleSourcesDelete, serialResponder},
		{"catalog.sourcesync", bus.OperatorCatalogSubject(r.cluster, "sourcesync"), r.configCrud.HandleSourceSync, serialResponder},
		{"catalog.sourcedoor", bus.OperatorCatalogSubject(r.cluster, "sourcedoor"), r.configCrud.HandleCatalogDoor, catalogDoorConcurrency},
		{"catalog.sourcewebhook", bus.OperatorCatalogSubject(r.cluster, "sourcewebhook"), r.configCrud.HandleCatalogWebhook, serialResponder},
		{"rbac.rolelist", bus.OperatorRbacSubject(r.cluster, "rolelist"), r.configCrud.HandleRolesList, serialResponder},
		{"rbac.roleget", bus.OperatorRbacSubject(r.cluster, "roleget"), r.configCrud.HandleRolesGet, serialResponder},
		{"rbac.rolecreate", bus.OperatorRbacSubject(r.cluster, "rolecreate"), r.configCrud.HandleRolesCreate, serialResponder},
		{"rbac.roleupdate", bus.OperatorRbacSubject(r.cluster, "roleupdate"), r.configCrud.HandleRolesUpdate, serialResponder},
		{"rbac.roledelete", bus.OperatorRbacSubject(r.cluster, "roledelete"), r.configCrud.HandleRolesDelete, serialResponder},
		{"rbac.bindinglist", bus.OperatorRbacSubject(r.cluster, "bindinglist"), r.configCrud.HandleBindingsList, serialResponder},
		{"rbac.bindingget", bus.OperatorRbacSubject(r.cluster, "bindingget"), r.configCrud.HandleBindingsGet, serialResponder},
		{"rbac.bindingcreate", bus.OperatorRbacSubject(r.cluster, "bindingcreate"), r.configCrud.HandleBindingsCreate, serialResponder},
		{"rbac.bindingupdate", bus.OperatorRbacSubject(r.cluster, "bindingupdate"), r.configCrud.HandleBindingsUpdate, serialResponder},
		{"rbac.bindingdelete", bus.OperatorRbacSubject(r.cluster, "bindingdelete"), r.configCrud.HandleBindingsDelete, serialResponder},
		{"provisioningdefaults.get", bus.OperatorProvisioningDefaultsSubject(r.cluster, "get"), r.configCrud.HandleProvisioningDefaultsGet, serialResponder},
		{"provisioningdefaults.update", bus.OperatorProvisioningDefaultsSubject(r.cluster, "update"), r.configCrud.HandleProvisioningDefaultsUpdate, serialResponder},
		{"versionprofiles.list", bus.OperatorVersionProfilesSubject(r.cluster, "list"), r.configCrud.HandleVersionProfilesList, serialResponder},
		{"versionprofiles.get", bus.OperatorVersionProfilesSubject(r.cluster, "get"), r.configCrud.HandleVersionProfilesGet, serialResponder},
		{"versionprofiles.create", bus.OperatorVersionProfilesSubject(r.cluster, "create"), r.configCrud.HandleVersionProfilesCreate, serialResponder},
		{"versionprofiles.update", bus.OperatorVersionProfilesSubject(r.cluster, "update"), r.configCrud.HandleVersionProfilesUpdate, serialResponder},
		{"versionprofiles.delete", bus.OperatorVersionProfilesSubject(r.cluster, "delete"), r.configCrud.HandleVersionProfilesDelete, serialResponder},
		{"versionprofiles.view", bus.OperatorVersionProfilesSubject(r.cluster, "view"), r.configCrud.HandleVersionProfilesView, serialResponder},
		{"cellpools.list", bus.OperatorCellPoolsSubject(r.cluster, "list"), r.configCrud.HandleCellPoolsList, serialResponder},
		{"cellpools.get", bus.OperatorCellPoolsSubject(r.cluster, "get"), r.configCrud.HandleCellPoolsGet, serialResponder},
		{"cellpools.scale", bus.OperatorCellPoolsSubject(r.cluster, "scale"), r.configCrud.HandleCellPoolsScale, serialResponder},
		{"cells.grants", bus.OperatorCellsSubject(r.cluster, "grants"), r.configCrud.HandleCellGrants, serialResponder},
		{"cells.lint", bus.OperatorCellsSubject(r.cluster, "lint"), r.configCrud.HandleCellLint, cellLintConcurrency},
		{"tenants.door", bus.OperatorTenantsSubject(r.cluster, "door"), r.configCrud.HandleTenantDoor, tenantDoorConcurrency},
		// Namespace discovery (F4 add-cluster-namespace-discovery).
		{"namespaces.list", bus.OperatorNamespacesSubject(r.cluster), r.crud.HandleNamespacesList, serialResponder},
	}
	// The assistant config subject is served only on a core with -assistant.
	if r.assistant {
		responders = append(responders, commandResponder{"assistantconfig.update", bus.OperatorAssistantConfigSubject(r.cluster, "update"), r.configCrud.HandleAssistantConfigUpdate, serialResponder})
		responders = append(responders,
			commandResponder{"assistantkeys.set", bus.OperatorAssistantKeysSubject(r.cluster, "set"), r.assistantKeys.HandleSet, serialResponder},
			commandResponder{"assistantkeys.clear", bus.OperatorAssistantKeysSubject(r.cluster, "clear"), r.assistantKeys.HandleClear, serialResponder},
		)
	}
	// The BFF reads a missing responder as an operator without the feature.
	if r.secretsEngine {
		responders = append(responders, commandResponder{"tenants.secrets", bus.OperatorTenantsSubject(r.cluster, "secrets"), r.configCrud.HandleTenantSecrets, tenantSecretsConcurrency})
	}
	return responders
}

// storeItemLookupAdapter adapts crdstore.Backend to bundle.ItemLookup.
type storeItemLookupAdapter struct {
	store crdstore.Backend
}

func (a storeItemLookupAdapter) GetCatalogItemCRD(ctx context.Context, name, namespace string) (*v1alpha1.CatalogItem, error) {
	return crdstore.Get[v1alpha1.CatalogItem](ctx, a.store, name, namespace)
}
