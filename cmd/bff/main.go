// Command bff is the Varroa Backend-For-Frontend tier. It serves the REST API
// and SSE event streams to the browser. It is stateless: all mite telemetry
// comes from the NATS bus, and OIDC JWT validation requires no server-side
// session. Multiple BFF replicas can run behind a load balancer.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/time/rate"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	taskcache "github.com/varroaci/varroa-jenkins/internal/agenttask/cache"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskrelay"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	agenttaskauth "github.com/varroaci/varroa-jenkins/internal/auth/agenttask"
	ldappkg "github.com/varroaci/varroa-jenkins/internal/auth/ldap"
	localpkg "github.com/varroaci/varroa-jenkins/internal/auth/local"
	"github.com/varroaci/varroa-jenkins/internal/auth/schedule"
	tenantagentauth "github.com/varroaci/varroa-jenkins/internal/auth/tenantagent"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/election"
	"github.com/varroaci/varroa-jenkins/internal/forgerelay"
	"github.com/varroaci/varroa-jenkins/internal/logging"
	mcp "github.com/varroaci/varroa-jenkins/internal/mcp"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver"
	oauthstore "github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
	rbac "github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
	tenantagentcache "github.com/varroaci/varroa-jenkins/internal/tenantagent/cache"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

var version = "dev"

func main() {
	port := flag.Int("port", 8080, "HTTP listen port")
	busURL := flag.String("bus-url", "", "NATS bus URL")
	busUser := flag.String("bus-user", "bff", "NATS bus username")
	busPassFile := flag.String("bus-pass-file", "", "Path to NATS bus password file (overrides BUS_PASSWORD env)")
	busCAFile := flag.String("bus-ca-file", "", "Path to NATS bus CA certificate file")
	oidcIssuer := flag.String("oidc-issuer", "", "OIDC issuer URL")
	oidcClientID := flag.String("oidc-client-id", "", "OIDC client ID")
	oidcClientSecret := flag.String("oidc-client-secret", "", "OIDC client secret")
	oidcRedirectURL := flag.String("oidc-redirect-url", "", "OIDC redirect URL")
	defaultRead := flag.Bool("default-read", false, "Allow any authenticated user to read controllers without explicit binding")
	oidcCookieDomain := flag.String("oidc-cookie-domain", envDefault("VARROA_COOKIE_DOMAIN", ""), "domain for varroa_token cookie (e.g. .example.com)")
	oidcScopes := flag.String("oidc-scopes", envDefault("VARROA_OIDC_SCOPES", "openid,profile,email,groups"), "comma-separated OIDC scopes")
	ldapURL := flag.String("ldap-url", envDefault("VARROA_LDAP_URL", ""), "LDAP server URL (ldap:// or ldaps://)")
	ldapBindDNTemplate := flag.String("ldap-bind-dn-template", envDefault("VARROA_LDAP_BIND_DN_TEMPLATE", ""), "LDAP direct-bind DN template (e.g. uid=%s,ou=people,dc=example,dc=com)")
	ldapUserSearchBase := flag.String("ldap-user-search-base", envDefault("VARROA_LDAP_USER_SEARCH_BASE", ""), "LDAP user search base DN")
	ldapUserSearchFilter := flag.String("ldap-user-search-filter", envDefault("VARROA_LDAP_USER_SEARCH_FILTER", "(uid=%s)"), "LDAP user search filter")
	ldapUserEmailAttr := flag.String("ldap-user-email-attr", envDefault("VARROA_LDAP_USER_EMAIL_ATTR", "mail"), "LDAP user email attribute")
	ldapUserNameAttr := flag.String("ldap-user-name-attr", envDefault("VARROA_LDAP_USER_NAME_ATTR", "cn"), "LDAP user display name attribute")
	ldapServiceAccountDN := flag.String("ldap-service-account-dn", envDefault("VARROA_LDAP_SERVICE_ACCOUNT_DN", ""), "LDAP service account DN for search-then-bind")
	ldapServiceAccountPassword := flag.String("ldap-service-account-password", envDefault("VARROA_LDAP_SERVICE_ACCOUNT_PASSWORD", ""), "LDAP service account password")
	ldapGroupSearchBase := flag.String("ldap-group-search-base", envDefault("VARROA_LDAP_GROUP_SEARCH_BASE", ""), "LDAP group search base DN")
	ldapGroupSearchFilter := flag.String("ldap-group-search-filter", envDefault("VARROA_LDAP_GROUP_SEARCH_FILTER", "(member=%s)"), "LDAP group search filter")
	ldapGroupNameAttr := flag.String("ldap-group-name-attr", envDefault("VARROA_LDAP_GROUP_NAME_ATTR", "cn"), "LDAP group name attribute")
	ldapStartTLS := flag.Bool("ldap-start-tls", false, "Enable STARTTLS on plain ldap:// connections")
	ldapInsecureSkipVerify := flag.Bool("ldap-insecure-skip-verify", false, "UNSAFE — disables TLS verification (testing only); prefer --ldap-ca-cert-file")
	ldapCACertFile := flag.String("ldap-ca-cert-file", envDefault("VARROA_LDAP_CA_CERT_FILE", ""), "Path to a PEM CA bundle used to verify the LDAP server certificate")
	kubeconfigPath := flag.String("kubeconfig", "", "Explicit kubeconfig path")
	authMode := flag.String("auth-mode", envDefault("VARROA_AUTH_MODE", "oidc"), "Auth mode: oidc, local, or ldap")
	bffURL := flag.String("bff-url", envDefault("VARROA_BFF_URL", ""), "BFF URL (required when auth-mode=local or ldap, or with --local-accounts)")
	localAccounts := flag.Bool("local-accounts", envDefault("VARROA_LOCAL_ACCOUNTS", "") == "true", "Accept declared local accounts beside OIDC (auth-mode=oidc only)")
	dashboardURL := flag.String("dashboard-url", envDefault("VARROA_DASHBOARD_URL", ""), "External dashboard URL (required in OIDC mode; absolute HTTPS origin)")
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFormat := flag.String("log-format", "text", "Log format: text, json")
	flag.Parse()

	level, err := logging.ParseLevel(*logLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --log-level %q: %v\n", *logLevel, err)
		os.Exit(1)
	}
	logger := logging.New(level, *logFormat, os.Stderr).With("binary", "bff")
	slog.SetDefault(logger)

	cluster, err := bus.ClusterFromEnv()
	if err != nil {
		logger.Error("invalid cluster name", "error", err)
		os.Exit(1)
	}
	logger.Info("cluster identity", "cluster", cluster)

	_ = os.Setenv("VARROA_SERVICE_NAME", "varroa-bff")
	telemetryShutdown := telemetry.InitTelemetry(context.Background())
	if !telemetry.Disabled() {
		logger = telemetry.LogHandler(logger)
		slog.SetDefault(logger)
	}
	telemetryDisabled := telemetry.Disabled()
	defer func() {
		if telemetryShutdown != nil {
			if err := telemetryShutdown(context.Background()); err != nil {
				logger.Warn("telemetry shutdown failed", "error", err)
			}
		}
	}()
	_ = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") // consumed at route registration

	// Validate dashboard URL.
	if *dashboardURL != "" {
		v, err := validateDashboardURL(*dashboardURL)
		if err != nil {
			logger.Error(err.Error(), "url", *dashboardURL)
			os.Exit(1)
		}
		*dashboardURL = v
	} else if *authMode == "oidc" {
		logger.Error("--dashboard-url is required in OIDC auth mode")
		os.Exit(1)
	}
	if *localAccounts && *authMode != "oidc" {
		logger.Error("--local-accounts is only valid with auth-mode=oidc", "authMode", *authMode)
		os.Exit(1)
	}

	operatorNamespace := controller.ResolveOperatorNamespace(logger)
	managedNamespaces := os.Getenv("MANAGED_NAMESPACES")

	// --- Kubernetes client (for CRUD operations on CRDs) ---
	var clientsetClient *controller.ClientsetClient
	var client controller.ResourceClient
	if *kubeconfigPath != "" {
		var err error
		clientsetClient, err = controller.NewClientsetClientWithKubeconfig(*kubeconfigPath)
		if err != nil {
			logger.Error("failed to create clientset client (kubeconfig)", "error", err)
			os.Exit(1)
		}
	} else {
		var err error
		clientsetClient, err = controller.NewClientsetClient()
		if err != nil {
			logger.Error("failed to create clientset client", "error", err)
			os.Exit(1)
		}
	}
	client = clientsetClient

	// --- Resolve OIDC flags from env vars if not set ---
	if *oidcIssuer == "" {
		*oidcIssuer = os.Getenv("VARROA_OIDC_ISSUER")
	}
	if *oidcClientID == "" {
		*oidcClientID = os.Getenv("VARROA_OIDC_CLIENT_ID")
	}
	if *oidcClientID == schedule.Audience {
		logger.Error("oidc-client-id must not equal the reserved schedule audience", "value", *oidcClientID)
		os.Exit(1)
	}
	if *oidcClientSecret == "" {
		*oidcClientSecret = os.Getenv("VARROA_OIDC_CLIENT_SECRET")
	}
	if *oidcRedirectURL == "" {
		*oidcRedirectURL = os.Getenv("VARROA_OIDC_REDIRECT_URL")
	}

	// Each /api/ route needs the authentication middleware, and the
	// middleware needs a provider. Stop when the mode cannot build one.
	if err := checkAuthConfig(*authMode, *oidcIssuer, *bffURL, *ldapURL, *localAccounts); err != nil {
		logger.Error("invalid auth configuration; the BFF does not start", "authMode", *authMode, "error", err)
		os.Exit(1)
	}

	// --- Bus connection ---
	if *busURL == "" {
		*busURL = os.Getenv("VARROA_BUS_URL")
	}

	// Bus credentials: the file path is the production form because it is
	// re-read on every reconnect and so follows a rotated Secret; the env var
	// is the fallback for local runs with no mounted file.
	busCfg := bus.Config{
		Username:    *busUser,
		CAFile:      *busCAFile,
		InboxPrefix: "_INBOX_bff",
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
	if err := busConn.RegisterMetrics(meterProvider.Meter("varroa-bff"), "bff"); err != nil {
		logger.Warn("failed to register bus metrics", "error", err)
	}
	// JetStream replica count for streams and KV buckets (from the NATS cluster
	// size, clamped 1..3 by the chart). Even hive-mode BFFs read the core's
	// replica count via this env. Values < 1 are clamped to 1 by SetReplicas.
	busConn.SetReplicas(jetStreamReplicasFromEnv())
	logger.Info("connected to NATS bus", "url", busConn.NATSConn().ConnectedUrl(), "jetStreamReplicas", busConn.Replicas())

	// --- Mite read model (KV-backed, reads from gateway; read-only, no inbound subscriptions) ---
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
	clustersKV, err := busConn.EnsureKV(bus.KVClustersBucket, bus.ClusterEntryTTL)
	if err != nil {
		logger.Error("failed to create clusters KV", "error", err)
		os.Exit(1)
	}
	clusterDir := bus.NewClusterDirectory(clustersKV)
	readModel := transport.NewBusReadModel(cluster, busConn, snapshotKV, presenceKV)
	miteTransport := transport.NewBusReadModelTransport(readModel)

	// Every auth mode needs the shared mite signing key. The BFF signs stream
	// tickets, local sessions, and Jenkins tokens with it, and verifies schedule
	// tokens with it. The operator creates the Secret. The BFF only reads it.
	tokenSigner, err := loadMiteSigningKey(context.Background(), clientsetClient.Clientset(), operatorNamespace,
		signingKeyWaitTimeout, signingKeyPoll, logger)
	if err != nil {
		logger.Error("failed to load the mite signing key; exiting so Kubernetes restarts the BFF",
			"namespace", operatorNamespace, "secret", miteSigningKeySecretName, "error", err)
		os.Exit(1)
	}
	logger.Info("loaded mite signing key from Secret",
		"namespace", operatorNamespace, "secret", miteSigningKeySecretName, "kid", tokenSigner.KID())

	// --- SSE bus fanout (replaces Broadcaster) ---
	fanout := sse.NewBusFanout(busConn)
	fanout.Logger = logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The assistant runtime is built before the fanout starts, so the fanout
	// subscribes to the session notices only when the assistant is on.
	assistantPEM, err := tokenSigner.Signer().PrivateKeyPEM()
	if err != nil {
		logger.Error("failed to export the mite signing key for the assistant", "error", err)
		os.Exit(1)
	}
	assistantRT, err := buildAssistant(ctx, os.Getenv("VARROA_ASSISTANT_ENABLED") == "true", os.Getenv("VARROA_RECORDSTORE_DSN"),
		cluster, assistantPEM, clientsetClient.DynamicClient(), busConn.Publish, logger)
	if err != nil {
		logger.Error("assistant did not start", "error", err)
		os.Exit(1)
	}
	fanout.AgentSessions = assistantRT != nil
	go func() {
		if err := fanout.Start(ctx); err != nil {
			logger.Error("sse fanout error", "error", err)
		}
	}()

	// --- Live run notification fanout (one key per cluster and tenant) ---
	runFanout, err := sse.NewRunFanout(busConn, meterProvider)
	if err != nil {
		logger.Error("failed to create run fanout", "error", err)
		os.Exit(1)
	}
	runFanout.Logger = logger
	go func() {
		if err := runFanout.Start(ctx); err != nil {
			logger.Error("run fanout error", "error", err)
		}
	}()

	// --- Cluster membership gauge (15s ticker) ---
	go func() {
		gauge, _ := meterProvider.Meter("varroa-bff").Int64Gauge("varroa.clusters.known",
			metric.WithDescription("Member clusters currently present in varroa_clusters"))
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if cs, err := clusterDir.List(); err == nil {
					gauge.Record(ctx, int64(len(cs)))
				}
			}
		}
	}()

	// --- Activity stream lifecycle + persistence ---
	// The recorder owns the varroa_activity stream's create/update
	// lifecycle; the BFF creates and updates no JetStream stream for
	// activity. History reads go through deps.Backfill, wired below from
	// the record store when one is configured; the live feed stays on
	// BusFanout's own activity.> subscription (started above), the BFF's
	// only subscription to that subject.
	if err := busConn.EnsureStream(bus.WebhookStreamConfig(
		bus.WebhookStreamName, busConn.Replicas(),
	)); err != nil {
		logger.Error("failed to ensure webhook stream", "error", err)
		os.Exit(1)
	}
	agentTasksOn := os.Getenv("VARROA_AGENT_TASKS") == "1"
	if agentTasksOn {
		if err := busConn.EnsureStream(startreq.StreamConfig(busConn.Replicas())); err != nil {
			logger.Error("failed to ensure the agent task start stream", "error", err)
			os.Exit(1)
		}
	}

	// Construct the activity Publisher (always present; publishes to bus
	// regardless of whether the record store is configured).
	actPub := activity.NewPublisherFromEnv(os.Getenv, cluster, busConn, activity.AckedOptions{
		Logger: logger, Meter: meterProvider.Meter("varroa-bff"), Component: "bff"})
	defer actPub.Close(activity.CloseTimeout)
	// Jenkins-source events are published by the gateway to the per-controller
	// activity.<ns>.<controller> subjects (see internal/mite/bus_handler.go), so
	// they reach the recorder's activity consumer and BusFanout's live feed
	// like every other activity event — no dedicated events.activity
	// subscriber is needed here.

	// --- RBAC informers and authorizer ---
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
		&unstructured.Unstructured{},
		0,
		cache.Indexers{},
	)
	if err := roleInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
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
		&unstructured.Unstructured{},
		0,
		cache.Indexers{rbac.BySubjectIndex: rbac.SubjectIndexFunc},
	)
	if err := roleBindingInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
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
		&unstructured.Unstructured{},
		0,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
	)
	if err := controllerInformer.SetTransform(api.ControllerCacheTransform); err != nil {
		logger.Error("failed to set transform on controller informer", "error", err)
		os.Exit(1)
	}
	controllerLister := api.NewIndexerControllerLister(controllerInformer.GetIndexer())

	// Tenant informer, built like the five above. It feeds the Tenant-membership
	// path of tenant capability resolution (internal/rbac EffectiveTenantCapabilities).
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

	// Runner informer feeds the agent WebSocket door's token index (design
	// D7): every add or update event re-indexes the object's current
	// status.token, and every delete event drops it.
	runnerTokenIndex := api.NewRunnerTokenIndex()
	runnerGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "runners"}
	runnerInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(runnerGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(runnerGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{},
		0,
		cache.Indexers{},
	)
	if err := runnerInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}
		runner := &v1alpha1.Runner{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, runner); err != nil {
			return nil, err
		}
		return runner, nil
	}); err != nil {
		logger.Error("failed to set transform on runner informer", "error", err)
		os.Exit(1)
	}
	if _, err := runnerInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) { indexRunnerToken(runnerTokenIndex, obj) },
		UpdateFunc: func(_, newObj interface{}) {
			indexRunnerToken(runnerTokenIndex, newObj)
		},
		DeleteFunc: func(obj interface{}) { unindexRunnerToken(runnerTokenIndex, obj) },
	}); err != nil {
		logger.Error("failed to add event handler on runner informer", "error", err)
		os.Exit(1)
	}

	// User informer: the cell grants read resolves each User subject to the
	// Jenkins principal of its person, as the operator does for member roles.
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

	// Group informer: the local provider reads the present groups of a local
	// session from it, together with the User informer, on each request.
	groupGVR := schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "groups"}
	groupInformer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return dynamicClient.Resource(groupGVR).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return dynamicClient.Resource(groupGVR).Watch(ctx, options)
			},
		},
		&unstructured.Unstructured{},
		0,
		localpkg.GroupIndexers(),
	)
	if err := groupInformer.SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}
		group := &v1alpha1.Group{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, group); err != nil {
			return nil, err
		}
		return group, nil
	}); err != nil {
		logger.Error("failed to set transform on group informer", "error", err)
		os.Exit(1)
	}
	localDirectory := localpkg.NewCacheDirectory(userInformer.GetIndexer(), groupInformer.GetIndexer(), operatorNamespace)

	userClaims := auth.ParseClaimNames(envDefault("VARROA_OIDC_USER_CLAIM", "preferred_username,sub"))
	groupClaims := auth.ParseClaimNames(envDefault("VARROA_OIDC_GROUP_CLAIM", "groups"))
	rbacResolver := rbac.NewResolver(roleInformer, roleBindingInformer, jenkinsRoleInformer, jenkinsRoleBindingInformer, controllerInformer, tenantInformer, *defaultRead,
		userClaims)
	// The cell grants read must resolve the same User principals as the operator.
	rbacResolver.SetUserDirectory(userInformer.GetIndexer(), operatorNamespace)
	authorizer := api.NewAuthorizer(rbacResolver, *defaultRead)
	configBrood := api.NewBusConfigBrood(cluster, busConn, client, clientsetClient, logger)
	// The assistant reads and writes its AssistantConfig through the same brood.
	if assistantRT != nil {
		if op, ok := configBrood.(api.AssistantOperator); ok {
			assistantRT.Operator = op
		}
	}
	rbacFederation := api.NewRBACFederationReconciler(
		roleInformer.GetStore(),
		roleBindingInformer.GetStore(),
		jenkinsRoleInformer.GetStore(),
		configBrood,
		clientsetClient,
		clustersKV,
		cluster,
		logger,
	)
	rbacFederation.SetTenantMemberSubjectExpander(rbacResolver.TenantMemberSubjectExpander)
	registerRBACFederationHandlers(roleInformer, roleBindingInformer, userInformer, rbacFederation, logger)

	// Start informers and wait for cache sync.
	go roleInformer.Run(ctx.Done())
	go roleBindingInformer.Run(ctx.Done())
	go controllerInformer.Run(ctx.Done())
	go jenkinsRoleInformer.Run(ctx.Done())
	go jenkinsRoleBindingInformer.Run(ctx.Done())
	go tenantInformer.Run(ctx.Done())
	go runnerInformer.Run(ctx.Done())
	go userInformer.Run(ctx.Done())
	go groupInformer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(),
		roleInformer.HasSynced,
		roleBindingInformer.HasSynced,
		controllerInformer.HasSynced,
		jenkinsRoleInformer.HasSynced,
		jenkinsRoleBindingInformer.HasSynced,
		tenantInformer.HasSynced,
		runnerInformer.HasSynced,
		userInformer.HasSynced,
		groupInformer.HasSynced,
	) {
		logger.Error("failed to sync RBAC informer caches")
		os.Exit(1)
	}
	go runRBACFederationLeaderElection(ctx, clientsetClient.Clientset(), operatorNamespace, rbacFederation, logger)

	// --- API dependencies ---
	reconcilerProxy := controller.NewNATSReconcilerProxy(busConn)

	// Derive dashboard host for path-mode host-equality check.
	dashboardHost := ""
	if (*authMode == "local" || *authMode == "ldap") && *bffURL != "" {
		if u, err := url.Parse(*bffURL); err == nil {
			dashboardHost = u.Hostname()
		}
	} else if *oidcRedirectURL != "" {
		if u, err := url.Parse(*oidcRedirectURL); err == nil {
			dashboardHost = u.Hostname()
		}
	}

	// Determine whether cookies should use Secure flag.
	// Only disable for explicitly validated HTTP local-development URLs.
	secureCookies := true
	if du, err := url.Parse(*dashboardURL); err == nil && du.Scheme == "http" {
		secureCookies = false
	}

	apiDeps := &api.Dependencies{
		Authorizer:        authorizer,
		Client:            client,
		Store:             clientsetClient, // *ClientsetClient implements crdstore.Backend
		Controllers:       controllerLister,
		MiteRegistry:      miteTransport,
		Broadcaster:       fanout, // bus-backed fanout replaces the in-process Broadcaster
		RunFanout:         runFanout,
		ActivityPublisher: actPub,
		OperatorNamespace: operatorNamespace,
		ManagedNamespaces: managedNamespaces,
		Logger:            logger,
		Reconciler:        reconcilerProxy,
		DashboardHost:     dashboardHost,
		DashboardURL:      *dashboardURL,
		SecureCookies:     secureCookies,
		Brood:             api.NewBusBrood(cluster, busConn, clusterDir, client, clientsetClient, controllerLister, logger),
		BusConn:           busConn,
		BroodOps:          api.NewBusBroodOps(cluster, busConn, clusterDir, client, clientsetClient, logger),
		BroodSchedules:    api.NewBusBroodSchedules(cluster, busConn, clusterDir, logger),
		ConfigBrood:       configBrood,
		RunnerTokenIndex:  runnerTokenIndex,
		AgentTasks:        agentTasksOn,
	}
	// Fleet plugin inventory reader: the classified accessor T2.1 publishes
	// through the transport. Always wired when the transport exists.
	apiDeps.FleetPluginInventory = api.NewFleetInventoryReader(miteTransport)
	if ucURL := os.Getenv("VARROA_UPDATE_CENTER_URL"); ucURL != "" {
		apiDeps.UpdateCenterInventory = api.NewUpdateCenterInventoryClient(ucURL, &http.Client{Timeout: 10 * time.Second})
		// The BFF is the only component that authenticates a real user, so it is
		// the only one that can attribute an upload — hence it, and not varroactl,
		// holds the update center's import token. A generous timeout: the upload
		// carries up to 256 MiB and the update center may fetch dependencies
		// before responding.
		if token := os.Getenv("VARROA_UPDATE_CENTER_IMPORT_TOKEN"); token != "" {
			apiDeps.UpdateCenterUploader = api.NewUpdateCenterUploadClient(ucURL, token, &http.Client{Timeout: 15 * time.Minute})
		} else {
			logger.Warn("VARROA_UPDATE_CENTER_IMPORT_TOKEN not set — plugin uploads will return update-center-unreachable")
		}
	}
	// The chart renders cells.maxTenantsPerCell into the operator and into
	// the BFF from one value. The BFF uses it as the second tier of the
	// effective tenant cap on the cell usage reads.
	if raw := os.Getenv("VARROA_CELLS_MAX_TENANTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			logger.Warn("VARROA_CELLS_MAX_TENANTS is not a whole tenant count; the cell usage reads fall back to the compiled default", "value", raw, "error", err)
		case n <= 0:
			logger.Warn("VARROA_CELLS_MAX_TENANTS must be at least 1; the cell usage reads fall back to the compiled default", "value", raw)
		default:
			apiDeps.CellMaxTenants = n
		}
	}
	// The chart renders jenkins.upstreamURL into the operator and the BFF from
	// one value. The BFF only reports the state; the operator reads the URL.
	apiDeps.JenkinsUpstream = controller.ClassifyJenkinsUpstream(controller.JenkinsUpstreamURLFromEnv(os.LookupEnv))
	if dsn := os.Getenv("VARROA_RECORDSTORE_DSN"); dsn != "" {
		activityRetentionDays := 0
		if raw := os.Getenv("VARROA_ACTIVITY_RETENTION_DAYS"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				activityRetentionDays = n
			} else {
				logger.Warn("VARROA_ACTIVITY_RETENTION_DAYS is not a whole day count; activity cursors will never expire", "value", raw, "error", err)
			}
		}
		reader, rsPool, err := openRecordStoreReader(ctx, dsn, activityRetentionDays, logger)
		if err != nil {
			logger.Error("failed to open record store pool", "error", err)
		} else {
			apiDeps.RecordStore = reader
			apiDeps.Backfill = recordstore.NewActivityBackfill(reader)
			// A Tenant that a member cluster places has no object on this
			// cluster. The run fence reads its creation time from the
			// placement rows.
			authorizer.SetMemberTenantClock(api.NewPlacementClock(ctx, reader, cluster, logger))
			// The force release goes to the recorder, which owns every
			// write to varroa.fleet_locks. It needs the bus for that.
			if busConn != nil {
				apiDeps.FleetLockReleaser = api.NewBusFleetLockReleaser(busConn)
				// The run notes go to the recorder, which owns every write to
				// varroa.run_notes.
				apiDeps.RunNotePoster = api.NewBusRunNotePoster(busConn)
				// The dismiss record of a run goes to the recorder too.
				apiDeps.RunDismisser = api.NewBusRunDismisser(busConn)
				// The dismiss record of a note goes to the recorder too.
				apiDeps.RunNoteDismisser = api.NewBusRunNoteDismisser(busConn)
				// The Tenant agent tools reach the operator's forge answers and
				// the recorder's webhook responder over the bus. The core
				// cluster answers every forge request.
				apiDeps.ForgeRelay = forgerelay.Relay{Conn: busConn}
				apiDeps.ForgePermission = forgerelay.Relay{Conn: busConn}
				apiDeps.WebhookEnqueuer = api.NewBusWebhookEnqueuer(busConn)
				apiDeps.CoreCluster = cluster
				// The key file is mounted only when agentRunner is on. The
				// cache needs the TenantAgent RBAC rule that the same flag renders.
				if os.Getenv("VARROA_TENANT_AGENT_KEY_FILE") != "" {
					tenantAgents := tenantagentcache.New(dynamicClient, operatorNamespace, logger)
					go tenantAgents.Run(ctx)
					apiDeps.TenantAgents = tenantAgents
				}
			}

			apiDeps.RecordStoreRunRetention = 365 * 24 * time.Hour
			if raw := os.Getenv("VARROA_RETENTION_RUNS"); raw != "" {
				if d, err := recordstore.ParseRetention(raw); err == nil {
					apiDeps.RecordStoreRunRetention = d
				} else {
					logger.Warn("VARROA_RETENTION_RUNS is invalid; using the 365d default", "value", raw, "error", err)
				}
			}

			if blobURL := os.Getenv("VARROA_BLOBSTORE_URL"); blobURL != "" {
				store, err := blob.Open(context.Background(), blobURL, rsPool)
				if err != nil {
					logger.Error("failed to open blob store", "error", err)
				} else {
					apiDeps.BlobStore = store
				}
			} else {
				logger.Warn("VARROA_BLOBSTORE_URL not set; the pipelines log and artifact paths will return 503")
			}
		}
	} else {
		logger.Warn("VARROA_RECORDSTORE_DSN not set; activity history reads are unavailable (deps.Backfill is nil)")
	}
	// The pipelines tenant resolver maps a {tenant} URL segment onto tenants
	// through Tenant CRDs and the brood router. The record store adds the
	// placement rows of Tenants that a member cluster holds; a nil store
	// leaves that step off.
	var placements api.TenantPlacementReader
	if apiDeps.RecordStore != nil {
		placements = apiDeps.RecordStore
	}
	apiDeps.TenantResolver = api.NewTenantTenantResolver(apiDeps.Store, apiDeps.Brood, apiDeps.Authorizer,
		api.WithMemberPlacements(placements))
	apiDeps.JenkinsTokenSigner = tokenSigner
	if apiDeps.AgentTasks {
		maxPerTenant, err := taskaccept.MaxPerTenantFromEnv()
		if err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		agentTasks := taskcache.New(dynamicClient, maxPerTenant, logger)
		go agentTasks.Run(ctx)
		apiDeps.AgentTaskSource = agentTasks
		apiDeps.AgentTaskProbeCanaryHost = os.Getenv("VARROA_AGENT_TASKS_PROBE_CANARY_HOST")
		if apiDeps.AgentTaskOptions, err = validate.OptionsFromEnv(); err != nil {
			logger.Error("agent tasks", "error", err)
			os.Exit(1)
		}
		if busConn != nil {
			expiry := approvalExpiry(assistantRT)
			bundles, limit, err := ensureTaskBundles(busConn, expiry)
			if err != nil {
				logger.Error("agent tasks", "error", err)
				os.Exit(1)
			}
			apiDeps.AgentTaskBundles, apiDeps.AgentTaskMaxBundleBytes = bundles, limit
			go followApprovalExpiry(ctx, busConn, expiry, func() time.Duration { return approvalExpiry(assistantRT) }, bundleExpiryCheck, logger)
			apiDeps.AgentTaskRelay = taskrelay.Relay{Conn: busConn}
			apiDeps.AgentTaskStart = func(ctx context.Context, r startreq.StartRequest) error {
				return startreq.Publish(ctx, busConn, r)
			}
		}
	}

	// The assistant runtime is set below, so the reader looks it up on each call.
	taskSessions := agentTaskSessions{deps: apiDeps}
	if apiDeps.AgentTasks {
		apiDeps.TaskRun = taskSessions.run
	}

	// One MCP server serves the HTTP endpoint and the assistant's in-process host.
	mcpSrv := mcp.NewServer(apiDeps)
	if assistantRT != nil {
		assistantRT.HostFor = func(c *auth.Claims) loop.ToolHost { return mcp.NewInProcessHost(mcpSrv, c) }
		assistantRT.HostForOrigin = func(c *auth.Claims, origin string) loop.ToolHost {
			return mcp.NewInProcessHostWithOrigin(mcpSrv, c, origin)
		}
		apiDeps.Assistant = assistantRT
		// The supervisor of the agent runner owns each run of an agent task. With
		// the feature off no supervisor runs, so the sweep ends a leftover run.
		var skip []agent.SessionKind
		if apiDeps.AgentTasks {
			skip = []agent.SessionKind{agent.KindAgentTask}
		}
		go loop.StartSweeper(ctx, assistantRT.Store, time.Minute, skip, api.DeleteExpiredBundle(apiDeps), logger)
		if apiDeps.AgentTaskBundles != nil {
			go sweepBundles(ctx, apiDeps.AgentTaskBundles, assistantRT.Store, bundleSweepEvery, logger)
		}
		logger.Info("assistant enabled", "cluster", cluster)
	}

	// Create a controller-runtime client for read-only CRD operations
	// (e.g., ResolveTargets preview). Uses the same REST config as the
	// dynamic client above.
	{
		crScheme := runtime.NewScheme()
		_ = clientgoscheme.AddToScheme(crScheme)
		_ = v1alpha1.AddToScheme(crScheme)
		crClient, crErr := crclient.New(clientsetClient.RESTConfig(), crclient.Options{Scheme: crScheme})
		if crErr != nil {
			logger.Error("failed to create controller-runtime client", "error", crErr)
			os.Exit(1)
		}
		apiDeps.CRClient = crClient
	}
	apiDeps.ObsNormalizer = api.NewObservatoryNormalizer(apiDeps.MiteRegistry, apiDeps.ObsBackends)
	apiDeps.VersionProfileReconciler = controller.NewJenkinsVersionProfileReconciler(client, clientsetClient, operatorNamespace, logger)
	apiServer := api.NewServer(apiDeps)

	// --- API key verifier (long-lived credentials) ---
	keyVerifier := apikey.NewVerifier(bffKeyStore{clientsetClient, clientsetClient}, operatorNamespace)
	apiDeps.KeyVerifier = keyVerifier
	// A User delete through any path, kubectl included, revokes the keys of
	// that object and evicts them from the cache of this replica.
	if _, err := userInformer.AddEventHandler(keyVerifier.UserDeleteHandler(logger)); err != nil {
		logger.Error("failed to add the API key handler on the user informer", "error", err)
		os.Exit(1)
	}

	// --- HTTP routes ---
	mux := http.NewServeMux()
	mux.Handle("/metrics", telemetry.MetricsAuthMiddleware(promhttp.Handler()))
	mux.Handle("/healthz", telemetry.HealthzHandlerWithBus(busConn.Connected))
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "ok")
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"component": "bff", "version": version})
	})
	// OIDC auth endpoints (registered before /api/v1/ catch-all for priority).
	mux.HandleFunc("/api/v1/auth/login", apiServer.HandleOIDCLogin)
	mux.HandleFunc("/api/v1/callback", apiServer.HandleOIDCCallback)
	otelEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if !telemetry.Disabled() && otelEndpoint != "" {
		var fanoutCh = make(chan []byte, 256)
		go func() {
			for range fanoutCh {
				continue // TODO: deserialize OTLP-HTTP, forward via otlptracegrpc
			}
		}()
		ipLimiter := &ipRateLimiter{limiters: make(map[string]*rateLimiterEntry)}
		mux.Handle("/api/v1/otel/v1/traces", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !ipLimiter.allow(parseClientIP(r)) {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			select {
			case fanoutCh <- body:
			default:
			}
			w.WriteHeader(http.StatusOK)
		}))
	}
	mux.Handle("/api/v1/", api.NewRouter(apiDeps))
	// Hibernation wake surface at the host root (unauthenticated, token-guarded;
	// AuthMiddleware passes through non-/api/ paths).
	mux.HandleFunc(hibernationDoorPattern, apiServer.HandleHibernationDispatch)
	// Agent WebSocket door (design D7/D8) at the host root, beside the
	// hibernation surface above: unauthenticated, token-guarded by the URL
	// itself.
	mux.HandleFunc(runnerDoorPattern, apiServer.HandleRunnerDoor)
	// Build badge door at the host root: unauthenticated, token-guarded by the
	// URL itself.
	mux.HandleFunc(api.JobBadgePattern, apiServer.HandleJobBadge)

	// --- Auth provider construction ---
	var provider auth.Provider
	signer := tokenSigner.Signer()
	scheduleVerifier := schedule.NewVerifier(signer)
	switch *authMode {
	case "local":
		lp := localpkg.New(signer, bffUserStore{clientsetClient, client}, localDirectory, operatorNamespace, *bffURL, *oidcClientID, 8*time.Hour, *oidcCookieDomain)
		apiDeps.Local = lp
		provider = lp
		logger.Info("local auth provider initialized", "bffURL", *bffURL, "kid", signer.KID())

		// Mount OIDC discovery endpoints.
		if cfg, jwks, ok2 := provider.Discovery(); ok2 {
			mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(cfg)
			})
			mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(jwks)
			})
		}

	case "ldap":
		if *ldapCACertFile != "" && *ldapInsecureSkipVerify {
			logger.Error("--ldap-ca-cert-file and --ldap-insecure-skip-verify are mutually exclusive (a CA means 'verify against this')")
			os.Exit(1)
		}
		var ldapCACert []byte
		if *ldapCACertFile != "" {
			b, err := os.ReadFile(*ldapCACertFile)
			if err != nil {
				logger.Error("failed to read --ldap-ca-cert-file", "path", *ldapCACertFile, "error", err)
				os.Exit(1)
			}
			ldapCACert = b
		}

		cfg := ldappkg.Config{
			URL:                    *ldapURL,
			BindDNTemplate:         *ldapBindDNTemplate,
			ServiceAccountDN:       *ldapServiceAccountDN,
			ServiceAccountPassword: *ldapServiceAccountPassword,
			StartTLS:               *ldapStartTLS,
			InsecureSkipVerify:     *ldapInsecureSkipVerify,
			CACert:                 ldapCACert,
		}
		if *ldapUserSearchBase != "" {
			cfg.UserSearch = &ldappkg.UserSearchConfig{
				BaseDN:    *ldapUserSearchBase,
				Filter:    *ldapUserSearchFilter,
				EmailAttr: *ldapUserEmailAttr,
				NameAttr:  *ldapUserNameAttr,
			}
		}
		if *ldapGroupSearchBase != "" {
			cfg.GroupSearch = &ldappkg.GroupSearchConfig{
				BaseDN:   *ldapGroupSearchBase,
				Filter:   *ldapGroupSearchFilter,
				NameAttr: *ldapGroupNameAttr,
			}
		}
		lp := ldappkg.New(signer, cfg, *bffURL, *oidcClientID, 8*time.Hour, *oidcCookieDomain)
		apiDeps.LDAP = lp
		provider = lp
		logger.Info("ldap auth provider initialized", "bffURL", *bffURL, "kid", signer.KID(), "ldapURL", *ldapURL)

		// Mount OIDC discovery endpoints.
		if cfg2, jwks, ok2 := provider.Discovery(); ok2 {
			mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(cfg2)
			})
			mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(jwks)
			})
		}

	case "oidc":
		stateSecretStr := os.Getenv("OIDC_STATE_SECRET")
		if len(stateSecretStr) < 32 {
			logger.Error("OIDC_STATE_SECRET must be at least 32 bytes in OIDC mode", "length", len(stateSecretStr))
			os.Exit(1)
		}
		apiDeps.OIDCStateSecret = []byte(stateSecretStr)

		validator, err := auth.NewValidator(context.Background(), *oidcIssuer, *oidcClientID, *oidcClientSecret, *oidcRedirectURL, *oidcScopes)
		if err != nil {
			logger.Error("failed to create OIDC validator", "error", err)
			os.Exit(1)
		}
		validator.SetCookieDomain(*oidcCookieDomain)
		validator.SetClaimNames(userClaims, groupClaims)
		provider = validator

		logger.Info("OIDC auth enabled", "issuer", *oidcIssuer, "endSessionSupported", validator.EndSessionEndpoint() != "")

		if *localAccounts {
			lp := localpkg.New(signer, bffUserStore{clientsetClient, client}, localDirectory, operatorNamespace, *bffURL, *oidcClientID, 8*time.Hour, *oidcCookieDomain)
			lp.SetBesideOIDC(true)
			apiDeps.Local = lp
			provider = auth.NewMultiProvider(validator, lp, *bffURL)
			logger.Info("local accounts enabled beside OIDC", "localIssuer", *bffURL, "kid", signer.KID())

			// Controllers fetch the local issuer keys from these endpoints.
			if cfg, jwks, ok2 := lp.Discovery(); ok2 {
				mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Write(cfg)
				})
				mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Write(jwks)
				})
			}
		}
	}

	apiDeps.Auth = provider

	// --- MCP OAuth ---
	// The server is built only when OAuth is effective and a provider exists.
	oauthCfg, err := oauthserver.LoadConfig()
	if err != nil {
		logger.Error("invalid MCP OAuth configuration", "error", err)
		os.Exit(1)
	}
	oauthOn, oauthIssuer, oauthReason := oauthserver.Effective(oauthCfg.Enabled, *dashboardURL)
	if oauthOn && provider == nil {
		oauthOn, oauthIssuer, oauthReason = false, "", "the BFF has no authentication provider"
	}
	if oauthCfg.Enabled && !oauthOn {
		logger.Warn("MCP OAuth is off", "reason", oauthReason)
	}
	var oauthSrv *oauthserver.Server
	var oauthVerifier *oauthserver.Verifier
	if oauthOn {
		oauthStore, err := openOAuthStore(ctx, func() (*oauthstore.Store, error) {
			return oauthstore.New(busConn, oauthstore.Config{
				RefreshIdleTTL: oauthCfg.RefreshIdleTTL,
				MaxPending:     oauthCfg.DCRMaxPending,
				Logger:         logger,
			})
		}, oauthStoreWait, oauthStorePause, logger)
		if err != nil {
			logger.Error("failed to open the MCP OAuth store", "error", err)
			os.Exit(1)
		}
		oauthSrv, err = oauthserver.NewServer(oauthCfg, oauthIssuer, oauthStore, clientsetClient, operatorNamespace, auth.AuthMode(*authMode), logger)
		if err != nil {
			logger.Error("failed to build the MCP OAuth server", "error", err)
			os.Exit(1)
		}
		// Set only here, so a nil server never becomes a non-nil interface.
		// The handlers read the field at request time.
		apiDeps.OAuthAdmin = oauthSrv
		// Each committed revocation publishes its grant ID to every replica
		// and writes its event. A User delete through any path, kubectl
		// included, revokes the grants of that object.
		oauthSrv.SetEvents(apiDeps.ActivityPublisher, busConn.Publish)
		if _, err := userInformer.AddEventHandler(oauthSrv.UserDeleteHandler(logger)); err != nil {
			logger.Error("failed to add the MCP OAuth handler on the user informer", "error", err)
			os.Exit(1)
		}
		oauthSrv.Register(mux)
		oauthSrv.RegisterMetadata(mux)
		oauthVerifier = oauthSrv.Verifier()
		if err := oauthVerifier.Start(ctx, busConn); err != nil {
			logger.Error("failed to subscribe to the MCP OAuth revocations", "error", err)
			os.Exit(1)
		}
		logger.Info("MCP OAuth is on", "issuer", oauthIssuer)
	}
	apiDeps.MCPOAuth = oauthOn

	// Populate identity configuration for the identity-settings endpoint.
	apiDeps.IdentityConfig = api.IdentityConfig{
		Mode:          *authMode,
		Issuer:        *oidcIssuer,
		ClientID:      *oidcClientID,
		Scopes:        parseScopes(*oidcScopes),
		CookieDomain:  *oidcCookieDomain,
		DefaultRead:   *defaultRead,
		LocalAccounts: *localAccounts,
	}

	// Stream-ticket issuer and verifier for header-less SSE auth. Every auth
	// mode mints tickets with the shared signer.
	apiDeps.TicketIssuer = auth.NewTicketIssuer(signer, *bffURL, 30*time.Second)
	ticketVerifier := auth.NewTicketVerifier(signer.PublicKey(), *bffURL)

	// A Tenant agent token is verified only when the runner is on, which is the
	// only time the key file is mounted. The verifier answers the cached
	// TenantAgent for the token's UID and the session principal for its sid.
	var tenantAgentVerifier auth.TenantAgentVerifier
	if apiDeps.TenantAgents != nil && os.Getenv("VARROA_TENANT_AGENT_KEY_FILE") != "" {
		tav, err := tenantagentauth.NewVerifier(os.Getenv("VARROA_TENANT_AGENT_KEY_FILE"), apiDeps.TenantAgents,
			func(ctx context.Context, id uuid.UUID) (string, error) {
				if apiDeps.Assistant == nil || apiDeps.Assistant.Store == nil {
					return "", errors.New("assistant store is not configured")
				}
				sess, err := apiDeps.Assistant.Store.GetSession(ctx, id)
				if err != nil {
					return "", err
				}
				return sess.Principal, nil
			})
		if err != nil {
			logger.Error("tenant agent verifier", "error", err)
			os.Exit(1)
		}
		tenantAgentVerifier = tav
	}

	// A session token of an agent task run is verified with the same key file.
	var agentTaskVerifier auth.TenantAgentVerifier
	if apiDeps.AgentTasks && os.Getenv("VARROA_TENANT_AGENT_KEY_FILE") != "" {
		atv, err := agenttaskauth.NewVerifier(os.Getenv("VARROA_TENANT_AGENT_KEY_FILE"), taskSessions, apiDeps.AgentTaskSource)
		if err != nil {
			logger.Error("agent task verifier", "error", err)
			os.Exit(1)
		}
		agentTaskVerifier = atv
	}

	authCfg := auth.MiddlewareConfig{
		Provider:            provider,
		KeyVerifier:         keyVerifier,
		TicketVerifier:      ticketVerifier,
		ScheduleVerifier:    scheduleVerifier,
		TenantAgentVerifier: tenantAgentVerifier,
		AgentTaskVerifier:   agentTaskVerifier,
		OAuthEnabled:        oauthOn,
	}
	if oauthOn {
		authCfg.ResourceMetadataURL = oauthIssuer + "/.well-known/oauth-protected-resource/api/v1/mcp"
		authCfg.OAuthVerifier = oauthVerifier
	}
	// MCP endpoint for AI agent tool discovery and invocation. The exact path
	// wins over the /api/v1/ subtree in any order of registration. The scope
	// gate refuses a write tool call of a read-only OAuth grant.
	mux.Handle("/api/v1/mcp", mcp.ScopeGate(mcpSrv, authCfg.ResourceMetadataURL, mcp.HTTPHandler(mcpSrv)))
	authHandler, err := apiHandler(mux, authCfg, !telemetryDisabled, logger)
	if err != nil {
		logger.Error("the BFF does not start", "authMode", *authMode, "error", err)
		os.Exit(1)
	}

	// The Origin guard of /api/v1/mcp runs before authentication, also with
	// OAuth off.
	authHandler = mcp.OriginGuard(mcp.AllowedOrigins(*dashboardURL, parseScopes(os.Getenv("VARROA_MCP_ALLOWED_ORIGINS"))), authHandler)

	// --- Start HTTP ---
	addr := fmt.Sprintf(":%d", *port)
	srv := &http.Server{
		Addr:    addr,
		Handler: authHandler,
	}
	go func() {
		logger.Info("BFF listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("HTTP server error", "error", err)
			os.Exit(1)
		}
	}()

	// --- Wait for shutdown ---
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("BFF shutting down...")
	cancel()
	_ = srv.Shutdown(context.Background())
}

// parseScopes splits a comma-separated scope string, trimming whitespace.
func parseScopes(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, s := range parts {
		s = strings.TrimSpace(s)
		if s != "" {
			result = append(result, s)
		}
	}
	return result
}

func envDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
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

// indexRunnerToken re-indexes a Runner informer object's current
// status.token under its name (design D7). A non-Runner object, or one
// with no minted token, is a no-op.
func indexRunnerToken(idx *api.RunnerTokenIndex, obj interface{}) {
	runner, ok := obj.(*v1alpha1.Runner)
	if !ok {
		return
	}
	idx.Put(runner.Name, runner.Status.Token)
}

// unindexRunnerToken drops a deleted Runner's index entry. It also
// unwraps cache.DeletedFinalStateUnknown, the tombstone the informer
// delivers when a delete event is missed and only later reconciled.
func unindexRunnerToken(idx *api.RunnerTokenIndex, obj interface{}) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	runner, ok := obj.(*v1alpha1.Runner)
	if !ok {
		return
	}
	idx.Remove(runner.Name)
}

func registerRBACFederationHandlers(roleInformer, bindingInformer, userInformer cache.SharedIndexInformer, reconciler *api.RBACFederationReconciler, logger *slog.Logger) {
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { reconciler.Enqueue() },
		UpdateFunc: func(oldObj, newObj interface{}) { reconciler.Enqueue() },
		DeleteFunc: func(obj interface{}) { reconciler.Enqueue() },
	}
	if _, err := roleInformer.AddEventHandler(handler); err != nil {
		logger.Warn("failed to register VarroaRole federation handler", "error", err)
	}
	if _, err := bindingInformer.AddEventHandler(handler); err != nil {
		logger.Warn("failed to register VarroaRoleBinding federation handler", "error", err)
	}
	// A User change can move the Jenkins principal of a tenant member copy.
	if _, err := userInformer.AddEventHandler(handler); err != nil {
		logger.Warn("failed to register User federation handler", "error", err)
	}
}

func runRBACFederationLeaderElection(ctx context.Context, clientset kubernetes.Interface, namespace string, reconciler *api.RBACFederationReconciler, logger *slog.Logger) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown"
	}
	identity := fmt.Sprintf("%s-%d", hostname, os.Getpid())
	lock, err := resourcelock.New(
		resourcelock.LeasesResourceLock,
		namespace,
		"varroa-rbac-federation",
		clientset.CoreV1(),
		clientset.CoordinationV1(),
		resourcelock.ResourceLockConfig{Identity: identity},
	)
	if err != nil {
		logger.Error("failed to create RBAC federation lease lock", "error", err)
		return
	}
	err = election.Run(ctx, lock, "varroa-rbac-federation", func(leaderCtx context.Context) {
		logger.Info("started RBAC federation leader loop", "lease", "varroa-rbac-federation", "identity", identity)
		reconciler.Run(leaderCtx)
		logger.Warn("stopped RBAC federation leader loop", "lease", "varroa-rbac-federation", "identity", identity)
	})
	if err != nil {
		logger.Error("RBAC federation leader election stopped", "error", err)
	}
}

var _ = apierrors.IsNotFound // keep apierrors import

type ipRateLimiter struct {
	mu       sync.Mutex
	limiters map[string]*rateLimiterEntry
}

type rateLimiterEntry struct {
	limiter  *rate.Limiter
	lastUsed time.Time
}

func (irl *ipRateLimiter) allow(ip string) bool {
	irl.mu.Lock()
	entry, ok := irl.limiters[ip]
	if !ok {
		if len(irl.limiters) > 10000 {
			irl.mu.Unlock()
			return false // drop under attack
		}
		entry = &rateLimiterEntry{limiter: rate.NewLimiter(100, 200), lastUsed: time.Now()}
		irl.limiters[ip] = entry
	}
	entry.lastUsed = time.Now()
	irl.mu.Unlock()
	return entry.limiter.Allow()
}

func parseClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// bffKeyStore adapts *ClientsetClient + crdstore.Backend to apikey.keyStore.
type bffKeyStore struct {
	client *controller.ClientsetClient
	store  crdstore.Backend
}

func (s bffKeyStore) GetUserCRD(ctx context.Context, name, namespace string) (*v1alpha1.User, error) {
	return crdstore.Get[v1alpha1.User](ctx, s.store, name, namespace)
}
func (s bffKeyStore) GetSecret(ctx context.Context, name, namespace string) (map[string][]byte, error) {
	return s.client.GetSecret(ctx, name, namespace)
}
func (s bffKeyStore) CreateSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error {
	return s.client.CreateSecretExclusive(ctx, name, namespace, labels, data)
}
func (s bffKeyStore) PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error {
	return s.client.PatchSecretData(ctx, name, namespace, data)
}
func (s bffKeyStore) DeleteSecret(ctx context.Context, name, namespace string) error {
	return s.client.DeleteSecret(ctx, name, namespace)
}
func (s bffKeyStore) ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error) {
	return s.client.ListSecrets(ctx, namespace, labelSelector)
}
func (s bffKeyStore) ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error) {
	return crdstore.List[v1alpha1.Group](ctx, s.store, "", "")
}

// bffUserStore adapts crdstore.Backend + ResourceClient to local.userStore.
type bffUserStore struct {
	store  crdstore.Backend
	client controller.ResourceClient
}

func (s bffUserStore) GetUserCRD(ctx context.Context, name, ns string) (*v1alpha1.User, error) {
	return crdstore.Get[v1alpha1.User](ctx, s.store, name, ns)
}
func (s bffUserStore) MutateUserCRD(ctx context.Context, name, ns string, mutate func(*v1alpha1.User) (bool, error)) (bool, error) {
	return crdstore.Mutate[v1alpha1.User](ctx, s.store, name, ns, mutate)
}
func (s bffUserStore) PatchUserStatus(ctx context.Context, name, ns string, st *v1alpha1.UserStatus) error {
	return crdstore.PatchStatus[v1alpha1.User](ctx, s.store, name, ns, st)
}
func (s bffUserStore) ClearUserPassword(ctx context.Context, name, ns string) error {
	return s.client.ClearUserPassword(ctx, name, ns)
}
func (s bffUserStore) ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error) {
	return crdstore.List[v1alpha1.Group](ctx, s.store, "", "")
}
