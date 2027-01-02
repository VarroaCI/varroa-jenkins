package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/controller/pluginlock"
	"github.com/varroaci/varroa-jenkins/internal/controller/rehydrate"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/keylock"
	"github.com/varroaci/varroa-jenkins/internal/mite"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
	"github.com/varroaci/varroa-jenkins/internal/plugininv"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/tenancy"
	"github.com/varroaci/varroa-jenkins/internal/transport"
	"github.com/varroaci/varroa-jenkins/internal/updatecenter/ucmeta"
)

const (
	// provisioningTimeout is the base provisioning budget when
	// ProvisioningDefaults sets no provisioningTimeoutSec.
	provisioningTimeout = 5 * time.Minute
	// maxProvisioningCredit bounds the image-pull and plugin-download time that
	// does not count against the budget, so a step that never ends cannot hold
	// provisioning forever.
	maxProvisioningCredit       = 15 * time.Minute
	pluginRollTimeout           = 10 * time.Minute
	finalizerName               = "varroa.dev/finalizer"
	annotationAllowAdminLockout = "varroa.dev/allow-admin-lockout"
	annotationWakeRequested     = "varroa.dev/wake-requested"    // RFC3339Nano stamp; never consumed
	annotationForceReprovision  = "varroa.dev/force-reprovision" // RFC3339Nano stamp; consumed by the owner
	// annotationReprovisionRequest is the RFC3339Nano time at which the owner
	// consumed the newest annotationForceReprovision. It is never consumed: each
	// desired-state command repeats it, and the mite acts on it one time.
	annotationReprovisionRequest = "varroa.dev/reprovision-request"

	// defaultMaxConcurrentReconciles limits how many controllers can be in Reconcile() at once.
	defaultMaxConcurrentReconciles = 8

	// defaultApproveLockWait leaves the approve time for its own work
	// inside the 60-second approve request.
	defaultApproveLockWait = 20 * time.Second

	// minReconcileInterval is the floor for per-controller interval configuration.
	minReconcileInterval = 10 * time.Second

	// defaultReconcileInterval is used when no policy or ProvisioningDefaults are configured.
	defaultReconcileInterval = 30 * time.Second

	// restartHeadroomSec is the budget that the termination grace of the pod
	// adds to DrainTimeoutSeconds, so the kubelet does not kill the pod
	// during the drain.
	restartHeadroomSec int64 = 600
)

func (r *Reconciler) reconcileFleetPodLabel(ctx context.Context, cr *v1alpha1.Controller) {
	patched, err := r.client.EnsureStatefulSetPodLabel(ctx, cr.Namespace, controllerPrefix(cr), "app.kubernetes.io/managed-by", "varroa-operator")
	if err != nil {
		r.Logger.Error("failed to label controller pods for fleet netpol", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return
	}
	if patched {
		r.Logger.Info("labeled controller pods for fleet netpol; rolling", "controller", cr.Namespace+"/"+cr.Name)
	}
}

// controllerMetrics holds the instruments the Reconciler records on the
// "varroa-operator" meter. NewReconciler builds them from the provider it
// receives, so a test reads the values through its own provider.
type controllerMetrics struct {
	reconcileDuration       metric.Int64Histogram
	reconcileErrors         metric.Int64Counter
	reconcileBlockedGauge   metric.Int64Gauge
	jcascResolveDuration    metric.Float64Histogram
	pluginLockConflictGauge metric.Int64Gauge
	miteImageStaleGauge     metric.Int64Gauge
	imperativeResultsTotal  metric.Int64Counter
}

// newControllerMetrics creates the Reconciler instruments on the
// "varroa-operator" meter of mp.
func newControllerMetrics(mp metric.MeterProvider) controllerMetrics {
	m := mp.Meter("varroa-operator")
	var cm controllerMetrics
	cm.reconcileDuration, _ = m.Int64Histogram("varroa.reconcile.duration",
		metric.WithUnit("ms"),
		metric.WithDescription("Reconciler tick duration"),
	)
	cm.reconcileErrors, _ = m.Int64Counter("varroa.reconcile.errors",
		metric.WithDescription("Reconciler error count"),
	)
	cm.reconcileBlockedGauge, _ = m.Int64Gauge("varroa.controller.reconcile.blocked",
		metric.WithDescription("1 if the controller's reconcile loop is currently blocked by an unresolved error, 0 otherwise"),
	)
	cm.jcascResolveDuration, _ = m.Float64Histogram("varroa.jcasc.resolve.duration",
		metric.WithUnit("s"),
	)
	cm.pluginLockConflictGauge, _ = m.Int64Gauge("varroa.controller.plugin_lock_conflict",
		metric.WithDescription("1 if ConditionPluginConflict is currently True for the controller, 0 otherwise (mirrors ConditionPluginConflict)"),
	)
	cm.miteImageStaleGauge, _ = m.Int64Gauge("varroa.controller.mite_image_stale",
		metric.WithDescription("1 if the controller's running mite image differs from the operator-desired image, 0 if current"),
	)
	cm.imperativeResultsTotal, _ = m.Int64Counter("varroa.imperative_command.results",
		metric.WithDescription("Imperative command results from the mite, labelled by kind and outcome"),
	)
	return cm
}

// miteTokenEntry caches a signed JWT for a mite together with its expiry.
type miteTokenEntry struct {
	token string
	exp   time.Time
}

// Reconciler reconciles Controller CRs.
type Reconciler struct {
	metrics         controllerMetrics
	Resolver        *bundle.Resolver
	Composer        *bundle.Composer
	rbacGenerator   *rbac.Generator
	client          ResourceClient
	store           crdstore.Backend
	miteTransport   transport.Transport
	tokenSigner     *mite.TokenSigner
	miteTokenSigner *mite.MiteTokenSigner
	miteTokenMu     sync.Mutex
	miteTokens      map[string]miteTokenEntry // key "ns/name"; cached signed JWT
	lastMiteEpoch   map[string]int64          // key "ns/name"; for reconnect detect
	// sentReprovision holds the reprovision request of the last delivered push,
	// by "ns/name". miteTokenMu guards it.
	sentReprovision map[string]string
	// secretsState and engineEgress are nil with the secrets engine off.
	secretsState        *SecretsStateSender
	engineEgress        *EngineEgress
	agentTasksState     *AgentTasksStateSender
	varroaEndpoint      string
	varroaRedirectURL   string
	clusterName         string
	disconnectedTicks   map[string]int // streamLossMisses counter per "ns/name"; guarded by disconnectedTicksMu
	disconnectedTicksMu sync.Mutex
	presenceFaults      map[string]time.Time // newest failed presence read per "ns/name"; guarded by presenceFaultsMu; written only by notePresenceFault
	presenceFaultsMu    sync.Mutex
	bootCauses          map[string]bootCauseEntry // last-restart boot cause per "ns/name"; guarded by bootCauseMu; mutated only by jenkinsBootCauseFor and forgetBootCause
	bootCauseMu         sync.Mutex
	Logger              *slog.Logger
	caPEM               string
	ucBaseURL           string // VARROA_UPDATE_CENTER_URL, read once at boot
	jenkinsUpstreamURL  string // VARROA_JENKINS_UPSTREAM_URL, read once at boot; "" turns the upstream reads off
	claimGate           string // VARROA_CLAIM_GATE, read once at boot; "0" or "1"
	claimTimeoutMS      int    // VARROA_CLAIM_TIMEOUT_MS, read once at boot; 0 means unset
	blobstoreURL        string // VARROA_BLOBSTORE_URL, read once at boot; drives the artifact-storage fragment
	artifactSecretBase  string // VARROA_ARTIFACT_SECRET, read once at boot; a base Secret name, "" disables artifact storage
	// miteTelemetryEnv is VARROA_MITE_TELEMETRY_ENV, read once at boot.
	miteTelemetryEnv []corev1.EnvVar
	// artifactSTS is the STS issuing configuration; a zero value keeps the
	// static Secret path. artifactIssuer, artifactNow, and artifactFailures
	// serve STS mode only (artifactsts.go).
	artifactSTS      ArtifactSTSConfig
	artifactIssuer   artifactIssuer
	artifactNow      func() time.Time
	artifactFailures artifactIssueFailures

	reconcileEvents   chan event.GenericEvent // controller-runtime source.Channel: on-demand reconcile enqueue (wired in SetupWithManager)
	activityPublisher *activity.Publisher
	seenControllers   map[string]bool // key: "namespace/name", prevents duplicate created events
	wakePort          int32
	wakeEnabled       bool
	wakePodMu         sync.Mutex
	wakePodIPs        []string
	wakePodFetchedAt  time.Time
	wakeSliceMu       sync.Mutex
	wakeSliceState    map[types.NamespacedName]bool // true only after confirmed absence

	// per-controller fields
	maxConcurrentReconciles int                            // max concurrent Controller reconciles
	provisioningDefaults    *v1alpha1.ProvisioningDefaults // cached defaults, refreshed each fetch
	provisioningDefaultsMu  sync.Mutex                     // guards provisioningDefaults
	operatorNamespace       string                         // namespace where the operator runs; for reading profile contentRef CMs
	// versionRollGate decides whether a detected version/image delta may roll now.
	// Default allows everything; change B (guard-version-upgrade-path) installs a
	// real gate at construction. Contract: design.md section 4 of fix-version-driven-upgrade.
	versionRollGate func(ctx context.Context, cr *v1alpha1.Controller, currentImage, targetImage string) (allow bool, reason, message string)
	tenancy         *tenancy.Classifier // namespace classifier for the operator gate; nil ⇒ gate skipped
	cellsConfig     CellsConfig         // warm pool, tenant cap, unready grace, and cell NetworkPolicy shape; read once at boot

	// shardRing and shardSet provide shard-based ownership gating for
	// active/active controller reconciliation. Nil ⇒ owns all (pre-wire default).
	shardRing *sharding.Ring
	shardSet  *sharding.ShardSet

	// announce sends the C6 tenant.sync "announce" request (design D6,
	// D7). A nil func makes announceSingleTenantPlacement a no-op, which is
	// visible (the fence never opens for a controller with no cell role)
	// rather than a panic.
	announce cells.Announcer

	// recordsFunc sends the C6 tenant.sync "records" request (design D6,
	// tasks 5.7/5.8). A nil func makes attachCellRehydration a no-op for
	// every cell, which is visible (the Rehydrated condition stays
	// RehydrationPending) rather than a panic.
	recordsFunc cells.RecordsFunc
	// homesFunc sends the tenant.sync "homes" request: one tenant's
	// member list and its job home map. A nil func leaves tenant_homes
	// empty on every desired state, which costs at most one refused
	// claim the fence corrects.
	//
	// homesCache holds the last answer for each cell key and tenant, so a
	// failed call keeps the previous map for that tick.
	homesFunc  cells.HomesFunc
	homesMu    sync.Mutex
	homesCache map[string]cells.HomesResult
	// buildJobSeed renders one job's rehydration seed (design D4,
	// tasks 5.7/5.8). Production wires rehydrate.BuildJobSeed; a test
	// injects a fake that fails for a chosen job path, to prove a
	// render failure keeps that job's fence open instead of vanishing
	// from the accounting.
	buildJobSeed func(jr rehydrate.JobRecords, n int, jenkinsHome string, opts rehydrate.Options) (rehydrate.JobSeed, error)
	// buildBundle encodes the cell's selection into one bundle.
	// Production wires rehydrate.BuildBundle; a test injects a failure,
	// to prove a tick whose bundle build fails stamps no entry.
	buildBundle func(result rehydrate.BudgetResult) (*mitev1.RehydrationBundle, error)
	// numberSeededJobs tracks, per cell key ("ns/name"), the job paths a
	// prior tick's number-only bundle already covered AND a matching
	// DesiredStateResult confirmed applied, on one cell instance (design.md
	// D4 order 4, task 5.7). Losing it (an operator restart) costs one
	// harmless repeated round: design.md D5's write rule 3 makes resending
	// an already-seeded nextBuildNumber a no-op.
	numberSeededJobs map[string]*numberSeededSet
	// rehydrationInFlight tracks, per cell key, the delivered
	// rehydration push that has no result yet, with the number-only block
	// it carried (task 5.7). markRehydrationSent writes it after a
	// delivered push; the result drain consumes it. Losing it (an
	// operator restart or a shard move) costs one more send of the
	// bundle on the next tick.
	rehydrationInFlight map[string]*rehydrationPush
	// repoProbe caches the forge verdicts that release deferred branch
	// jobs of a repository the forge confirms gone. It is in memory only.
	repoProbe repoProbeState
	// numberCacheMu guards numberSeededJobs, rehydrationInFlight, and
	// rehydrationPendingSince: up to maxConcurrentReconciles cells
	// reconcile at once and each touches only its own key, but the
	// outer maps are shared.
	numberCacheMu sync.Mutex
	// rehydrationPendingSince tracks, per cell key + tenant, when a
	// tenant's current placement generation and cell instance first
	// became pending (task 6.3's deadline anchor). Guarded by
	// numberCacheMu. Losing it (an operator restart) restarts the
	// deadline clock, which is an accepted, harmless degradation.
	rehydrationPendingSince map[string]rehydrationPendingMark

	// downloadProbe checks an explicit plugin download URL during
	// provisioning. Tests replace it so that no test makes a real request.
	downloadProbe func(ctx context.Context, base, name, version string) downloadProbeResult

	// controllerLocks serializes Reconcile with ApproveRestart and
	// ApproveDeletion for one controller. The tick writes status from its
	// first read, so an approve that writes between that read and the end
	// write is lost. Only the shard owner runs either path, so a lock in
	// this process is enough. Each path enters the shard first (enterShard),
	// so a shard release waits for it before another replica can own the
	// controller.
	controllerLocks *keylock.KeyLock
	// approveLockWait limits how long an approve waits for a tick that
	// holds controllerLocks. The approve request has its own deadline.
	approveLockWait time.Duration
	// cellResultMu guards parkedCellResults.
	cellResultMu sync.Mutex
	// parkedCellResults holds, per controller key, one desired-state result
	// that the drain could not apply because it came from another cell
	// instance. The next successful pod read replays it when its instance
	// and hash still match. A result lost on an operator restart or a
	// shard move costs one more push.
	parkedCellResults map[string]*mitev1.DesiredStateResult
	// unstoredResultsMu guards unstoredResults.
	unstoredResultsMu sync.Mutex
	// unstoredResults holds, per controller key, the command results that no
	// status write stored yet. An operator restart or a shard move loses
	// them, and the redelivery to the mite then brings a new apply result.
	unstoredResults map[string][]*unstoredResult
	// replayResultWait and replayProbeEvery replace replayResultTimeout and
	// replayProbeInterval when they are above zero. Only tests set them.
	replayResultWait time.Duration
	replayProbeEvery time.Duration
	// pluginWaitMu guards pluginWaitsByCell.
	pluginWaitMu sync.Mutex
	// pluginWaitsByCell holds, per controller key, the clock of a cell whose
	// plugin is not known.
	pluginWaitsByCell map[string]*pluginWait
	// pluginClock replaces time.Now for the plugin waits. Only tests set it.
	pluginClock func() time.Time
}

// rehydrationPendingMark is one cell key + tenant's deadline-anchor
// record: the generation and cell instance the anchor was taken for,
// and when. A later call whose generation or cellInstance differs
// resets Since to that call's own time.
type rehydrationPendingMark struct {
	Generation   int64
	CellInstance string
	Since        time.Time
}

// SetVarroaEndpoint sets the gRPC endpoint that mite sidecars use to connect back to Varroa.
func (r *Reconciler) SetVarroaEndpoint(endpoint string) {
	r.varroaEndpoint = endpoint
}

// SetClusterName sets the dashboard cluster path segment for controller links.
func (r *Reconciler) SetClusterName(name string) {
	r.clusterName = name
}

// SetVarroaRedirectURL sets the OIDC redirect URL for login URL derivation.
func (r *Reconciler) SetVarroaRedirectURL(url string) {
	r.varroaRedirectURL = url
}

// SetMiteTokenSigner sets the RS256 token signer for mite Jenkins auth.
func (r *Reconciler) SetMiteTokenSigner(s *mite.MiteTokenSigner) {
	r.miteTokenSigner = s
}

// SetCAPEM sets the CA PEM string for apikey verify endpoint TLS.
func (r *Reconciler) SetCAPEM(pem string) {
	r.caPEM = pem
}

// SetUpdateCenterBaseURL sets the in-cluster UC service base URL for
// resolving init-container plugin update center URLs.
func (r *Reconciler) SetUpdateCenterBaseURL(baseURL string) {
	r.ucBaseURL = strings.TrimRight(baseURL, "/")
}

// SetJenkinsUpstreamURL sets the Jenkins upstream host. An empty value makes
// every provisioned Jenkins JVM skip its runtime update-site and download
// reads, through the JVM flags in buildStatefulSet.
func (r *Reconciler) SetJenkinsUpstreamURL(baseURL string) {
	r.jenkinsUpstreamURL = strings.TrimRight(baseURL, "/")
}

// SetClaimGate sets the value the operator stamps as VARROA_CLAIM_GATE on
// every Jenkins container it provisions. gate is "1" when the record store
// is enabled, else "0".
func (r *Reconciler) SetClaimGate(gate string) {
	r.claimGate = gate
}

// SetSyncAnnouncer injects the C6 tenant.sync "announce" requester.
// Production wires NewNATSSyncAnnouncer(conn); a test injects a fake.
func (r *Reconciler) SetSyncAnnouncer(fn cells.Announcer) {
	r.announce = fn
}

// SetRecordsFunc injects the C6 tenant.sync "records" requester.
// Production wires NewNATSSyncRecordsRequester(conn); a test injects a
// fake.
func (r *Reconciler) SetRecordsFunc(fn cells.RecordsFunc) {
	r.recordsFunc = fn
}

// SetHomesFunc injects the tenant.sync "homes" requester. Production
// wires NewNATSSyncHomesRequester(conn); a test injects a fake.
func (r *Reconciler) SetHomesFunc(fn cells.HomesFunc) {
	r.homesFunc = fn
}

// SetBuildJobSeedFunc injects the per-job rehydration seed renderer.
// Production wires rehydrate.BuildJobSeed; a test injects a fake.
func (r *Reconciler) SetBuildJobSeedFunc(fn func(jr rehydrate.JobRecords, n int, jenkinsHome string, opts rehydrate.Options) (rehydrate.JobSeed, error)) {
	r.buildJobSeed = fn
}

// SetClaimTimeoutMS sets the operator's own raw VARROA_CLAIM_TIMEOUT_MS
// value, in milliseconds. Zero means unset. buildStatefulSet validates the
// value (floor of 5000 ms) before it stamps anything.
func (r *Reconciler) SetClaimTimeoutMS(ms int) {
	r.claimTimeoutMS = ms
}

// SetMiteTelemetryEnv sets the telemetry variables of each mite container.
func (r *Reconciler) SetMiteTelemetryEnv(env []corev1.EnvVar) {
	r.miteTelemetryEnv = env
}

// SetBlobstoreURL sets the operator's own VARROA_BLOBSTORE_URL, the same
// value the chart sets on the gateway. artifactStorageFragment parses it to
// derive the fragment's bucket, endpoint, region, and URL-style flags.
func (r *Reconciler) SetBlobstoreURL(url string) {
	r.blobstoreURL = url
}

// SetArtifactSecretBase sets VARROA_ARTIFACT_SECRET, the base name of the
// per-cell artifact Secret in the release namespace. resolveArtifactSecret
// reads "<base>-<controller>" and nothing else. Empty disables artifact
// storage entirely: the operator emits no fragment for any controller.
func (r *Reconciler) SetArtifactSecretBase(base string) {
	r.artifactSecretBase = base
}

// resolvePluginUpdateCenterURLs resolves the plugin update center URLs for the
// init container using the 3-tier precedence:
//  1. explicit ProvisioningDefaults.pluginUpdateCenterURL/DownloadURL/pluginInfoURL (user override)
//  2. in-cluster UC URL when the UpdateCenter CR is Ready
//     (<base>/update-center.actual.json, <base>/download/plugins, <base>/plugin-versions.json)
//  3. "" (tool default upstream)
//
// url, downloadURL, and infoURL resolve independently. infoURL is the
// JENKINS_PLUGIN_INFO location of the plugin-versions document.
func resolvePluginUpdateCenterURLs(defaults *v1alpha1.ProvisioningDefaults, uc *v1alpha1.UpdateCenter, ucBaseURL string) (url, downloadURL, infoURL string) {
	ucReady := uc != nil && ucConditionTrue(uc.Status.Conditions, "Ready") && ucBaseURL != ""

	// URL (metadata endpoint)
	if defaults != nil && defaults.Spec.PluginUpdateCenterURL != "" {
		url = defaults.Spec.PluginUpdateCenterURL
	} else if ucReady {
		url = ucBaseURL + "/update-center.actual.json"
	}
	// else: url stays "" (tool default upstream)

	// Download URL
	if defaults != nil && defaults.Spec.PluginUpdateCenterDownloadURL != "" {
		downloadURL = defaults.Spec.PluginUpdateCenterDownloadURL
	} else if ucReady {
		// The in-cluster UC serves blobs under /download/plugins/<name>/<version>/<file>
		// (see internal/updatecenter.Server routes); jenkins-plugin-cli appends
		// <name>/<version>/<file> to this base, so the /plugins segment must be included.
		downloadURL = ucBaseURL + "/download/plugins"
	}
	// else: downloadURL stays ""

	// Plugin info (plugin-versions.json)
	if defaults != nil && defaults.Spec.PluginInfoURL != "" {
		infoURL = defaults.Spec.PluginInfoURL
	} else if ucReady {
		infoURL = ucBaseURL + "/plugin-versions.json"
	}
	// else: infoURL stays "" (tool default upstream)

	return url, downloadURL, infoURL
}

// ucConditionTrue returns true if the condition with the given type exists
// and has Status=True.
func ucConditionTrue(conditions []v1alpha1.UpdateCenterCondition, condType string) bool {
	for _, c := range conditions {
		if c.Type == condType {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

func (r *Reconciler) mitePubKeyPEM() string {
	if r.miteTokenSigner == nil {
		return ""
	}
	return r.miteTokenSigner.PublicKeyPEM()
}

func (r *Reconciler) mitePubKeyKID() string {
	if r.miteTokenSigner == nil {
		return ""
	}
	return r.miteTokenSigner.KID()
}

// apikeyVerifyURL returns the URL for the apikey verify endpoint. Uses env
// VARROA_APIKEY_VERIFY_URL if set, otherwise derives from the gateway endpoint.
func (r *Reconciler) apikeyVerifyURL() string {
	if v := os.Getenv("VARROA_APIKEY_VERIFY_URL"); v != "" {
		return v
	}
	if r.varroaEndpoint == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(r.varroaEndpoint)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("https://%s:9092/v1/verify-apikey", host)
}

// SetActivityPublisher sets the activity publisher for emitting operator events.
func (r *Reconciler) SetActivityPublisher(pub *activity.Publisher) {
	r.activityPublisher = pub
}

// getComposedBundle looks up a ComposedBundle by name in exactly the given namespace.
// There is deliberately no cross-namespace fallback (see bundle-namespace-scoping):
// a bundle in another namespace must be referenced via spec.composedBundleRef.namespace.
func (r *Reconciler) getComposedBundle(ctx context.Context, name, ns string) (*v1alpha1.ComposedBundle, error) {
	cb, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, r.store, name, ns)
	if err != nil {
		return nil, fmt.Errorf("composed bundle %q not found in namespace %q (set spec.composedBundleRef.namespace if it lives elsewhere): %w", name, ns, err)
	}
	return cb, nil
}

// resolvedBundleEmpty reports whether a composition produced no content in any
// section. A bundle with only plugins, items, or rbac (and no jenkins.yaml) is
// still valid, so emptiness is judged across all sections, not jenkins alone.
func resolvedBundleEmpty(rb *bundle.MaterializedBundle) bool {
	return rb == nil ||
		(rb.JenkinsYAML == "" && rb.PluginsYAML == "" && rb.ItemsYAML == "" && rb.RbacYAML == "")
}

// bundleIdentity uniquely names a ComposedBundle for cross-namespace sibling matching.
type bundleIdentity struct{ Name, Namespace string }

// effectiveBundleRef resolves the ComposedBundle a Controller uses.
//
// A nil spec.composedBundleRef is not an error: it falls back by convention to
// the built-in starter bundle the operator seeds into its own namespace, so
// `kubectl apply` of a bare Controller provisions a working Jenkins. The
// fallback is a convention rather than a configurable default deliberately —
// ProvisioningDefaults is optional (its fetch error is discarded), so a field
// there could not be relied on at this point in the reconcile.
//
// This is the single place the fallback is decided inside the reconciler, and it
// delegates to v1alpha1.EffectiveBundleRef so that the BFF and brood-operation
// filtering give the same answer. A caller that dereferences
// spec.composedBundleRef directly reintroduces both the nil panic this replaced
// and the "zero-config controllers have no bundle" bug.
func (r *Reconciler) effectiveBundleRef(cr *v1alpha1.Controller) bundleIdentity {
	name, ns := v1alpha1.EffectiveBundleRef(cr, r.getOperatorNamespace())
	return bundleIdentity{Name: name, Namespace: ns}
}

// resolveBundleForController loads the materialized bundle content for a
// controller from the referenced ComposedBundle's ConfigMap, injects per-controller
// variables, and runs the completeness check. It returns an error if:
// - The ComposedBundle does not exist
// - The bundle is not Ready (controller should wait in Provisioning)
// - The content ConfigMap is missing
// - The content belongs to another version than the status (errBundleVersionSplit)
// - Unresolved ${var} placeholders remain after injection
//
// It also returns the bundle's ResolvedHash and resolved identity so callers can
// use them as cross-sibling gate keys without an extra API read, and the
// ArtifactStorage condition the artifact-storage merge step (design D6)
// computed for this controller — the zero value on any error return, since
// the pipeline never reached that step.
func (r *Reconciler) resolveBundleForController(ctx context.Context, cr *v1alpha1.Controller) (*bundle.MaterializedBundle, string, bundleIdentity, v1alpha1.ControllerCondition, error) {
	ident := r.effectiveBundleRef(cr)
	cb, err := r.getComposedBundle(ctx, ident.Name, ident.Namespace)
	if err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("get composed bundle %s: %w", ident.Name, err)
	}

	// Wait if bundle is not Ready or Drifted. Drifted bundles have valid
	// content (drift is a warning); only Invalid/Pending should block.
	if cb.Status.Phase != v1alpha1.ComposedBundleReady &&
		cb.Status.Phase != v1alpha1.ComposedBundleDrifted {
		// Surface the bundle phase and any errors on the controller status.
		msg := fmt.Sprintf("waiting for composed bundle %s to be Ready (current phase: %s)", cb.Name, cb.Status.Phase)
		if len(cb.Status.Errors) > 0 {
			msg += fmt.Sprintf("; bundle errors: %s", strings.Join(cb.Status.Errors, ", "))
		}
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("%s", msg)
	}

	// Read the materialized content from the ConfigMap.
	if cb.Status.ContentRef == "" {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("composed bundle %s has no contentRef", cb.Name)
	}

	data, err := r.client.GetConfigMap(ctx, cb.Status.ContentRef, cb.Namespace)
	if err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("read content configmap %s: %w", cb.Status.ContentRef, err)
	}
	// The rollout gates decide on the hash, so the content of another version
	// must not travel with it.
	if !contentMatchesStatus(cb, data) {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("composed bundle %s: %w", cb.Name, errBundleVersionSplit)
	}

	// Build MaterializedBundle from ConfigMap data.
	mat := &bundle.MaterializedBundle{
		JenkinsYAML:           data["jenkins.yaml"],
		PluginsYAML:           data["plugins.yaml"],
		ItemsYAML:             data["items.yaml"],
		RbacYAML:              data["rbac.yaml"],
		RawPluginsYAML:        data["plugins.yaml"],
		PipelineTemplatesYAML: data["pipeline-templates.yaml"],
	}

	if resolvedBundleEmpty(mat) {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("materialized bundle content is empty")
	}

	// Restore bundle-defined variables from the ConfigMap.
	vars := bundle.ParseVariables(data["variables.yaml"])

	// Inject varroa_controller_* variables (highest priority).
	// The endpoint must point at the UID-named Service (controllerPrefix(cr)+"-svc",
	// created in handleProvisioning), NOT the bare CR name — agents connect to this
	// URL and "<name>-svc" resolves to a stale/non-existent Service (no endpoints →
	// connection refused).
	vars["varroa_controller_name"] = cr.Name
	vars["varroa_controller_namespace"] = cr.Namespace
	baseEndpoint := inClusterEndpoint(cr)
	vars["varroa_controller_endpoint"] = baseEndpoint
	vars["varroa_frontend_url"] = varroaBaseURL(r.varroaRedirectURL)
	vars["varroa_jenkins_agent_image"] = tenantAgentJnlpImage()

	// Inject mode-aware routing vars.
	extURL := ""
	pathPref := ""
	host := ""
	if cr.Spec.IngressSpec != nil {
		host = cr.Spec.IngressSpec.Host
	}
	if host == "" {
		defaults, err := r.readProvisioningDefaults(ctx)
		if err != nil {
			return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, err
		}
		if defaults != nil && defaults.Spec.RootDomain != "" {
			isSubdomain := cr.Spec.IngressSpec == nil || cr.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModeSubdomain
			if isSubdomain {
				host = cr.Name + "." + defaults.Spec.RootDomain
			}
		}
	}
	if host != "" && !v1alpha1.IsHeadless(cr) {
		if cr.Spec.IngressSpec != nil && cr.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModePath {
			pp := v1alpha1.PathPrefix(cr.Namespace, cr.Name)
			extURL = "https://" + host + pp
			pathPref = pp
			vars["varroa_controller_endpoint"] = baseEndpoint + pp
		} else {
			extURL = "https://" + host
		}
	}
	vars["varroa_controller_external_url"] = extURL
	vars["varroa_controller_path_prefix"] = pathPref

	if r.Resolver != nil {
		if r.Resolver.OIDCIssuer() != "" {
			vars["varroa_oidc_issuer"] = r.Resolver.OIDCIssuer()
			vars["varroa_oidc_client_id"] = r.Resolver.OIDCClientID()
		}
		loginURL := r.Resolver.LoginURL(r.varroaRedirectURL)
		if loginURL != "" {
			vars["varroa_login_url"] = loginURL
		}
	}

	// The overlay, the artifact-storage step, and the items checks all follow
	// the version profile. A failed read fails the whole resolve.
	profile, _, err := r.resolveProfileForCr(ctx, cr)
	if err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, err
	}
	coreSet, err := r.resolveCoreSet(ctx, cr, profile, r.Logger)
	if err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, err
	}

	// Merge version-profile JCasC overlay before ResolveVars so that
	// ${varroa_controller_*} injected variables resolve in the overlay too.
	if profile != nil && profile.Spec.JCasC != nil && strings.TrimSpace(profile.Spec.JCasC.Content) != "" {
		if merged, mErr := bundle.MergeJenkinsYAML(mat.JenkinsYAML, profile.Spec.JCasC.Content); mErr == nil {
			mat.JenkinsYAML = merged
		} else if r.Logger != nil {
			r.Logger.Warn("version-profile JCasC overlay merge failed; using base bundle", "profile", profile.Name, "error", mErr)
		}
	}

	// Apply the artifact-storage step (design D6): strip any bundle- or
	// profile-overlay-authored artifact-manager key, then merge the
	// operator's own fragment and inject its credential — still before
	// ResolveVars, so the fragment's ${readFile:...} reference resolves
	// like every other JCasC secret source. A no-op when the operator emits
	// no fragment for this controller.
	artifactCond, artifactErr := func() (v1alpha1.ControllerCondition, error) {
		merged, cond, aErr := r.applyArtifactStorage(ctx, cr, coreSet, mat.JenkinsYAML)
		mat.JenkinsYAML = merged
		return cond, aErr
	}()
	// A Secret read fault is not a bundle-content fault: handleProvisioning
	// must mark the reconcile blocked instead of waiting on the bundle, so
	// it needs this error, not a warning log. Every other artifact-storage
	// fault (a merge or credential-injection failure) keeps the existing
	// warn-and-continue behaviour, because the bundle content itself is
	// still usable without the fragment.
	if errors.Is(artifactErr, errArtifactSecretRead) {
		return mat, cb.Status.ResolvedHash, ident, artifactCond, artifactErr
	}
	if artifactErr != nil && r.Logger != nil {
		r.Logger.Warn("artifact-storage merge failed; using base bundle", "controller", cr.Namespace+"/"+cr.Name, "error", artifactErr)
	}

	// Assemble a cell's tenant items, clouds, and cloud credentials onto
	// mat (design D7, D8, D10, D11) — still before ResolveVars. A no-op for
	// a controller that is not a cell. A fault in one tenant's items holds
	// only that tenant. A failure returned here is a fault of the cell
	// itself, and it fails the whole resolve.
	if cellErr := r.applyCellContent(ctx, cr, mat, coreSet); cellErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("assemble cell content: %w", cellErr)
	}

	// Refuse to assemble items when the manifest holds a multibranch item or
	// an organization folder item and the resolved plugin set omits
	// basic-branch-build-strategies (design D12). This runs before
	// ResolveVars so an item's kind is never templated. A cell already ran
	// it on each tenant's items, so it cannot fail here for a cell.
	if err := checkBranchBuildStrategiesPlugin(mat.ItemsYAML, coreSet); err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("%w: %w", errItemsRefused, err)
	}

	// Refuse to assemble items when a folder library needs a plugin that the
	// resolved plugin set omits (git, github-branch-source, or
	// pipeline-groovy-lib). A cell ran it on each tenant's items as well.
	if err := checkFolderLibraryPlugins(mat.ItemsYAML, coreSet); err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("%w: %w", errItemsRefused, err)
	}

	// Refuse to assemble items when a gitea source or navigator needs the
	// gitea plugin and the resolved plugin set omits it.
	if err := checkGiteaPlugin(mat.ItemsYAML, coreSet); err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("%w: %w", errItemsRefused, err)
	}

	// Resolve variables in all content. mat.PipelineTemplatesYAML and
	// mat.CellTemplateFragments are absent from this pass, and from the
	// unresolved-variable check below. A template body holds its own
	// ${...} Groovy text. That text is not a catalog variable (design D7).
	// A cell's items are absent too: they are tenant content only, which
	// applyCellContent resolved and checked per tenant. A cell variable
	// must not reach a tenant item, and a tenant fault must not fail the
	// cell.
	mat.Variables = vars
	{
		resolveStart := time.Now()
		cell := isCellController(cr)
		mat.JenkinsYAML = bundle.ResolveVars(mat.JenkinsYAML, vars)
		mat.PluginsYAML = bundle.ResolveVars(mat.PluginsYAML, vars)
		if !cell {
			mat.ItemsYAML = bundle.ResolveVars(mat.ItemsYAML, vars)
		}
		mat.RbacYAML = bundle.ResolveVars(mat.RbacYAML, vars)
		duration := time.Since(resolveStart).Seconds()
		result := "success"
		unresolved := bundle.RemainingVarRefs(true, mat.JenkinsYAML, mat.RbacYAML)
		checked := []string{mat.PluginsYAML}
		if !cell {
			checked = append(checked, mat.ItemsYAML)
		}
		for _, v := range bundle.RemainingVarRefs(false, checked...) {
			if !slices.Contains(unresolved, v) {
				unresolved = append(unresolved, v)
			}
		}
		if len(unresolved) > 0 {
			result = "error"
		}
		r.metrics.jcascResolveDuration.Record(ctx, duration, metric.WithAttributes(
			attribute.String("result", result),
		))
		if len(unresolved) > 0 {
			return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("unresolved variables after injection: %s", strings.Join(unresolved, ", "))
		}
	}

	// A folder library on a plain controller sees GLOBAL-scope system
	// credentials and the folder credentials of its folder chain. A cell
	// checks each tenant's libraries in applyCellContent.
	if !isCellController(cr) {
		if err := checkPlainFolderLibraryCredentials(mat.ItemsYAML, mat.JenkinsYAML); err != nil {
			return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("%w: %w", errItemsRefused, err)
		}
	}

	// Add each placed tenant's projected folder credentials, after
	// ResolveVars and the unresolved-variable check. A credential value is
	// Secret data and must reach Jenkins exactly as the Secret holds it. A
	// no-op for a controller that is not a cell.
	withCreds, credErr := injectTenantFolderCredentials(mat.ItemsYAML, mat.CellFolderCredentials)
	if credErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject tenant folder credentials: %w", credErr)
	}
	mat.ItemsYAML = withCreds

	// Inject the bundle's own pipeline-template set, after ResolveVars and
	// the unresolved-variable check above (design D7). An earlier
	// injection would fail that check: a template body holds its own
	// ${...} Groovy text. folder is empty: this is the controller's own
	// bundle, not a tenant's.
	ownTemplatesMerged, ptErr := bundle.InjectPipelineTemplates(mat.JenkinsYAML, mat.PipelineTemplatesYAML, "")
	if ptErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject pipeline templates: %w", ptErr)
	}
	mat.JenkinsYAML = ownTemplatesMerged

	// Merge each placed tenant's pipeline-template fragment. applyCellContent
	// above already stamped folder with the Tenant name. This waits for the
	// same reason: no tenant template body may reach ResolveVars or the
	// unresolved-variable check above. A no-op for a controller that is not
	// a cell.
	for _, frag := range mat.CellTemplateFragments {
		merged, ptErr := bundle.InjectPipelineTemplates(mat.JenkinsYAML, frag.TemplatesYAML, frag.Folder)
		if ptErr != nil {
			return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject tenant %q pipeline templates: %w", frag.Folder, ptErr)
		}
		mat.JenkinsYAML = merged
	}

	// Render the pool's trusted global libraries. It runs
	// after ResolveVars, so no pool value meets the catalog variable pass.
	// A cell always gets the libraries key, even when empty, so a removed
	// library does not stay live. A no-op for a controller that is not a
	// cell.
	if libErr := r.applyPoolLibraries(ctx, cr, mat, coreSet); libErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject pool libraries: %w", libErr)
	}

	// Render the pool's Gitea and Forgejo servers. A cell with the gitea
	// plugin always gets the servers key, even when empty, so a removed
	// server is unloaded. A no-op for a controller that is not a cell.
	if gErr := r.applyPoolGiteaServers(ctx, cr, mat, coreSet); gErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject pool gitea servers: %w", gErr)
	}

	// Render the pool's approved script signatures. The cell always gets
	// the approval key, even when empty, so a removed signature is revoked.
	// A no-op for a controller that is not a cell.
	if sigErr := r.applyPoolSignatures(ctx, cr, mat); sigErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject pool signatures: %w", sigErr)
	}

	// Render the pool's SMTP setting. It reaches the desired-state command
	// only, never the ConfigMap. A no-op for a controller that is not a cell.
	if mailErr := r.applyPoolMail(ctx, cr, mat, coreSet); mailErr != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("render pool mail: %w", mailErr)
	}

	// Inject location URL under the three-way rule: a headless controller
	// gets the dashboard door URL when the operator has a dashboard origin,
	// and the in-cluster endpoint otherwise. A non-headless controller with a
	// resolvable external URL keeps that value, and a non-headless controller
	// with neither gets no injection.
	locationURL := ""
	switch {
	case v1alpha1.IsHeadless(cr):
		locationURL = r.headlessLocationURL(cr)
	case vars["varroa_controller_external_url"] != "":
		locationURL = vars["varroa_controller_external_url"] + "/"
	}
	if locationURL != "" {
		out, overrode, lerr := bundle.InjectLocationURL(mat.JenkinsYAML, locationURL)
		if lerr != nil {
			return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject location url: %w", lerr)
		}
		if overrode {
			r.Logger.Info("overrode bundle-provided location url", "controller", cr.Name, "namespace", cr.Namespace)
		}
		mat.JenkinsYAML = out
	}

	// The runtime update site is set after ResolveVars so that no bundle
	// variable can change the URL.
	if err := r.applyRuntimeUpdateSite(ctx, cr, mat); err != nil {
		return nil, "", bundleIdentity{}, v1alpha1.ControllerCondition{}, fmt.Errorf("inject runtime update site: %w", err)
	}

	clearBundleFailed(cr)

	return mat, cb.Status.ResolvedHash, ident, artifactCond, nil
}

// StatefulSetSpec carries the spec for a Jenkins + mite StatefulSet.
// Resources and MiteResources use corev1.ResourceRequirements (requests and
// limits). StorageSize and StorageClass are flat strings consumed directly
// by buildStatefulSet's PVC template. PersistenceSpec (Size/StorageClass)
// lives on the CR's spec.persistence and is wired in at the provisioning
// call site, not stored here as a nested type.
type StatefulSetSpec struct {
	Name            string
	Namespace       string
	ControllerName  string
	ClusterName     string
	JenkinsImage    string
	MiteImage       string
	BootstrapSecret string
	InitConfigMap   string
	CascConfigMap   string
	// CascContentHash is a deterministic hash of the CASC ConfigMap payload
	// (see cascContentHash), stamped as a pod-template annotation so a
	// content change rolls the pod even when the running container never
	// re-reads the ConfigMap on its own.
	CascContentHash               string
	PluginsConfigMap              string
	StorageSize                   string
	StorageClass                  string
	Resources                     *corev1.ResourceRequirements
	VarroaEndpoint                string
	ImagePullSecrets              []string
	ServiceAccountName            string
	OIDCIssuer                    string
	LocalIssuer                   string
	VarroaLoginURL                string
	OIDCUserClaim                 string
	OIDCGroupClaim                string
	MitePubKeyPEM                 string
	MitePubKeyKID                 string
	MiteImagePullPolicy           string
	MiteResources                 *corev1.ResourceRequirements
	ApikeyVerifyURL               string
	CAPEM                         string
	PathPrefix                    string
	Replicas                      *int32
	PluginsChecksum               string
	TerminationGracePeriodSec     int64
	DrainTimeoutSec               int64
	PluginUpdateCenterURL         string
	PluginUpdateCenterDownloadURL string
	PluginInfoURL                 string
	VarroaBaseURL                 string

	// ClaimGate is "1" when the record store is enabled, else "0". Stamped
	// as VARROA_CLAIM_GATE on the Jenkins container. An empty value stamps
	// "0", the same as an explicit "0".
	ClaimGate string

	// ArtifactSecretName is the projected per-cell artifact Secret
	// ("<controller>-artifacts") CreateStatefulSet mounts at
	// /run/secrets/varroa-artifacts on the Jenkins container. Empty means no
	// per-cell Secret was found: no volume and no mount are added.
	ArtifactSecretName string
	// ArtifactSecretHash is a content hash of ArtifactSecretName's data,
	// stamped as the varroa.dev/artifact-secret-hash pod-template
	// annotation so a rotation rolls the pod even though the JCasC
	// fragment's ${readFile:...} reference never changes.
	ArtifactSecretHash string
	// ArtifactSharedCredentials adds the AWS shared credentials file
	// property to JAVA_OPTS. It is true in STS mode when ArtifactSecretName
	// is set, so the JVM reads the projected credentials file.
	ArtifactSharedCredentials bool

	// JenkinsUpstreamOff adds the JVM flags that stop the runtime update-site
	// and download-service reads of the Jenkins controller. It is true when
	// the operator's upstream host is "" (jenkins.upstreamURL: "").
	JenkinsUpstreamOff bool

	// CellSecretsName is the pool confidential store
	// ("varroa-cell-secrets-<pool>") a pool cell mounts as the
	// varroa-cell-secrets volume. Empty means the controller is not a pool
	// cell: no volume and no mount are added. The builder stamps no content
	// hash for it, because the operator never rotates the Secret.
	CellSecretsName string

	// ClaimTimeoutMS is the operator's own VARROA_CLAIM_TIMEOUT_MS value, in
	// milliseconds. Zero means unset: the builder stamps neither
	// VARROA_CLAIM_TIMEOUT_MS on the Jenkins container nor
	// MITE_CLAIM_TIMEOUT_MS on the mite container, and both containers fall
	// back to their built-in defaults of 5000 ms and 4500 ms. A non-zero
	// value below 5000 is rejected: the builder stamps neither variable and
	// logs a warning, because a smaller value would push the mite budget to
	// or below the gateway's 4000 ms default and break the shrink-inward
	// timeout rule (design D6).
	ClaimTimeoutMS int

	// MiteTelemetryEnv holds the telemetry variables of the mite container.
	// Empty means that the mite exports nothing.
	MiteTelemetryEnv []corev1.EnvVar

	// PodOverrides supplies typed, pod-scoped customizations merged onto the
	// Jenkins StatefulSet via strategic-merge patch.
	// HibernationIgnoreRegex is the activityIgnoreRegex from the controller's
	// hibernation spec. Set as VARROA_HIBERNATION_IGNORE_REGEX on the Jenkins
	// container so the plugin's HttpActivityFilter can exclude matching paths.
	HibernationIgnoreRegex string

	PodOverrides *v1alpha1.PodOverrides `json:"podOverrides,omitempty"`

	Probes *v1alpha1.ProbesSpec `json:"probes,omitempty"`

	// ResourceOverlay supplies raw strategic-merge-patch YAML for the
	// StatefulSet. Applied after PodOverrides (overlay overrides compile).
	ResourceOverlay *v1alpha1.ResourceOverlay `json:"resourceOverlay,omitempty"`

	// ResourcesSource records which tier supplied each container's
	// resources at provisioning time ("spec", "class", or "none"), keyed
	// by container name ("jenkins", "mite"). Stamped as a
	// varroa.dev/resources-source annotation on the StatefulSet so the
	// drift comparator can distinguish "spec block removed → roll" from
	// "never user-set → skip".
	ResourcesSource map[string]string `json:"resourcesSource,omitempty"`
	// PodSettings is the podSettingsStamp value of the Controller spec.
	// renderStatefulSet writes it as the varroa.dev/pod-settings annotation.
	PodSettings map[string]string `json:"podSettings,omitempty"`

	// Cell is true when the Controller runs as a cell: a disposable
	// Jenkins JVM with no durable state. buildStatefulSet omits
	// volumeClaimTemplates and renders the jenkins-home pod volume as an
	// emptyDir instead of a claim. buildStatefulSet also stamps
	// VARROA_CELL=true on the jenkins container, which the plugin reads to
	// block the jobDsl step at run time.
	Cell bool

	// CellPool is the varroa.dev/cell-pool label of a cell, and empty for a
	// controller that is not a cell. CreateStatefulSet writes it as a pod
	// template label after every overlay merge, so a pod selector finds the
	// pods of a pool and no podLabels entry can change the value. The
	// selector never carries it, because the selector is immutable.
	CellPool string

	// Headless is v1alpha1.IsHeadless(cr). buildStatefulSet stamps
	// VARROA_HEADLESS=true on the jenkins container when true, and stamps
	// nothing when false.
	Headless bool

	// InClusterEndpoint is the Service address of the controller
	// (inClusterEndpoint). A headless pod gets it as KUBERNETES_JENKINS_URL,
	// so clouds without an explicit jenkinsUrl keep their agents in-cluster.
	InClusterEndpoint string
}

// StatefulSetRollout is the part of a StatefulSet that decides whether the
// operator may replace a pod to advance a rollout.
type StatefulSetRollout struct {
	// UpdateRevision is status.updateRevision. It is "" when the
	// StatefulSet does not exist.
	UpdateRevision string
	// RollingUpdate is true when spec.updateStrategy is RollingUpdate (or
	// unset) and rollingUpdate.partition is nil or 0. Under OnDelete or a
	// partition the user or the partition owns pod recycling.
	RollingUpdate bool
	// ScaledToZero is true when spec.replicas is 0. It is false when the
	// StatefulSet does not exist.
	ScaledToZero bool
}

// ContentReadGrant describes one name-scoped ConfigMap read grant: the
// permission for a single ServiceAccount to get a single ConfigMap.
type ContentReadGrant struct {
	// Name is shared by the Role and the RoleBinding.
	Name             string
	Namespace        string
	ConfigMapName    string
	SubjectName      string
	SubjectNamespace string
	Owner            metav1.OwnerReference
}

// ResourceClient abstracts Kubernetes resource operations.
type ResourceClient interface {
	CreateService(ctx context.Context, name, namespace string, port int32, overlayYAML string) error
	CreateServiceAccount(ctx context.Context, name, namespace string) error
	CreateAgentRBAC(ctx context.Context, name, namespace string) error
	// CreateOrUpdateContentReadGrant creates or updates the Role and
	// RoleBinding that let one ServiceAccount read exactly one ConfigMap by
	// name. It replaces the Role rule and the RoleBinding subjects on every
	// call, so an edit made by hand converges back.
	CreateOrUpdateContentReadGrant(ctx context.Context, g ContentReadGrant) error
	// CreateStatefulSet creates or updates the StatefulSet. fence runs before
	// a create, or before an update that scales up from 0; see
	// ClientsetClient.CreateStatefulSet.
	CreateStatefulSet(ctx context.Context, spec StatefulSetSpec, fence func(context.Context) error) error
	UpdateStatefulSetOIDCEnv(ctx context.Context, name, namespace string, authEnv JenkinsAuthEnv) error
	EnsureStatefulSetPodLabel(ctx context.Context, namespace, stsName, key, value string) (bool, error)
	IsStatefulSetReady(ctx context.Context, name, namespace string) (bool, error)
	// GetStatefulSetPluginsChecksum returns the plugins-checksum annotation from the
	// live StatefulSet's pod template, or "" if the StatefulSet does not exist.
	GetStatefulSetPluginsChecksum(ctx context.Context, name, namespace string) (string, error)
	// GetStatefulSetRollout returns the update revision, the rollout strategy,
	// and the zero replica count of the named StatefulSet. A missing
	// StatefulSet returns the zero value.
	GetStatefulSetRollout(ctx context.Context, name, namespace string) (StatefulSetRollout, error)
	// GetStatefulSetImages returns the varroa.dev/computed-images stamp (nil when
	// absent/unparseable) and the live container images (containers + initContainers,
	// by name) of the controller StatefulSet. A missing StatefulSet returns
	// (nil, nil, nil) — callers treat nil live as "nothing to roll".
	GetStatefulSetImages(ctx context.Context, name, namespace string) (computed, live map[string]string, err error)
	// GetStatefulSetContainerEnv returns the named container's env as a map.
	// found is false when the StatefulSet or the container is absent.
	GetStatefulSetContainerEnv(ctx context.Context, name, namespace, container string) (env map[string]string, found bool, err error)
	// GetStatefulSetContainerSpecs returns the mite container's full independently-
	// editable spec surface — computed-images stamp entry, live image, live
	// resource requirements (requests+limits for both mite and Jenkins),
	// live image pull policy, and the varroa.dev/resources-source stamp —
	// from a single StatefulSet read, so reconcileContainerSpecRoll doesn't
	// need a separate GetStatefulSetImages call on top of this one (avoids a
	// redundant API read per controller per reconcile tick).
	// found=false when the StatefulSet does not exist yet — callers treat
	// that as "nothing to roll".
	GetStatefulSetContainerSpecs(ctx context.Context, name, namespace string) (
		computedMiteImage, liveMiteImage string,
		miteResources, jenkinsResources *corev1.ResourceRequirements,
		mitePullPolicy string,
		resourcesSource map[string]string,
		found bool, err error,
	)
	// ScaleStatefulSetToZero scales the StatefulSet to 0 for a power-off or
	// hibernation tick. It returns nil when the StatefulSet is missing or
	// already at 0, and does not call fence in that case. Otherwise it calls
	// fence, then patches the replica count under the StatefulSet
	// resourceVersion it read, so a scale-up that lands after the read
	// conflicts. A fence error or a conflict is returned unchanged.
	ScaleStatefulSetToZero(ctx context.Context, name, namespace string, fence func(context.Context) error) error
	// StartStatefulSet scales a StatefulSet that is at 0 to 1 and changes
	// nothing else of it. exists is false when the StatefulSet is missing. It
	// calls fence and carries the resourceVersion as ScaleStatefulSetToZero
	// does, and it sends no write when the StatefulSet is not at 0.
	StartStatefulSet(ctx context.Context, name, namespace string, fence func(context.Context) error) (exists bool, err error)
	CreateSecret(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error
	CreateSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error
	CreateOrUpdateSecret(ctx context.Context, name, namespace string, data map[string][]byte) error
	PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error
	GetSecret(ctx context.Context, name, namespace string) (map[string][]byte, error)
	// GetSecretAnnotations returns the Secret's own annotations (not its Data),
	// used to enforce host-scoped credential use (varroa.dev/allowed-hosts)
	// for basic-auth git credentials.
	GetSecretAnnotations(ctx context.Context, name, namespace string) (map[string]string, error)
	ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error)
	// CopyImagePullSecret copies a Secret with its Type and Data preserved
	// from srcNamespace into dstNamespace. The destination is only written when
	// it differs from the source (equality guard), so repeated calls are
	// idempotent and do not bump resourceVersion on every tick. A missing source
	// Secret is silently ignored (the admin hasn't seeded it yet).
	CopyImagePullSecret(ctx context.Context, srcNamespace, dstNamespace, name string) error
	CreateIngress(ctx context.Context, name, namespace, host, pathPrefix, tlsSecret, ingressClass string, annotations map[string]string, overlayYAML string) error
	CreateOrUpdateConfigMap(ctx context.Context, name, namespace string, data map[string]string, owners ...metav1.OwnerReference) error
	GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error)
	// RemoveConfigMapLabel deletes labelKey from a ConfigMap's labels, leaving
	// its data untouched. A no-op success when the ConfigMap does not exist or
	// does not carry the label — used by promotion to strip the
	// version-profile-seed ownership label ahead of a content overwrite,
	// closing the race with the periodic seed reconciler.
	RemoveConfigMapLabel(ctx context.Context, name, namespace, labelKey string) error
	// UpdateConfigMapData replaces a ConfigMap's Data via a read-modify-write,
	// leaving Labels, Annotations, and OwnerReferences untouched — unlike
	// CreateOrUpdateConfigMap, whose Update path replaces the whole object and
	// would strip Helm's ownership metadata. Used by promotion to overwrite
	// the Helm-owned "<profile>-pluginset" ConfigMap's plugin lock content
	// without disturbing that metadata.
	UpdateConfigMapData(ctx context.Context, name, namespace string, data map[string]string) error
	DeleteResource(ctx context.Context, kind, name, namespace string) error
	DeleteSecret(ctx context.Context, name, namespace string) error
	// DeleteCellNetworkPolicy deletes a cell's NetworkPolicy by name.
	// NotFound is not an error: the policy never exists when cell
	// isolation is disabled.
	DeleteCellNetworkPolicy(ctx context.Context, name, namespace string) error
	// CreateCellNetworkPolicy creates or updates a cell's NetworkPolicy
	// (design D2). Rebuilt on every Running/Connected tick so a tenant
	// placed or removed between ticks converges without a re-provision.
	CreateCellNetworkPolicy(ctx context.Context, spec CellPolicySpec) error
	EnsureWakeEndpointSlice(ctx context.Context, namespace, serviceName string, podIPs []string, port int32) error
	DeleteWakeEndpointSlice(ctx context.Context, namespace, serviceName string) error
	ListOperatorPodIPs(ctx context.Context, namespace string) ([]string, error)

	// GetLiveResource fetches a live Kubernetes resource by GVR, name, and
	// namespace. Returns nil, nil when the resource does not exist.
	GetLiveResource(ctx context.Context, gvr schema.GroupVersionResource, name, namespace string) (*unstructured.Unstructured, error)

	// ApplyControllerSpecSSA applies a sparse Controller spec via Kubernetes
	// server-side apply, completing the patch with the leaves this manager
	// already owns (read from metadata.managedFields) before applying. No typed
	// round-trip. The returned []bus.UnappliedRemoval names each requested
	// removal (explicit null) that did not take effect, tested against the
	// applied object's unstructured spec. On a field-manager conflict, returns
	// an error whose status causes are parseable via SSAConflicts.
	ApplyControllerSpecSSA(ctx context.Context, namespace, name string, specPatch map[string]any, fieldManager string, force bool) (*v1alpha1.Controller, []bus.UnappliedRemoval, error)
	// ApplyControllerSpecSSAIfExists is the existence-guarded sibling of
	// ApplyControllerSpecSSA: it performs its own GET, fails with a
	// recognizable apierrors NotFound rather than creating the object when
	// absent, and stamps that GET's UID and resourceVersion into the apply.
	// The UID stops a concurrent delete from recreating the object, because
	// the apiserver answers Conflict for a UID-stamped apply to an absent
	// object. The resourceVersion is a freshness check: a concurrent change
	// surfaces as a recognizable apierrors Conflict. Existing
	// ApplyControllerSpecSSA call sites are unaffected.
	ApplyControllerSpecSSAIfExists(ctx context.Context, namespace, name string, specPatch map[string]any, fieldManager string, force bool) (*v1alpha1.Controller, []bus.UnappliedRemoval, error)
	// SetHibernated writes status.hibernated and status.hibernatedAt for
	// every caller outside the reconcile tick. It reads the live object, returns (false, nil)
	// when the flag already matches want, and otherwise writes the STATUS
	// SUBRESOURCE via Update carrying the fetched resourceVersion so a
	// concurrent write conflicts instead of being clobbered.
	SetHibernated(ctx context.Context, name, namespace string, want bool) (bool, error)
	// SetHibernatedAt sets status.hibernated only while the Controller still
	// carries resourceVersion, and returns the resourceVersion after the
	// write. It does not read the Controller. A write since that version
	// answers apierrors Conflict. The tick uses it through setTickHibernated.
	SetHibernatedAt(ctx context.Context, name, namespace, resourceVersion string, want bool) (string, error)
	// PatchControllerStatus merge-patches status only while the Controller
	// still carries resourceVersion, and returns the resourceVersion after
	// the patch. A write since that version answers apierrors Conflict.
	PatchControllerStatus(ctx context.Context, name, namespace, resourceVersion string, status *v1alpha1.ControllerStatus) (string, error)
	// PatchControllerCellStatus is the placement pass's one narrow writer of
	// status.cell.tenants (design D4). It merge-patches exactly
	// {"status":{"cell":{"tenants":[...]}}} — never conditions, phase, or
	// any other status.cell field — so it never collides with the
	// controller reconciler's own status.cell writes (warm, evacuate,
	// unreadySince, rolledAt, appliedTenants, tenantWarnings).
	PatchControllerCellStatus(ctx context.Context, name, namespace string, cell *v1alpha1.CellStatus) error

	// CreateOrUpdateConfigMapWithOwner creates or updates a ConfigMap, setting
	// the given owner reference on the ConfigMap's metadata.
	CreateOrUpdateConfigMapWithOwner(ctx context.Context, name, namespace string, data map[string]string, owner metav1.OwnerReference) error

	// CreateOrUpdateOwnedConfigMap creates a ConfigMap, or updates one only
	// when a live object of that name already carries every entry in labels.
	// Get; not found -> Create with labels; found and labels absent or
	// mismatched -> ErrConfigMapNotOwned without writing; found and owned ->
	// resourceVersion-scoped Update; on Conflict, one bounded retry that
	// re-Gets and re-checks ownership rather than blindly retrying the write.
	CreateOrUpdateOwnedConfigMap(ctx context.Context, name, namespace string, data map[string]string, labels map[string]string) error

	ClearUserPassword(ctx context.Context, name, namespace string) error

	// StreamPodLogs streams stdout and stderr of one container in the named pod.
	// opts.Container names the container. The caller must close the ReadCloser.
	StreamPodLogs(ctx context.Context, namespace, podName string, opts corev1.PodLogOptions) (io.ReadCloser, error)

	// DeleteControllerPod deletes the Jenkins pod for a controller (hard restart).
	// The StatefulSet recreates it. Idempotent: a missing pod is not an error.
	DeleteControllerPod(ctx context.Context, namespace, name string) error

	// DeleteControllerPodUID deletes the named pod only while its UID equals
	// uid. graceSeconds above 0 sets the delete grace, and 0 keeps the pod's
	// own termination grace. It never force deletes: a force delete can run
	// two pods for one ordinal. It answers true when the API server accepted
	// the delete, and false with no error when the pod is gone or a pod
	// created again under the same name holds another UID.
	DeleteControllerPodUID(ctx context.Context, namespace, podName string, uid types.UID, graceSeconds int64) (bool, error)

	// GetControllerPod returns the Jenkins pod for a controller. Returns nil
	// without error when the pod does not exist.
	GetControllerPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)

	// ListPodPhases answers the phase of every pod in namespace, keyed by
	// the pod's UID. It reads pods, not Controllers, so it still sees a
	// pod whose Controller is gone. It applies no label selector: a pod
	// that lacks a label must never read as absent.
	ListPodPhases(ctx context.Context, namespace string) (map[types.UID]corev1.PodPhase, error)

	// ListResourceQuotas lists ResourceQuota objects in the given namespace.
	ListResourceQuotas(ctx context.Context, namespace string) ([]corev1.ResourceQuota, error)

	// ListIngressHosts returns a map from hostname to a slice of "namespace/name"
	// ingress identifiers that claim it.
	ListIngressHosts(ctx context.Context) (map[string][]string, error)

	// GetNamespace returns the namespace, or a k8s IsNotFound error if it does not exist.
	GetNamespace(ctx context.Context, name string) (*corev1.Namespace, error)

	// GetPVC retrieves a PersistentVolumeClaim by namespace and name.
	// Returns a typed not-found error when the resource does not exist.
	GetPVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error)
}

// allowAllVersionRolls is the default version-roll gate. Change B
// (guard-version-upgrade-path) replaces it at Reconciler construction.
func allowAllVersionRolls(context.Context, *v1alpha1.Controller, string, string) (bool, string, string) {
	return true, "", ""
}

// NewReconciler creates a new Reconciler.
func NewReconciler(mp metric.MeterProvider, r *bundle.Resolver, client ResourceClient, store crdstore.Backend, miteTransport transport.Transport, signer *mite.TokenSigner, rbGen *rbac.Generator, composer *bundle.Composer) *Reconciler {
	rec := &Reconciler{
		metrics:                 newControllerMetrics(mp),
		Resolver:                r,
		Composer:                composer,
		rbacGenerator:           rbGen,
		client:                  client,
		store:                   store,
		miteTransport:           miteTransport,
		tokenSigner:             signer,
		disconnectedTicks:       make(map[string]int),
		lastMiteEpoch:           make(map[string]int64),
		sentReprovision:         make(map[string]string),
		miteTokens:              make(map[string]miteTokenEntry),
		reconcileEvents:         make(chan event.GenericEvent, 128),
		seenControllers:         make(map[string]bool),
		wakeSliceState:          make(map[types.NamespacedName]bool),
		maxConcurrentReconciles: defaultMaxConcurrentReconciles,
		versionRollGate:         allowAllVersionRolls,
		clusterName:             "core",
		buildJobSeed:            rehydrate.BuildJobSeed,
		buildBundle:             rehydrate.BuildBundle,
		numberSeededJobs:        make(map[string]*numberSeededSet),
		rehydrationInFlight:     make(map[string]*rehydrationPush),
		rehydrationPendingSince: make(map[string]rehydrationPendingMark),
		parkedCellResults:       make(map[string]*mitev1.DesiredStateResult),
		controllerLocks:         keylock.New(),
		approveLockWait:         defaultApproveLockWait,
	}
	// Replaces the default allow-all gate with the composed core↔plugin
	// compat + upgradePolicy gate. Assigned post-construction because it is a
	// method value bound to rec.
	rec.versionRollGate = rec.upgradePolicyVersionRollGate
	rec.downloadProbe = newDownloadURLProber().Probe

	return rec
}

// SetWakeServerPort configures the wake listener and its EndpointSlice port.
func (r *Reconciler) SetWakeServerPort(port int32, enabled bool) {
	r.wakePort = port
	r.wakeEnabled = enabled
}

func (r *Reconciler) wakeSliceKey(cr *v1alpha1.Controller) types.NamespacedName {
	return types.NamespacedName{Namespace: cr.Namespace, Name: controllerPrefix(cr) + "-svc"}
}

func (r *Reconciler) wakeSliceKnownAbsent(cr *v1alpha1.Controller) bool {
	r.wakeSliceMu.Lock()
	defer r.wakeSliceMu.Unlock()
	return r.wakeSliceState[r.wakeSliceKey(cr)]
}

func (r *Reconciler) markWakeSlicePresent(cr *v1alpha1.Controller) {
	r.wakeSliceMu.Lock()
	delete(r.wakeSliceState, r.wakeSliceKey(cr))
	r.wakeSliceMu.Unlock()
}

func (r *Reconciler) deleteWakeSlice(ctx context.Context, cr *v1alpha1.Controller, logger *slog.Logger) {
	if r.wakeSliceKnownAbsent(cr) {
		return
	}
	if err := r.client.DeleteWakeEndpointSlice(ctx, cr.Namespace, controllerPrefix(cr)+"-svc"); err != nil {
		logger.Warn("delete wake EndpointSlice", "error", err)
		return
	}
	r.wakeSliceMu.Lock()
	r.wakeSliceState[r.wakeSliceKey(cr)] = true
	r.wakeSliceMu.Unlock()
}

func (r *Reconciler) operatorPodIPs(ctx context.Context) ([]string, error) {
	r.wakePodMu.Lock()
	if time.Since(r.wakePodFetchedAt) < 30*time.Second {
		ips := append([]string(nil), r.wakePodIPs...)
		r.wakePodMu.Unlock()
		return ips, nil
	}
	r.wakePodMu.Unlock()
	ips, err := r.client.ListOperatorPodIPs(ctx, r.getOperatorNamespace())
	if err != nil {
		// Back off on failure so a persistent error (e.g. missing RBAC) does not
		// re-list every ~1s hibernated tick, and keep serving the last-known-good
		// IPs through a transient blip rather than dropping the wake slice.
		r.wakePodMu.Lock()
		last := append([]string(nil), r.wakePodIPs...)
		r.wakePodFetchedAt = time.Now()
		r.wakePodMu.Unlock()
		if len(last) > 0 {
			return last, nil
		}
		return nil, err
	}
	if len(ips) == 0 {
		if podIP := os.Getenv("POD_IP"); podIP != "" {
			ips = []string{podIP}
		}
	}
	r.wakePodMu.Lock()
	r.wakePodIPs = append([]string(nil), ips...)
	r.wakePodFetchedAt = time.Now()
	r.wakePodMu.Unlock()
	return ips, nil
}

// TriggerReconcile enqueues an on-demand reconcile for the given controller.
func (r *Reconciler) TriggerReconcile(cluster, name, namespace string) {
	_ = cluster // operator always acts on its own cluster
	r.wakeController(namespace + "/" + name)
}

// ReconcileAction is the request-reply form of TriggerReconcile. It reads
// the controller first, so a missing controller returns a NotFound error.
// On the owning replica it enqueues the reconcile and returns nil. A full
// event queue drops that event, and the periodic tick then reconciles the
// controller. On any other replica it returns the error of the
// wake-requested annotation patch.
func (r *Reconciler) ReconcileAction(ctx context.Context, namespace, name string) error {
	if _, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, namespace); err != nil {
		return fmt.Errorf("get controller: %w", err)
	}
	if err := r.routeWake(ctx, namespace, name); err != nil {
		return fmt.Errorf("request reconcile: %w", err)
	}
	return nil
}

// TriggerOwnedReconcile enqueues a reconcile for the Controller only when
// this replica owns it. It never routes a wake to another shard. Use it for
// a broadcast that every replica receives, because the owner receives the
// same message and a routed wake from each other replica only adds patches.
func (r *Reconciler) TriggerOwnedReconcile(cluster, name, namespace string) {
	_ = cluster // operator always acts on its own cluster
	if r.ownsController(namespace, name) {
		r.enqueueReconcile(namespace + "/" + name)
	}
}

// NotifyCommandResult enqueues a reconcile of an owned Controller when a
// desired-state result applies its rehydration seed. The reconcile drains
// the buffered result at once. A result that does not apply the seed wakes
// nothing: a deferred job, a reload failure, or a failure makes the next
// reconcile resend the bundle, so the periodic tick must pace that resend.
// It never routes a wake to another shard.
func (r *Reconciler) NotifyCommandResult(ns, name string, res *mitev1.CommandResult) {
	ds := res.GetDesiredState()
	if ds == nil || !ds.RehydrationSuccess || ds.RehydrationError != "" ||
		len(ds.RehydrationDeferredJobs) > 0 || len(ds.RehydrationReloadFailures) > 0 {
		return
	}
	if r.ownsController(ns, name) {
		r.enqueueReconcile(ns + "/" + name)
	}
}

// SetProvisioningDefaults caches the cluster-wide ProvisioningDefaults for
// resolution of default reconciliation policies.
func (r *Reconciler) SetProvisioningDefaults(defaults *v1alpha1.ProvisioningDefaults) {
	r.provisioningDefaultsMu.Lock()
	r.provisioningDefaults = defaults
	r.provisioningDefaultsMu.Unlock()
}

// RootDomain returns the root domain from the cached ProvisioningDefaults.
func (r *Reconciler) RootDomain() string {
	r.provisioningDefaultsMu.Lock()
	defer r.provisioningDefaultsMu.Unlock()
	if r.provisioningDefaults == nil {
		return ""
	}
	return r.provisioningDefaults.Spec.RootDomain
}

// SetMaxConcurrentReconciles bounds how many Controller CRs reconcile
// concurrently. n <= 0 falls back to defaultMaxConcurrentReconciles.
func (r *Reconciler) SetMaxConcurrentReconciles(n int) {
	if n <= 0 {
		n = defaultMaxConcurrentReconciles
	}
	r.maxConcurrentReconciles = n
}

// SetOperatorNamespace sets the operator's own namespace for reading profile
// contentRef ConfigMaps.
func (r *Reconciler) SetOperatorNamespace(ns string) {
	r.operatorNamespace = ns
}

// SetTenancy sets the namespace classifier for the operator gate.
// Nil (unset) skips the gate.
func (r *Reconciler) SetTenancy(c *tenancy.Classifier) {
	r.tenancy = c
}

// SetCellsConfig sets the warm pool, tenant cap, unready grace, and cell
// NetworkPolicy shape, parsed once at boot by ParseCellsConfigFromEnv.
func (r *Reconciler) SetCellsConfig(cfg CellsConfig) {
	r.cellsConfig = cfg
}

// SetShardOwnership wires the shard ring and held set for ownership gating.
// Nil values (or never called) mean the reconciler owns every controller,
// which is the pre-wire default and the test/unsharded behavior.
func (r *Reconciler) SetShardOwnership(ring *sharding.Ring, held *sharding.ShardSet) {
	r.shardRing = ring
	r.shardSet = held
}

// forgetMite drops the per-mite entries that the transport and the reconciler
// keep for a deleted controller.
func (r *Reconciler) forgetMite(ns, name string) {
	if r.miteTransport != nil {
		r.miteTransport.Forget(ns, name)
	}
	if r.secretsState != nil {
		r.secretsState.Forget(ns, name)
	}
	if r.agentTasksState != nil {
		r.agentTasksState.Forget(ns, name)
	}
	r.cellResultMu.Lock()
	delete(r.parkedCellResults, ns+"/"+name)
	r.cellResultMu.Unlock()
	r.unstoredResultsMu.Lock()
	delete(r.unstoredResults, ns+"/"+name)
	r.unstoredResultsMu.Unlock()
	r.forgetPluginWait(ns + "/" + name)
}

// forgetIfDeleted forgets the mite of ns/name when the Controller is gone or
// under deletion. A read error other than NotFound forgets nothing.
func (r *Reconciler) forgetIfDeleted(ctx context.Context, ns, name string) {
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, ns)
	switch {
	case apierrors.IsNotFound(err):
		r.forgetMite(ns, name)
	case err == nil && !cr.DeletionTimestamp.IsZero():
		r.forgetMite(ns, name)
	}
}

// ForgetUnowned forgets the mite of every controller that this replica does
// not own. Only the owner may hold the inbound subscription of a mite: every
// holder answers the token refresh of the mite, and a held result channel
// fills while no reconcile drains it. The shard manager calls it on a shard
// release, and the shard resync tick calls it to catch a reconcile that was
// in flight during the release.
func (r *Reconciler) ForgetUnowned() {
	if r.miteTransport == nil || r.shardRing == nil || r.shardSet == nil {
		return
	}
	r.miteTransport.ForgetMatching(func(ns, name string) bool {
		return !r.ownsController(ns, name)
	})
	unowned := func(key string) bool {
		ns, name, _ := strings.Cut(key, "/")
		return !r.ownsController(ns, name)
	}
	// A later owner writes newer results, so an old one must not come back.
	r.unstoredResultsMu.Lock()
	maps.DeleteFunc(r.unstoredResults, func(key string, _ []*unstoredResult) bool { return unowned(key) })
	r.unstoredResultsMu.Unlock()
	// A clock that stays would be over when the shard returns.
	r.pluginWaitMu.Lock()
	maps.DeleteFunc(r.pluginWaitsByCell, func(key string, _ *pluginWait) bool { return unowned(key) })
	r.pluginWaitMu.Unlock()
	// An entry that stays would hold back the first message after the shard returns.
	if r.secretsState != nil {
		r.secretsState.sent.forgetMatching(unowned)
	}
	if r.agentTasksState != nil {
		r.agentTasksState.sent.forgetMatching(unowned)
	}
}

// ownsController returns true if this replica owns the controller identified
// by namespace/name. When sharding is not wired (nil ring or set), owns all.
func (r *Reconciler) ownsController(ns, name string) bool {
	if r.shardRing == nil || r.shardSet == nil {
		return true
	}
	return r.shardSet.OwnsController(r.shardRing, ns, name)
}

// enterShard registers shard-owned work for namespace/name. It returns false
// when this replica does not own the controller. On success the caller must
// call leave when the work ends, and must use the returned context for every
// write. A shard release waits for this work before it gives up the lease,
// and cancels the context when the wait ends. When sharding is not wired,
// it owns all and leave does nothing.
func (r *Reconciler) enterShard(ctx context.Context, ns, name string) (context.Context, func(), bool) {
	if r.shardRing == nil || r.shardSet == nil {
		return ctx, func() {}, true
	}
	return r.shardSet.EnterController(ctx, r.shardRing, ns, name)
}

// EnqueueShards re-enqueues every Controller whose key hashes into one of the
// given shards. Called by the ShardManager after acquiring shards. The list is
// retried: a controller missed here has no scheduled requeue on this replica
// and would strand until an external event (ResyncOwned is the safety net).
func (r *Reconciler) EnqueueShards(shards []int) {
	if r.shardRing == nil {
		return // sharding not wired
	}
	in := make(map[int]bool, len(shards))
	for _, s := range shards {
		in[s] = true
	}
	r.enqueueMatching(func(ns, name string) bool {
		return in[r.shardRing.ShardFor(ns+"/"+name)]
	}, "enqueue shards")
}

// ResyncOwned re-enqueues every Controller owned by this replica's shard set.
// Periodic safety net for shard handoffs that raced a failed list or a full
// event channel; runs on every replica.
func (r *Reconciler) ResyncOwned() {
	if r.shardRing == nil || r.shardSet == nil {
		return
	}
	r.enqueueMatching(func(ns, name string) bool {
		return r.shardSet.OwnsController(r.shardRing, ns, name)
	}, "resync owned")
}

// enqueueMatching lists all controllers (with retry) and enqueues those the
// predicate selects, blocking briefly rather than dropping when the event
// channel is full.
func (r *Reconciler) enqueueMatching(match func(ns, name string) bool, op string) {
	var crs []*v1alpha1.Controller
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var err error
		crs, err = crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
		cancel()
		if err == nil {
			break
		}
		if attempt >= 3 {
			r.Logger.Error(op+": list failed, giving up until next resync", "error", err, "attempts", attempt)
			return
		}
		r.Logger.Warn(op+": list failed, retrying", "error", err, "attempt", attempt)
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	for _, cr := range crs {
		if match(cr.Namespace, cr.Name) {
			r.enqueueReconcileBlocking(cr.Namespace + "/" + cr.Name)
		}
	}
}

// getOperatorNamespace returns the operator namespace, falling back to the
// OPERATOR_NAMESPACE env var, then the deprecated WATCH_NAMESPACE alias, then
// "varroa-system".
func (r *Reconciler) getOperatorNamespace() string {
	if r.operatorNamespace != "" {
		return r.operatorNamespace
	}
	if ns := os.Getenv("OPERATOR_NAMESPACE"); ns != "" {
		return ns
	}
	if ns := os.Getenv("WATCH_NAMESPACE"); ns != "" {
		return ns
	}
	return "varroa-system"
}

// ResolveOperatorNamespace returns the operator's own-resource namespace. Order:
// OPERATOR_NAMESPACE, then WATCH_NAMESPACE (deprecated alias — logs a one-time warning),
// then "varroa-system". It sets ONLY where the operator/BFF read/write their own resources;
// it scopes NO informer or reconciliation.
func ResolveOperatorNamespace(logger *slog.Logger) string {
	if v := os.Getenv("OPERATOR_NAMESPACE"); v != "" {
		return v
	}
	if v := os.Getenv("WATCH_NAMESPACE"); v != "" {
		if logger != nil {
			logger.Warn("WATCH_NAMESPACE is deprecated; use OPERATOR_NAMESPACE")
		}
		return v
	}
	return "varroa-system"
}

// errProfileRead marks a failed read of the version profiles, or of the
// plugin set of a ready profile. It does not mean that no profile matches.
// The embedded baseline is then the wrong image and the wrong plugin set, so
// a caller stops its decision for this tick and keeps the present state.
var errProfileRead = errors.New("version profile read failed")

// errDefaultsRead marks a failed read of the ProvisioningDefaults. It does not
// mean that no defaults exist.
var errDefaultsRead = errors.New("provisioning defaults read failed")

// readProvisioningDefaults reads the ProvisioningDefaults singleton now. It
// returns nil when the object does not exist. Each other error wraps
// errDefaultsRead, and the caller stops its decision for this tick.
func (r *Reconciler) readProvisioningDefaults(ctx context.Context) (*v1alpha1.ProvisioningDefaults, error) {
	defaults, err := orAbsent(crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, r.store, provisioningDefaultsName, ""))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errDefaultsRead, err)
	}
	return defaults, nil
}

// resolveProfileForCr lists JenkinsVersionProfile CRDs and resolves the
// profile matching the controller's spec.version using the Resolution ladder.
// Each call is a request to the API server. A failed one wraps errProfileRead.
func (r *Reconciler) resolveProfileForCr(ctx context.Context, cr *v1alpha1.Controller) (*v1alpha1.JenkinsVersionProfile, MatchKind, error) {
	if unpinnedVersion(cr.Spec.Version) {
		return nil, MatchBaseline, nil
	}
	profiles, err := crdstore.List[v1alpha1.JenkinsVersionProfile](ctx, r.store, "", "")
	if err != nil {
		return nil, MatchBaseline, fmt.Errorf("%w: %w", errProfileRead, err)
	}
	profile, kind := ResolveProfile(cr.Spec.Version, profiles)
	return profile, kind, nil
}

// resolveClassForCr resolves cr.Spec.ClassName to a ControllerClass.
// Returns (nil, true) when ClassName is unset — not an error, the class
// layer is simply skipped. Returns (nil, false) when ClassName is set but
// the object can't be fetched (not found OR any other read error) — the
// caller MUST fail closed and MUST NOT silently proceed as if unclassed.
func (r *Reconciler) resolveClassForCr(ctx context.Context, cr *v1alpha1.Controller) (*v1alpha1.ControllerClass, bool) {
	if cr.Spec.ClassName == "" {
		return nil, true
	}
	class, err := crdstore.Get[v1alpha1.ControllerClass](ctx, r.store, cr.Spec.ClassName, "")
	if err != nil || class == nil {
		return nil, false
	}
	return class, true
}

// persistStatusDiagnostics best-effort persists cr.Status ahead of an error
// return. Reconcile deliberately skips status persistence on failed passes
// (half-mutated state must not be committed wholesale), so error paths that
// record intentional, admin-facing diagnostics — blocking conditions, the
// Failed phase — must call this explicitly before returning their error, or
// the diagnostic keeps its last persisted value while the reconciler silently
// retries.
func (r *Reconciler) persistStatusDiagnostics(ctx context.Context, cr *v1alpha1.Controller) {
	if err := r.writeTickStatus(ctx, cr); err != nil {
		r.Logger.Warn("persist status diagnostics", "controller", cr.Namespace+"/"+cr.Name, "error", err)
	}
}

// writeTickStatus writes cr.Status only while the Controller still carries
// cr.ResourceVersion, and moves cr.ResourceVersion to the version after the
// write. Every write of the tick to its own Controller goes through
// writeTickStatus or patchTickMeta. The chain starts at the tick's read, so a
// write by another replica since that read makes the next tick write
// conflict. A replica that stalled past its shard lease therefore cannot
// write a status that it computed before the new owner wrote. A conflict
// cancels the tick context through fenceTick, so the tick sends no further
// write. A write that succeeds ends the wait of the command results that
// cr.Status has.
func (r *Reconciler) writeTickStatus(ctx context.Context, cr *v1alpha1.Controller) error {
	rv, err := r.client.PatchControllerStatus(ctx, cr.Name, cr.Namespace, cr.ResourceVersion, &cr.Status)
	if err != nil {
		fenceTick(ctx, err, "status", cr.ResourceVersion)
		return err
	}
	cr.ResourceVersion = rv
	r.dropStoredResults(cr)
	return nil
}

// patchTickMeta merge-patches the metadata of the tick's Controller only
// while it still carries cr.ResourceVersion, and moves cr.ResourceVersion to
// the version after the patch. See writeTickStatus.
func (r *Reconciler) patchTickMeta(ctx context.Context, cr *v1alpha1.Controller, meta map[string]any) error {
	rv, err := crdstore.PatchMetaAt[v1alpha1.Controller](ctx, r.store, cr.Name, cr.Namespace, cr.ResourceVersion, meta)
	if err != nil {
		fenceTick(ctx, err, "metadata", cr.ResourceVersion)
		return err
	}
	cr.ResourceVersion = rv
	return nil
}

// scaleTickToZero is the only scale-down the tick sends to a StatefulSet. It
// reads the StatefulSet first. It then runs the tick fence (writeTickStatus at
// cr.ResourceVersion) before the patch, which carries the StatefulSet
// resourceVersion that was read. A tick whose read predates a power-on or a
// wake therefore cannot scale the workload down. A StatefulSet that is missing
// or already at 0 gets no fence write. A conflict cancels the tick through
// fenceTick.
func (r *Reconciler) scaleTickToZero(ctx context.Context, cr *v1alpha1.Controller) error {
	err := r.client.ScaleStatefulSetToZero(ctx, controllerPrefix(cr), cr.Namespace,
		func(ctx context.Context) error { return r.writeTickStatus(ctx, cr) })
	if err != nil {
		fenceTick(ctx, err, "statefulset scale", cr.ResourceVersion)
	}
	return err
}

// createTickStatefulSet creates or updates the StatefulSet for a provisioning
// tick. A create, or a scale-up from 0, runs writeTickStatus at cr.ResourceVersion
// first. A steady tick, whose StatefulSet is already scaled up, sends no
// fence write. A conflict cancels the tick through fenceTick. The same rule
// as scaleTickToZero keeps a stalled replica from scaling up a controller that
// a newer owner powered off.
func (r *Reconciler) createTickStatefulSet(ctx context.Context, cr *v1alpha1.Controller, spec StatefulSetSpec) error {
	err := r.client.CreateStatefulSet(ctx, spec,
		func(ctx context.Context) error { return r.writeTickStatus(ctx, cr) })
	if err != nil {
		fenceTick(ctx, err, "statefulset scale-up", cr.ResourceVersion)
	}
	return err
}

// setTickHibernated sets status.hibernated of the tick's Controller to want
// only while it still carries cr.ResourceVersion, and moves cr.ResourceVersion
// forward. It reports whether it wrote. The tick decides from its own read,
// so the flag in cr is the live flag exactly when the precondition holds. A
// stalled replica therefore cannot hibernate a controller that a newer owner
// woke. A conflict cancels the tick context through fenceTick. Never call
// SetHibernated from the tick: its fresh read defeats the fence.
func (r *Reconciler) setTickHibernated(ctx context.Context, cr *v1alpha1.Controller, want bool) (bool, error) {
	if cr.Status.Hibernated == want {
		return false, nil
	}
	rv, err := r.client.SetHibernatedAt(ctx, cr.Name, cr.Namespace, cr.ResourceVersion, want)
	if err != nil {
		fenceTick(ctx, err, "hibernation", cr.ResourceVersion)
		return false, err
	}
	cr.ResourceVersion = rv
	cr.Status.Hibernated = want
	if want {
		now := metav1Now()
		cr.Status.HibernatedAt = &now
	} else {
		cr.Status.HibernatedAt = nil
	}
	return true, nil
}

const reconcileBlockedMessageCap = 2048

// capConditionMessage cuts message to reconcileBlockedMessageCap bytes.
func capConditionMessage(message string) string {
	if len(message) <= reconcileBlockedMessageCap {
		return message
	}
	message = message[:reconcileBlockedMessageCap]
	// The cap is a byte length; a byte-boundary cut can split a multi-byte
	// UTF-8 rune. Drop the trailing partial rune so the value we persist
	// into the Kubernetes status stays valid UTF-8 (at most utf8.UTFMax-1
	// bytes are trimmed, only on the rare over-cap path).
	for len(message) > 0 && !utf8.ValidString(message) {
		message = message[:len(message)-1]
	}
	return message
}

// markReconcileBlocked sets ConditionReconcileBlocked=True with the given
// reason/message, stamps LastReconcileError/LastReconcileErrorAt, records
// the gauge, and persists via persistStatusDiagnostics. Called immediately
// before each in-scope site's existing `return`, so the returned
// error is unchanged — Reconcile's rate-limited-requeue behavior is
// unaffected.
func (r *Reconciler) markReconcileBlocked(ctx context.Context, cr *v1alpha1.Controller, reason, message string) {
	r.setReconcileBlocked(ctx, cr, reason, message)
	r.persistStatusDiagnostics(ctx, cr)
}

// setReconcileBlocked is markReconcileBlocked with no write of the status. A pass
// that goes on calls it, and the write at the end of the pass stores the condition.
func (r *Reconciler) setReconcileBlocked(ctx context.Context, cr *v1alpha1.Controller, reason, message string) {
	message = capConditionMessage(message)
	now := metav1Now()
	// LastTransitionTime is deliberately left zero-valued here: setCondition's
	// stamp logic only advances it when the condition's Status actually flips,
	// matching the standard Kubernetes condition contract this codebase already
	// follows elsewhere. LastReconcileErrorAt is the separate, always-updated
	// "when did we last see this" timestamp.
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionReconcileBlocked,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	cr.Status.LastReconcileError = message
	cr.Status.LastReconcileErrorAt = &now
	r.metrics.reconcileBlockedGauge.Record(ctx, 1, metric.WithAttributes(
		attribute.String("namespace", cr.Namespace),
		attribute.String("controller", cr.Name),
	))
}

// blockOnProfileRead reports a provisioning pass that a failed read of the
// version profile stops, and returns the error of the pass. It runs before
// any write that the profile decides, so no pod starts on another image or
// plugin set.
func (r *Reconciler) blockOnProfileRead(ctx context.Context, cr *v1alpha1.Controller, err error) error {
	r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedVersionProfileUnreadable, err.Error())
	return fmt.Errorf("provisioning blocked: %w", err)
}

// refreshClassResolvedCondition re-evaluates the ClassResolved condition from
// the current spec.className. handleProvisioning maintains the condition on
// the provisioning path; this covers Running/Connected ticks, where the spec
// requires it to stay live — a className added, changed, or whose class was
// deleted after provisioning must be reflected without waiting for the next
// provisioning pass. Mutates cr.Status.Conditions only; the tick's normal
// status persistence carries it.
func (r *Reconciler) refreshClassResolvedCondition(ctx context.Context, cr *v1alpha1.Controller) {
	class, ok := r.resolveClassForCr(ctx, cr)
	cond := v1alpha1.ControllerCondition{Type: v1alpha1.ConditionClassResolved}
	switch {
	case !ok:
		cond.Status = metav1.ConditionFalse
		cond.Reason = v1alpha1.ReasonClassNotFound
		cond.Message = fmt.Sprintf("ControllerClass %q not found", cr.Spec.ClassName)
	case class != nil:
		cond.Status = metav1.ConditionTrue
		cond.Reason = v1alpha1.ReasonClassResolved
		cond.Message = fmt.Sprintf("ControllerClass %q resolved", class.Name)
	default:
		cond.Status = metav1.ConditionTrue
		cond.Reason = v1alpha1.ReasonNoClassConfigured
		cond.Message = "no className configured"
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, cond)
}

// isZeroClassSpec reports whether a ControllerClassSpec sets nothing at
// all. Uses reflect.DeepEqual, not ==, because ControllerClassSpec
// contains map/slice fields and is not a comparable type.
func isZeroClassSpec(spec v1alpha1.ControllerClassSpec) bool {
	return reflect.DeepEqual(spec, v1alpha1.ControllerClassSpec{})
}

// mergeClassPodDefaults returns a PodOverrides where every field the
// controller's own spec.podOverrides did NOT set falls back to the
// resolved ControllerClass's equivalent field. Controller spec always
// wins per-field except NodeSelector/PodLabels/PodAnnotations (key-level
// merged) and JvmOpts (space-joined, additive). Only called from
// handleProvisioning — these fields are provisioning-time-only, not
// continuously reconciled for an already-Connected Controller.
func mergeClassPodDefaults(class *v1alpha1.ControllerClass, po *v1alpha1.PodOverrides) *v1alpha1.PodOverrides {
	if class == nil || isZeroClassSpec(class.Spec) {
		return po
	}
	eff := po.DeepCopy()
	if eff == nil {
		eff = &v1alpha1.PodOverrides{}
	}
	eff.NodeSelector = v1alpha1.MergeStringMaps(class.Spec.NodeSelector, eff.NodeSelector)
	if eff.Affinity == nil {
		eff.Affinity = class.Spec.Affinity
	}
	if eff.SecurityContext == nil {
		eff.SecurityContext = class.Spec.SecurityContext
	}
	if len(eff.Tolerations) == 0 {
		eff.Tolerations = class.Spec.Tolerations
	}
	eff.PodLabels = v1alpha1.MergeStringMaps(class.Spec.PodLabels, eff.PodLabels)
	eff.PodAnnotations = v1alpha1.MergeStringMaps(class.Spec.PodAnnotations, eff.PodAnnotations)
	eff.JvmOpts = strings.TrimSpace(class.Spec.JvmOpts + " " + eff.JvmOpts)
	return eff
}

// resolveCoreSet returns the resolved plugin set for the controller's version.
// See coreSetForProfile.
func (r *Reconciler) resolveCoreSet(ctx context.Context, cr *v1alpha1.Controller, profile *v1alpha1.JenkinsVersionProfile, logger *slog.Logger) ([]pluginlock.PluginEntry, error) {
	return coreSetForProfile(ctx, r.client, r.getOperatorNamespace(), cr.Spec.Version, profile, logger)
}

// coreSetForProfile returns the plugin set of version. The controller path and
// the fleet upgrade share it, so both compare pins with the same set.
// When a profile is matched and PluginSetReady, it reads the materialized
// ConfigMap. No profile, a profile that is not ready, and an empty set fall
// back to the embedded baseline. A failed read of the ConfigMap wraps
// errProfileRead. An absent ConfigMap is a failed read too, because the
// profile controller writes it again on its next tick.
func coreSetForProfile(ctx context.Context, client ResourceClient, operatorNamespace, version string, profile *v1alpha1.JenkinsVersionProfile, logger *slog.Logger) ([]pluginlock.PluginEntry, error) {
	if profile != nil && profileIsPluginSetReady(profile) && profile.Status.ContentRef != "" {
		var lockSet struct {
			Plugins []pluginlock.PluginEntry `yaml:"plugins"`
		}
		cmData, err := client.GetConfigMap(ctx, profile.Status.ContentRef, operatorNamespace)
		if err == nil {
			err = yaml.Unmarshal([]byte(cmData["plugins.yaml"]), &lockSet)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: plugin set of profile %s: %w", errProfileRead, profile.Name, err)
		}
		if len(lockSet.Plugins) > 0 {
			return lockSet.Plugins, nil
		}
		if logger != nil {
			logger.Warn("profile plugin set is empty, falling back to embedded baseline",
				"profile", profile.Name, "contentRef", profile.Status.ContentRef)
		}
	}
	coreSet, _ := pluginlock.Resolve(version)
	return coreSet, nil
}

// coreSetForCr resolves a controller's pinned plugin core set via its
// JenkinsVersionProfile (exact→line→embedded baseline). Used by BOTH provisioning
// and the connected-phase drift checks so the "desired" set compared against the
// baked plugins.txt is identical to what provisioning installed; otherwise a
// profile whose pinned set differs from the embedded baseline would report
// permanent spurious plugin drift.
func (r *Reconciler) coreSetForCr(ctx context.Context, cr *v1alpha1.Controller, logger *slog.Logger) ([]pluginlock.PluginEntry, error) {
	profile, _, err := r.resolveProfileForCr(ctx, cr)
	if err != nil {
		return nil, err
	}
	return r.resolveCoreSet(ctx, cr, profile, logger)
}

// profileIsPluginSetReady checks whether the profile has a PluginSetReady
// condition with Status==ConditionTrue.
func profileIsPluginSetReady(p *v1alpha1.JenkinsVersionProfile) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "PluginSetReady" && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// effectivePolicy resolves the effective ReconciliationPolicy for a controller.
// Per-controller spec > ProvisioningDefaults > hardcoded defaults.
// Fields are merged individually: setting only mode does not lose default timing values.
func (r *Reconciler) effectivePolicy(cr *v1alpha1.Controller) v1alpha1.ReconciliationPolicy {
	pol := v1alpha1.ReconciliationPolicy{
		Mode:                v1alpha1.ReconciliationModeAutomatic,
		MaxDeferSeconds:     1800,
		DrainTimeoutSeconds: 900,
		Interval:            &metav1.Duration{Duration: defaultReconcileInterval},
	}

	r.provisioningDefaultsMu.Lock()
	defs := r.provisioningDefaults
	r.provisioningDefaultsMu.Unlock()
	if defs != nil && defs.Spec.DefaultReconciliationPolicy != nil {
		dp := defs.Spec.DefaultReconciliationPolicy
		if dp.Mode != "" {
			pol.Mode = dp.Mode
		}
		if dp.MaxDeferSeconds > 0 {
			pol.MaxDeferSeconds = dp.MaxDeferSeconds
		}
		if dp.DrainTimeoutSeconds > 0 {
			pol.DrainTimeoutSeconds = dp.DrainTimeoutSeconds
		}
		if dp.Interval != nil {
			pol.Interval = dp.Interval
		}
	}

	if cr.Spec.ReconciliationPolicy != nil {
		cp := cr.Spec.ReconciliationPolicy
		if cp.Mode != "" {
			pol.Mode = cp.Mode
		}
		if cp.MaxDeferSeconds > 0 {
			pol.MaxDeferSeconds = cp.MaxDeferSeconds
		}
		if cp.DrainTimeoutSeconds > 0 {
			pol.DrainTimeoutSeconds = cp.DrainTimeoutSeconds
		}
		if cp.Interval != nil {
			pol.Interval = cp.Interval
		}
	}

	return pol
}

// effectiveInterval returns the reconciled interval for a controller, clamped
// to a sensible minimum.
func (r *Reconciler) effectiveInterval(cr *v1alpha1.Controller) time.Duration {
	policy := r.effectivePolicy(cr)
	if policy.Interval != nil && policy.Interval.Duration >= minReconcileInterval {
		return policy.Interval.Duration
	}
	if policy.Interval != nil && policy.Interval.Duration < minReconcileInterval && policy.Interval.Duration > 0 {
		logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
		logger.Warn("interval below minimum, clamping", "interval", policy.Interval.Duration, "min", minReconcileInterval)
	}
	return defaultReconcileInterval
}

// idleApplyWhen returns the ApplyWhen value of a push that waits for the
// running builds. It is empty for a cell, so a cell applies the push at once:
// a build of one tenant must not hold the folder of another tenant.
func idleApplyWhen(cr *v1alpha1.Controller) string {
	if isCellController(cr) {
		return ""
	}
	return "idle"
}

// wakeController enqueues a reconcile for the controller at key "namespace/name".
// If this replica owns the controller (or sharding is not wired), it enqueues
// locally with no API write. Otherwise it stamps the wake-requested annotation
// so the owning replica picks it up on the next periodic tick or annotation watch.
func (r *Reconciler) wakeController(key string) {
	ns, name, ok := strings.Cut(key, "/")
	if !ok {
		return
	}
	if err := r.routeWake(context.Background(), ns, name); err != nil {
		r.Logger.Warn("wake routing patch failed; owner will pick up on next periodic tick",
			"controller", key, "error", err)
	}
}

// routeWake is the step of wakeController. On the owning replica it
// enqueues locally and returns nil. On any other replica it returns the
// error of the wake-requested annotation patch.
func (r *Reconciler) routeWake(ctx context.Context, ns, name string) error {
	if r.ownsController(ns, name) {
		r.enqueueReconcile(ns + "/" + name)
		return nil
	}
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	return crdstore.PatchAnnotations[v1alpha1.Controller](ctx, r.store, name, ns,
		map[string]*string{annotationWakeRequested: &ts})
}

// enqueueReconcile pushes a controller-runtime reconcile event for the
// "namespace/name" key. Non-blocking: if the buffer is full the event is
// dropped, since the phase-based periodic requeue will still reconcile.
func (r *Reconciler) enqueueReconcile(key string) {
	if r.reconcileEvents == nil {
		return
	}
	namespace, name, ok := strings.Cut(key, "/")
	if !ok {
		return
	}
	ev := event.GenericEvent{Object: &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}}
	select {
	case r.reconcileEvents <- ev:
	default:
		r.Logger.Warn("reconcile event channel full, dropping on-demand trigger",
			"controller", key)
	}
}

// enqueueReconcileBlocking is enqueueReconcile for callers that must not lose
// the event (shard acquisition/resync, where no requeue is scheduled yet on
// this replica). Blocks up to 5s before dropping with an error log.
func (r *Reconciler) enqueueReconcileBlocking(key string) {
	if r.reconcileEvents == nil {
		return
	}
	namespace, name, ok := strings.Cut(key, "/")
	if !ok {
		return
	}
	ev := event.GenericEvent{Object: &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}}
	select {
	case r.reconcileEvents <- ev:
	case <-time.After(5 * time.Second):
		r.Logger.Error("reconcile event channel full for 5s, dropping shard enqueue (resync will retry)",
			"controller", key)
	}
}

// WakeController asks the owning replica to reconcile the controller
// namespace/name now. It does not touch hibernation. Only in-process
// operator callers use it.
func (r *Reconciler) WakeController(cluster, namespace, name string) {
	_ = cluster // operator always acts on its own cluster
	r.wakeController(namespace + "/" + name)
}

// WakeHibernatedController clears status.hibernated via the CAS helper, then
// wakes its reconcile goroutine so provisioning resumes promptly. It is a no-op
// for a controller that is not hibernated (a Stopped controller is never woken
// by traffic). Driven by wake commands the BFF publishes on wake.<cluster>.>.
func (r *Reconciler) WakeHibernatedController(ctx context.Context, namespace, name string) {
	changed, err := r.client.SetHibernated(ctx, name, namespace, false)
	if err != nil {
		r.Logger.Warn("wake hibernation clear failed", "controller", namespace+"/"+name, "error", err)
		return
	}
	if changed {
		r.Logger.Info("woke hibernated controller", "controller", namespace+"/"+name)
		r.wakeController(namespace + "/" + name)
	}
}

// ErrControllerStopped is returned by the authenticated hibernate and wake
// actions when the target controller has spec.powerState == "Stopped". Hard
// power beats hibernation, so neither action may run against a Stopped
// controller; the caller maps this to a conflict response.
var ErrControllerStopped = errors.New("controller is stopped (spec.powerState=Stopped)")

// lockForApprove takes the controller lock for an approve. It waits at most
// approveLockWait for the tick that holds the lock, then returns an error
// that tells the user to retry. On success the caller must call unlock.
func (r *Reconciler) lockForApprove(ctx context.Context, key string) (unlock func(), err error) {
	waitCtx, cancel := context.WithTimeout(ctx, r.approveLockWait)
	defer cancel()
	if err := r.controllerLocks.Lock(waitCtx, key); err != nil {
		return nil, fmt.Errorf("controller %s is reconciling; retry the approve: %w", key, err)
	}
	return func() { r.controllerLocks.Unlock(key) }, nil
}

// ErrNotShardOwner reports that this replica does not own the controller.
// Every replica receives an approve request, and only the owner may act on
// it. The caller sends no reply, so the owner's reply is the only one.
var ErrNotShardOwner = errors.New("controller is not owned by this operator replica")

// HibernateController parks a controller on demand via the status
// compare-and-swap helper, independent of spec.hibernation.enabled, then
// nudges the owning replica so the hibernated branch scales the workload
// down promptly. It refuses a Stopped controller: hard power beats
// hibernation, and a Stopped controller must not be left with a stale
// hibernation flag.
func (r *Reconciler) HibernateController(ctx context.Context, namespace, name string) error {
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, namespace)
	if err != nil {
		return fmt.Errorf("get controller: %w", err)
	}
	if cr.Spec.PowerState == "Stopped" {
		return ErrControllerStopped
	}
	if _, err := r.client.SetHibernated(ctx, name, namespace, true); err != nil {
		return fmt.Errorf("set hibernated: %w", err)
	}
	r.Logger.Info("hibernated controller", "controller", namespace+"/"+name)
	r.wakeController(namespace + "/" + name)
	return nil
}

// WakeControllerAction clears a controller's hibernation via the status
// compare-and-swap helper and nudges the owning replica so provisioning
// resumes promptly. It is the authenticated request-reply counterpart to
// WakeHibernatedController (the fire-and-forget traffic wake): it refuses a
// Stopped controller and returns errors to the caller instead of logging them.
func (r *Reconciler) WakeControllerAction(ctx context.Context, namespace, name string) error {
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, namespace)
	if err != nil {
		return fmt.Errorf("get controller: %w", err)
	}
	if cr.Spec.PowerState == "Stopped" {
		return ErrControllerStopped
	}
	if _, err := r.client.SetHibernated(ctx, name, namespace, false); err != nil {
		return fmt.Errorf("clear hibernated: %w", err)
	}
	r.Logger.Info("woke hibernated controller", "controller", namespace+"/"+name)
	r.wakeController(namespace + "/" + name)
	return nil
}

// Reprovision forces the next reconcile of the controller to re-push the full
// desired state to the mite, bypassing the convergence short-circuit, and then
// to run a provisioning pass, which writes the StatefulSet. The mite writes the
// JCasC, the RBAC, and the items again, also when they did not change. It always
// stamps the force-reprovision annotation (the annotation update IS the wake);
// the owning replica's watch fires on it.
func (r *Reconciler) Reprovision(cluster, namespace, name string) {
	_ = cluster // operator always acts on its own cluster
	if err := r.ReprovisionAction(context.Background(), namespace, name); err != nil {
		r.Logger.Warn("reprovision annotation patch failed", "controller", namespace+"/"+name, "error", err)
	}
}

// ReprovisionAction is the request-reply form of Reprovision. It returns the
// error of the force-reprovision annotation patch. The apiserver answers
// NotFound for a patch of a missing controller.
func (r *Reconciler) ReprovisionAction(ctx context.Context, namespace, name string) error {
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if err := crdstore.PatchAnnotations[v1alpha1.Controller](ctx, r.store, name, namespace,
		map[string]*string{annotationForceReprovision: &ts}); err != nil {
		return fmt.Errorf("stamp force-reprovision annotation: %w", err)
	}
	return nil
}

// ErrNoPendingRestart is the refusal of an approval for a controller with no
// pending restart.
var ErrNoPendingRestart = errors.New("no pending restart")

// PendingRestartChangedError is the refusal of an approval whose pending
// change is not the one that the caller reviewed. Changes names the
// sections of the current pending change.
type PendingRestartChangedError struct {
	Changes []string
}

func (e *PendingRestartChangedError) Error() string {
	return fmt.Sprintf("the pending change changed (%s); review it and approve again", strings.Join(e.Changes, ", "))
}

// pendingChanges answers the sections of a pending restart, and "unknown"
// when it names none, so a refusal always names at least one section.
func pendingChanges(p *v1alpha1.PendingRestart) []string {
	if p == nil || len(p.Changes) == 0 {
		return []string{"unknown"}
	}
	return append([]string(nil), p.Changes...)
}

// ApproveRestart applies a pending configuration change. action must be
// "reload" (JCasC reload), "restart" (push, then a pod delete),
// "force-restart" (a pod delete with no push and no pending change),
// "approve" (release manual-drift push with idle gating),
// or "force" (release manual-drift push immediately). A restart is one pod
// delete: no later pass repeats it, and the mite drains the builds when the
// pod terminates. A non-empty
// expectedContentHash is the content hash of the pending change that the
// caller reviewed; the approval refuses when the pending change differs. For
// "plugin-roll" it is the target checksum of the reviewed roll.
func (r *Reconciler) ApproveRestart(ctx context.Context, cluster, namespace, name, action, expectedContentHash string) error {
	_ = cluster // operator always acts on its own cluster
	// A send from a replica that does not own the controller subscribes to
	// the mite there, and its status writes race the owner's.
	ctx, leave, owned := r.enterShard(ctx, namespace, name)
	if !owned {
		return ErrNotShardOwner
	}
	defer leave()
	key := namespace + "/" + name
	unlock, err := r.lockForApprove(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	logger := r.Logger.With("controller", key)
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, namespace)
	if err != nil {
		return fmt.Errorf("get controller: %w", err)
	}
	// A send to a controller under deletion subscribes to its mite again
	// after the deletion released the subscription.
	if !cr.DeletionTimestamp.IsZero() {
		return fmt.Errorf("controller %s is being deleted", key)
	}

	pol := r.effectivePolicy(cr)

	if action == "force-restart" {
		if err := r.restartPod(ctx, cr, v1alpha1.ReasonForceRestartApproved,
			"deleted the pod for an approved force restart"); err != nil {
			return fmt.Errorf("force-restart via pod delete: %w", err)
		}
		logger.Info("force-restart issued")
		r.emitOperatorEvent("restart.approved", cr, "force restart approved by user", "")
		r.wakeController(key)
		return nil
	}

	// Plugin-roll branch: record the one-shot approval checksum so the next
	// reconcile bumps the annotation. A plugin-roll approval never reaches
	// the pending-restart path below, because that path sends the pending
	// configuration change to the mite.
	if action == "plugin-roll" {
		if cr.Status.PendingPluginRoll == nil {
			return fmt.Errorf("%w for %s", ErrNoPendingPluginRoll, key)
		}
		target := cr.Status.PendingPluginRoll.TargetChecksum
		if expectedContentHash != "" && expectedContentHash != target {
			return fmt.Errorf("%w (%s)", ErrPluginRollChanged, key)
		}
		if _, err := crdstore.MutateStatus(ctx, r.store, name, namespace, func(fresh *v1alpha1.Controller) (bool, error) {
			return approvePluginRoll(&fresh.Status, target)
		}); err != nil {
			return fmt.Errorf("persist plugin-roll approval: %w", err)
		}
		logger.Info("plugin-roll approved, will roll on next reconcile", "targetChecksum", target)
		r.emitOperatorEvent("pluginRoll.approved", cr, "plugin roll approved by user", "")
		r.wakeController(key)
		return nil
	}

	if cr.Status.PendingRestart == nil {
		return fmt.Errorf("%w for %s", ErrNoPendingRestart, key)
	}

	desired, draining, err := r.assembleApproveState(ctx, cr)
	if err != nil {
		return err
	}

	// Set the Reload flag on the DesiredStateCommand for "reload" action
	// before sending so the mite receives it.
	if action == "reload" {
		desired.Reload = true
	}

	// The mite answers with the hash of the command. The status keeps the hash
	// with the tenant homes, so the command must carry the same one.
	desiredHash := computeDesiredStateHash(desired)
	desired.DesiredStateHash = desiredHash

	// The approval sends only the content that the pending restart holds.
	// Tenant homes are placement data, so they go out as current.
	if err := r.checkPendingContent(ctx, cr, desired, desiredHash, expectedContentHash); err != nil {
		return err
	}

	// "restart" action: release the manual-mode push and issue a drain-aware
	// safe restart (re-honors idle gating).
	switch action {
	case "restart":
		desired.ApplyWhen = idleApplyWhen(cr)
		desired.MaxDeferSec = int64(pol.MaxDeferSeconds)
		desired.DrainTimeoutSec = int64(pol.DrainTimeoutSeconds)
	case "approve":
		desired.ApplyWhen = idleApplyWhen(cr)
		desired.MaxDeferSec = int64(pol.MaxDeferSeconds)
		desired.DrainTimeoutSec = int64(pol.DrainTimeoutSeconds)
	case "force":
		desired.ApplyWhen = "automatic"
		desired.MaxDeferSec = int64(pol.MaxDeferSeconds)
		desired.DrainTimeoutSec = int64(pol.DrainTimeoutSeconds)
	default: // reload
		// reload: push with Reload=true (existing behavior, no idle gating).
	}

	// The shard can move during the reads above. The new owner received
	// this request as a non-owner and dropped it, so this replica replies
	// with an error that the caller can retry.
	if !r.ownsController(namespace, name) {
		return fmt.Errorf("controller %s moved to another operator replica; retry the approve", key)
	}
	// A shard release cancels ctx when another replica can own the
	// controller.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("controller %s moved to another operator replica; retry the approve: %w", key, err)
	}
	pushedAt := metav1Now()
	sendErr := r.miteTransport.Send(ctx, namespace, name, &mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_DesiredState{
			DesiredState: desired,
		},
	})
	// The deletion can complete between the check above and the send, and
	// the send subscribes to the mite again. The second read releases that
	// subscription.
	r.forgetIfDeleted(ctx, namespace, name)
	// A shard move during the send leaves the subscription on a replica
	// that no longer owns the mite.
	if !r.ownsController(namespace, name) {
		r.forgetMite(namespace, name)
	}
	if sendErr != nil {
		return fmt.Errorf("send desired state: %w", sendErr)
	}
	r.markReprovisionSent(cr)
	r.updatePushedSeed(ctx, cr, desired)

	if action == "restart" {
		if err := r.restartPod(ctx, cr, v1alpha1.ReasonRestartApproved,
			"deleted the pod for an approved restart"); err != nil {
			return fmt.Errorf("restart via pod delete: %w", err)
		}
		logger.Info("restart requested, desired state pushed with idle gating + pod delete")
	} else {
		logger.Info("manual config action completed", "action", action)
	}

	// The owner's reconcile can write status during the send. The
	// compare-and-swap changes only the approve's own fields on a fresh read,
	// so it never writes back a stale field.
	approvedPending := cr.Status.PendingRestart.DesiredStateHash
	if _, err := crdstore.MutateStatus(ctx, r.store, name, namespace, func(fresh *v1alpha1.Controller) (bool, error) {
		// A pending restart raised after the read is not the one approved,
		// so it stays for the user to approve.
		if fresh.Status.PendingRestart != nil && fresh.Status.PendingRestart.DesiredStateHash == approvedPending {
			fresh.Status.PendingRestart = nil
		}
		fresh.Status.DesiredStateHash = desiredHash
		fresh.Status.DesiredContentHash = computeDesiredContentHash(desired)
		// The push is in flight until a later apply result, so the tick
		// does not raise the failure that this approval answers again.
		fresh.Status.LastDesiredPushAt = &pushedAt
		recordCellDrainingTenants(&fresh.Status, isCellController(cr), draining)
		return true, nil
	}); err != nil {
		logger.Warn("failed to clear pending restart", "action", action, "error", err)
	}

	r.emitOperatorEvent("restart.approved", cr, fmt.Sprintf("%s approved by user", action), "")

	r.wakeController(key)

	return nil
}

// assembleApproveState builds the desired state that an approval sends
// from the current inputs.
//
// It also returns the draining tenants of that desired state, which the
// approval records with the hash.
func (r *Reconciler) assembleApproveState(ctx context.Context, cr *v1alpha1.Controller) (*mitev1.DesiredStateCommand, []string, error) {
	// Re-fetch bundle content from the materialized ConfigMap and resolve vars.
	resolvedBundle, _, _, _, err := r.resolveBundleForController(ctx, cr)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve bundle: %w", err)
	}
	if resolvedBundle.CellSameIDUndecided && !r.pluginWaitOver(cr, r.pluginNow()) {
		return nil, nil, ErrCellPluginUnknown
	}

	contrib, err := r.runnerContribution(ctx, cr)
	if err != nil {
		return nil, nil, fmt.Errorf("build runner contribution: %w", err)
	}

	desired, err := r.buildDesiredStateCommand(cr, resolvedBundle, contrib)
	if err != nil {
		return nil, nil, fmt.Errorf("build desired state: %w", err)
	}
	// The mite replaces its tenant set from every cell push, so a push
	// without tenant_homes holds back every tenant's triggers. The entries
	// are also inside the full hash.
	r.attachTenantHomes(ctx, cr, resolvedBundle.CellTenants, desired)
	return desired, resolvedBundle.CellDrainingTenants, nil
}

// checkPendingContent refuses an approval when the content that it built
// again differs from the content of the pending restart. It then records
// the new content as the pending restart, so the user can review it. When
// the new content is the delivered content, it clears the pending restart
// instead and answers ErrNoPendingRestart. It also refuses when the caller
// reviewed other content than the pending restart holds.
func (r *Reconciler) checkPendingContent(ctx context.Context, cr *v1alpha1.Controller,
	desired *mitev1.DesiredStateCommand, desiredHash, expectedContentHash string) error {
	contentHash := computeDesiredContentHash(desired)
	if cr.Status.PendingRestart.ContentHash != contentHash {
		changes := computeChangedSections(r.miteTransport.Snapshot(cr.Namespace, cr.Name), desired)
		now := metav1Now()
		var recorded []string
		gone := false
		if _, err := crdstore.MutateStatus(ctx, r.store, cr.Name, cr.Namespace, func(fresh *v1alpha1.Controller) (bool, error) {
			// A pending restart that another write cleared is not raised
			// again here; the tick raises it when it is still due.
			gone = fresh.Status.PendingRestart == nil
			if gone {
				return false, nil
			}
			// The change was taken back, so the approval has nothing to
			// send.
			if manualOperatorOwnedChange(&fresh.Status, contentHash) != placementApproval {
				gone = true
				fresh.Status.PendingRestart = nil
				return true, nil
			}
			raisePendingRestart(&fresh.Status, now, desiredHash, contentHash, changes)
			recorded = pendingChanges(fresh.Status.PendingRestart)
			return true, nil
		}); err != nil {
			return fmt.Errorf("record the new pending change: %w", err)
		}
		if gone {
			return fmt.Errorf("%w for %s/%s", ErrNoPendingRestart, cr.Namespace, cr.Name)
		}
		r.Logger.Info("approve refused: the pending content changed",
			"controller", cr.Namespace+"/"+cr.Name, "changes", recorded)
		return &PendingRestartChangedError{Changes: recorded}
	}
	if expectedContentHash != "" && expectedContentHash != contentHash {
		return &PendingRestartChangedError{Changes: pendingChanges(cr.Status.PendingRestart)}
	}
	return nil
}

// ErrNoPendingPluginRoll is the answer to a plugin-roll approval that finds
// no pending roll at its read or at its write.
var ErrNoPendingPluginRoll = errors.New("no plugin roll is pending; it was approved or is no longer needed")

// ErrPluginRollChanged is the answer to a plugin-roll approval whose target
// is no longer the pending target.
var ErrPluginRollChanged = errors.New("the pending plugin roll changed after it was read; check the pending roll and approve it again")

// approvePluginRoll records target as the approved plugin-roll checksum and
// clears the pending roll. It approves only the target that the caller read:
// a different pending target returns ErrPluginRollChanged. With no pending
// roll it returns ErrNoPendingPluginRoll: an approval or a managed-set change
// removed the roll, and this call cannot tell which target that was.
func approvePluginRoll(status *v1alpha1.ControllerStatus, target string) (bool, error) {
	if status.PendingPluginRoll == nil {
		return false, ErrNoPendingPluginRoll
	}
	if status.PendingPluginRoll.TargetChecksum != target {
		return false, ErrPluginRollChanged
	}
	status.ApprovedPluginRollChecksum = target
	status.PendingPluginRoll = nil
	return true, nil
}

// ApproveDeletion authorizes deleting a previously-deferred item even though a
// build may be running, issuing a targeted delete to the mite.
func (r *Reconciler) ApproveDeletion(ctx context.Context, cluster, namespace, name, path string) error {
	_ = cluster // operator always acts on its own cluster
	// Only the shard owner holds the mite's subscription, so a send from
	// another replica subscribes to the mite there.
	ctx, leave, owned := r.enterShard(ctx, namespace, name)
	if !owned {
		return ErrNotShardOwner
	}
	defer leave()
	key := namespace + "/" + name
	unlock, err := r.lockForApprove(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	logger := r.Logger.With("controller", key)
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, name, namespace)
	if err != nil {
		return fmt.Errorf("get controller: %w", err)
	}
	if !slices.ContainsFunc(cr.Status.PendingItemDeletions, func(d v1alpha1.PendingDeletion) bool { return d.Path == path }) {
		return fmt.Errorf("no pending deletion for %q on %s", path, key)
	}

	// A shard release cancels ctx when another replica can own the
	// controller. That replica must not see a delete from this one.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("controller %s moved to another operator replica; retry the approve: %w", key, err)
	}
	cmdID := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := r.miteTransport.SendImperative(ctx, namespace, name, &mitev1.ImperativeCommand{
		CommandId: cmdID,
		Type:      mitev1.CommandTypeDeleteItem,
		Target:    path,
	}); err != nil {
		return fmt.Errorf("send delete-item: %w", err)
	}
	// A shard move during the send makes the read above stale. The new
	// owner rewrites the pending list from the mite's next result, so this
	// replica skips the status write.
	if !r.ownsController(namespace, name) {
		logger.Info("shard moved during approve deletion; the new owner settles the status", "path", path)
		r.emitOperatorEvent("deletion.approved", cr, "item deletion approved by user", path)
		r.wakeController(key)
		return nil
	}

	// The shard can still move, and the owner's reconcile can write status,
	// after the check above. The compare-and-swap stamps only this entry
	// from a fresh read, so it never writes back a stale field.
	if _, err := crdstore.MutateStatus(ctx, r.store, name, namespace, func(fresh *v1alpha1.Controller) (bool, error) {
		return markDeletionApproved(&fresh.Status, path, cmdID, metav1Now()), nil
	}); err != nil {
		logger.Warn("failed to record deletion approval", "error", err)
	}
	r.emitOperatorEvent("deletion.approved", cr, "item deletion approved by user", path)
	r.wakeController(key)
	return nil
}

// markDeletionApproved records an approved delete on the pending entry for
// path. It clears any error from an earlier attempt. It reports false when
// the entry is gone.
func markDeletionApproved(status *v1alpha1.ControllerStatus, path, cmdID string, now metav1.Time) bool {
	for i := range status.PendingItemDeletions {
		if status.PendingItemDeletions[i].Path != path {
			continue
		}
		status.PendingItemDeletions[i].Approval = &v1alpha1.DeletionApproval{
			CommandID:  cmdID,
			ApprovedAt: now,
		}
		return true
	}
	return false
}

// applyDeleteItemResult applies a mite delete_item result to the pending
// deletion list. A success removes the entry, also when it answers an older
// approval, because the item is gone. A failure records the error on the
// entry, unless the error belongs to an older approval. It reports whether
// status changed.
func applyDeleteItemResult(status *v1alpha1.ControllerStatus, res *mitev1.CommandResult, now metav1.Time) bool {
	if res.CommandType != mitev1.CommandTypeDeleteItem || res.JobPath == "" {
		return false
	}
	idx := -1
	for i := range status.PendingItemDeletions {
		if status.PendingItemDeletions[i].Path == res.JobPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	if res.Success {
		return removePendingDeletion(status, res.JobPath)
	}
	entry := &status.PendingItemDeletions[idx]
	if entry.Approval != nil && entry.Approval.CommandID != "" && entry.Approval.CommandID != res.CommandId {
		return false
	}
	if entry.Approval == nil {
		// A shard move during the send skips the approval write. The
		// result then stands for the approval, so it sets the time too.
		entry.Approval = &v1alpha1.DeletionApproval{CommandID: res.CommandId, ApprovedAt: now}
	}
	failedAt := now
	entry.Approval.Error = truncate(res.Error, 1024)
	entry.Approval.FailedAt = &failedAt
	return true
}

// rebuildPendingDeletions builds the pending list from a desired-state
// result. An entry keeps its DetectedAt and approval record when the mite
// reports the same path again.
func rebuildPendingDeletions(old []v1alpha1.PendingDeletion, reported []*mitev1.DeferredDeletion, now metav1.Time) []v1alpha1.PendingDeletion {
	byPath := make(map[string]v1alpha1.PendingDeletion, len(old))
	for _, d := range old {
		byPath[d.Path] = d
	}
	pending := make([]v1alpha1.PendingDeletion, 0, len(reported))
	for _, d := range reported {
		entry := v1alpha1.PendingDeletion{Path: d.Path, Reason: d.Reason, DetectedAt: now}
		if prev, ok := byPath[d.Path]; ok {
			if !prev.DetectedAt.IsZero() {
				entry.DetectedAt = prev.DetectedAt
			}
			entry.Approval = prev.Approval
		}
		pending = append(pending, entry)
	}
	return pending
}

// itemsWalkReachedRemoval reports whether the items walk in a desired-state
// result reached the undeclared-item removal step. A successful items section
// reached it, or its walk was skipped after a clean walk. A walk with refusals
// reached it only when the mite read its managed-items cache.
func itemsWalkReachedRemoval(d *mitev1.DesiredStateResult) bool {
	return d.ItemsSuccess || d.ItemsRemovalReached
}

// applyDeferredDeletionsResult sets status.pendingItemDeletions from a
// desired-state result. A result that stops before the remove step keeps the
// pending list and its condition. A result from another cell instance changes
// nothing.
func applyDeferredDeletionsResult(cr *v1alpha1.Controller, d *mitev1.DesiredStateResult, now metav1.Time) {
	if isCellController(cr) && !cellResultFromCurrentInstance(cr, d) {
		return
	}
	if len(d.DeferredItemDeletions) > 0 {
		pending := rebuildPendingDeletions(cr.Status.PendingItemDeletions, d.DeferredItemDeletions, now)
		cr.Status.PendingItemDeletions = pending
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionDeletionPending,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonItemDeletionPending,
			Message: fmt.Sprintf("%d item deletion(s) deferred: a build is in progress", len(pending)),
		})
		return
	}
	if !itemsWalkReachedRemoval(d) {
		return
	}
	cr.Status.PendingItemDeletions = nil
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionDeletionPending,
		Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonNoDeletionPending,
	})
}

// removePendingDeletion removes the pending deletion entry for path from
// status and reports whether it found one. It sets DeletionPending to False
// when the list becomes empty.
func removePendingDeletion(status *v1alpha1.ControllerStatus, path string) bool {
	idx := -1
	for i, d := range status.PendingItemDeletions {
		if d.Path == path {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	status.PendingItemDeletions = append(status.PendingItemDeletions[:idx], status.PendingItemDeletions[idx+1:]...)
	if len(status.PendingItemDeletions) == 0 {
		status.Conditions = setCondition(status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionDeletionPending,
			Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonNoDeletionPending,
		})
	}
	return true
}

// computeChangedSections compares old and new component hashes and returns
// the names of sections that changed.
func computeChangedSections(snapshot *mitev1.StateSnapshot, desired *mitev1.DesiredStateCommand) []string {
	if snapshot == nil {
		var sections []string
		if desired.JcascYaml != "" {
			sections = append(sections, "config")
		}
		if desired.RbacYaml != "" {
			sections = append(sections, "rbac")
		}
		if desired.ItemsYaml != "" {
			sections = append(sections, "items")
		}
		if len(sections) == 0 {
			sections = append(sections, "unknown")
		}
		return sections
	}
	var changes []string
	newJcasc := sha256Hex([]byte(desired.JcascYaml))
	newRbac := sha256Hex([]byte(desired.RbacYaml))
	newItems := sha256Hex([]byte(desired.ItemsYaml))

	if newJcasc != "" && newJcasc != snapshot.ConfigHash {
		changes = append(changes, "config")
	}
	if newRbac != "" && newRbac != snapshot.RbacHash {
		changes = append(changes, "rbac")
	}
	if newItems != "" && newItems != snapshot.ItemsHash {
		changes = append(changes, "items")
	}
	if len(changes) == 0 {
		changes = append(changes, "unknown")
	}
	return changes
}

// reconcileController processes a Controller CR through the phase state machine.
func (r *Reconciler) reconcileController(ctx context.Context, cr *v1alpha1.Controller) (reconcileErr error) {
	start := time.Now()
	oldPhase := cr.Status.Phase
	tracer := otel.Tracer("varroa-operator")
	ctx, span := tracer.Start(ctx, "reconcile",
		trace.WithAttributes(
			attribute.String("controller", cr.Name),
			attribute.String("namespace", cr.Namespace),
			attribute.String("phase", string(cr.Status.Phase)),
		),
	)
	defer span.End()

	// secretsStateErr does not stop the pass, because the cell keeps its last
	// state. A pass that ends well reports it.
	var secretsStateErr error
	defer func() {
		duration := time.Since(start)
		result := "success"
		if reconcileErr != nil {
			result = "error"
			r.metrics.reconcileErrors.Add(ctx, 1, metric.WithAttributes(
				attribute.String("phase", string(cr.Status.Phase)),
			))
		} else if secretsStateErr != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedDesiredStatePushFailed, secretsStateErr.Error())
		} else if oldPhase != v1alpha1.ControllerPhaseFailed && !r.keepsPluginUnknown(cr) {
			if existing := findCondition(cr.Status.Conditions, v1alpha1.ConditionReconcileBlocked); existing != nil && existing.Status == metav1.ConditionTrue {
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionReconcileBlocked,
					Status:  metav1.ConditionFalse,
					Reason:  "ReconcileSucceeded",
					Message: "",
				})
				cr.Status.LastReconcileError = ""
				cr.Status.LastReconcileErrorAt = nil
				r.metrics.reconcileBlockedGauge.Record(ctx, 0, metric.WithAttributes(
					attribute.String("namespace", cr.Namespace),
					attribute.String("controller", cr.Name),
				))
			}
		}
		r.metrics.reconcileDuration.Record(ctx, duration.Milliseconds(), metric.WithAttributes(
			attribute.String("phase", string(cr.Status.Phase)),
			attribute.String("result", result),
		))
	}()

	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	logger.Info("reconciling controller")

	// If the CR is being deleted, run finalization and remove the finalizer.
	if !cr.DeletionTimestamp.IsZero() {
		logger.Info("deletion detected, running finalization")
		hadFinalizer := containsString(cr.Finalizers, finalizerName)
		if err := r.Finalize(ctx, cr); err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedFinalizeFailed, err.Error())
			return fmt.Errorf("finalize: %w", err)
		}
		// Clean up token record.
		r.miteTokenMu.Lock()
		delete(r.miteTokens, cr.Namespace+"/"+cr.Name)
		delete(r.lastMiteEpoch, cr.Namespace+"/"+cr.Name)
		delete(r.sentReprovision, cr.Namespace+"/"+cr.Name)
		r.miteTokenMu.Unlock()
		r.resetPresenceMisses(cr.Namespace + "/" + cr.Name)
		r.forgetMite(cr.Namespace, cr.Name)
		r.forgetBootCause(cr.Namespace + "/" + cr.Name)

		// Reset both per-controller gauges to 0 on deletion so series do not
		// stick at 1 if the controller is deleted while in a conflict/stale state.
		// These are synchronous OTel gauges: the label series is not physically
		// removed, it resets to 0 and lingers there until the operator restarts —
		// so consumers must alert on == 1, not on series presence (see the C2/C4
		// specs and docs/operations/observability.md).
		r.metrics.pluginLockConflictGauge.Record(ctx, 0, metric.WithAttributes(
			attribute.String("namespace", cr.Namespace),
			attribute.String("controller", cr.Name),
		))
		r.metrics.miteImageStaleGauge.Record(ctx, 0, metric.WithAttributes(
			attribute.String("namespace", cr.Namespace),
			attribute.String("controller", cr.Name),
		))

		cr.Finalizers = removeString(cr.Finalizers, finalizerName)
		if hadFinalizer {
			r.emitOperatorEvent("controller.deleted", cr, "controller deleted", "")
		}
		return nil
	}

	r.refreshMiteImageStaleness(ctx, cr)
	if cr.Status.Phase != v1alpha1.ControllerPhaseProvisioning {
		cr.Status.Conditions = removeConditionByType(cr.Status.Conditions, v1alpha1.ConditionProvisioningStep)
	}

	var err error
	// contrib carries the tick's one runners.BuildContribution read (design
	// D2, D11) from the Running/Connected case below to handleConnected, so
	// the cell NetworkPolicy and the pushed desired state never describe a
	// different runner set. It stays the zero value for every other phase.
	var contrib runners.RunnerContribution
	// contribErr is that read's failure. handleConnected finds it in
	// contrib.ReadErr and pushes nothing, so a failed read never stands in for
	// an empty set.
	var contribErr error
	// Powered-off: scale the StatefulSet to 0 and report Stopped. This must
	// actually scale the workload down (the replica count is otherwise only
	// applied in handleProvisioning, which the Stopped phase never reaches),
	// so powering off a running controller really stops Jenkins. scaleTickToZero
	// is a no-op when the StatefulSet is missing or already at 0.
	if cr.Spec.PowerState == "Stopped" {
		if serr := r.scaleTickToZero(ctx, cr); serr != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedScaleDownFailed, fmt.Sprintf("scale down statefulset (phase %s, powerState Stopped): %v", cr.Status.Phase, serr))
			return fmt.Errorf("scale down statefulset: %w", serr)
		}
		// Hard power beats hibernation: clear any stale hibernation flag so a
		// later power-on cannot resurrect it. Must go through setTickHibernated:
		// an in-memory assignment is silently dropped, because the flag is
		// excluded from the end-of-reconcile PatchControllerStatus.
		if _, herr := r.setTickHibernated(ctx, cr, false); herr != nil {
			logger.Warn("clear hibernation flag on stop", "error", herr)
			// A conflict cancelled the tick. Stop before the side effects
			// below.
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
		}
		clearMiteConnection(cr)
		if oldPhase != v1alpha1.ControllerPhaseStopped {
			cr.Status.Phase = v1alpha1.ControllerPhaseStopped
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionReady,
				Status:  metav1.ConditionFalse,
				Reason:  "PoweredOff",
				Message: "controller is stopped (spec.powerState=Stopped)",
			})
		}
		// Nothing wakes a stopped cell, so its tenants cannot wait for it. The
		// cell reports its lost pod and its unready period here, as it does
		// after any other pod loss. A hibernated cell keeps both, because a
		// trigger wakes it.
		if isCellController(cr) {
			r.updateCellInstance(ctx, cr)
			r.evaluateCellReadiness(ctx, cr, time.Now())
		}
		r.deleteWakeSlice(ctx, cr, logger)
		return nil
	}
	// Hibernated: scale the StatefulSet to 0 and report Hibernated. Mirrors the
	// Stopped branch above except the reason and phase names differ. Gated on
	// status.hibernated — hard power (Stopped) beats hibernation.
	if cr.Status.Hibernated && cr.Spec.PowerState != "Stopped" {
		// The phase and the Ready condition are set before the scale. The
		// scale fence writes the status of the tick, so it stores phase
		// Hibernated. A wake that clears status.hibernated after the fence
		// makes the end write of this tick conflict. The next tick then
		// reads phase Hibernated with the flag cleared, and it moves the
		// controller to Pending, which scales the StatefulSet up again.
		clearMiteConnection(cr)
		if oldPhase != v1alpha1.ControllerPhaseHibernated {
			cr.Status.Phase = v1alpha1.ControllerPhaseHibernated
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionReady,
				Status:  metav1.ConditionFalse,
				Reason:  v1alpha1.ReasonHibernated,
				Message: "controller is hibernated (status.hibernated=true)",
			})
		}
		if serr := r.scaleTickToZero(ctx, cr); serr != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedScaleDownFailed, fmt.Sprintf("scale down statefulset for hibernation (phase %s, status.hibernated): %v", oldPhase, serr))
			return fmt.Errorf("scale down statefulset for hibernation: %w", serr)
		}
		// Mint wake token if missing (D5).
		if cr.Status.WakeToken == "" {
			newToken, mintErr := mintWakeToken(cr.Spec.Hibernation, cr.Status.Hibernated, cr.Status.WakeToken, isCellController(cr))
			if mintErr != nil {
				logger.Warn("failed to mint wake token", "error", mintErr)
			} else if newToken != "" {
				cr.Status.WakeToken = newToken
			}
		}
		// A headless controller has no Ingress, so the wake slice serves nobody
		// (D5): skip the publish and remove any slice an earlier reconcile left
		// behind.
		if r.wakeEnabled && !v1alpha1.IsHeadless(cr) {
			ips, ipErr := r.operatorPodIPs(ctx)
			if ipErr != nil {
				logger.Warn("list operator pod IPs for wake EndpointSlice", "error", ipErr)
			} else if len(ips) == 0 {
				logger.Warn("no ready operator pod IPs for wake EndpointSlice")
			} else if sliceErr := r.client.EnsureWakeEndpointSlice(ctx, cr.Namespace, controllerPrefix(cr)+"-svc", ips, r.wakePort); sliceErr != nil {
				logger.Warn("ensure wake EndpointSlice", "error", sliceErr)
			} else {
				r.markWakeSlicePresent(cr)
			}
		} else {
			r.deleteWakeSlice(ctx, cr, logger)
		}
		return nil
	}
	// Powered back on: transition out of Stopped to Pending. handlePending
	// resets ProvisioningStartedAt, so re-provisioning (which scales the
	// StatefulSet back to 1) does not immediately hit the provisioning timeout.
	if oldPhase == v1alpha1.ControllerPhaseStopped {
		cr.Status.Phase = v1alpha1.ControllerPhasePending
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionReady,
			Status:  metav1.ConditionFalse,
			Reason:  "PoweredOn",
			Message: "controller is powering on",
		})
		// The stopped time must not count against the new pod, or the roll
		// rule deletes that pod before it can start. evacuate stays until the
		// cell is ready.
		if isCellController(cr) && cr.Status.Cell != nil && cr.Status.Cell.UnreadySince != nil {
			now := metav1.Now()
			cr.Status.Cell.UnreadySince = &now
		}
		return nil
	}
	// Leaving Hibernated: transition to Pending (re-provision path) and clear
	// the HibernationCronTriggersSkipped condition.
	if oldPhase == v1alpha1.ControllerPhaseHibernated && !cr.Status.Hibernated {
		cr.Status.Phase = v1alpha1.ControllerPhasePending
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionReady,
			Status:  metav1.ConditionFalse,
			Reason:  "Waking",
			Message: "controller is waking from hibernation",
		})
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionHibernationCronTriggersSkipped,
			Status: metav1.ConditionFalse,
			Reason: "Waking",
		})
		return nil
	}

	// A mite can connect and ask for a token before the first desired-state
	// push. The inbound subscription must exist from Provisioning on, or
	// NATS drops the request. Reconcile reaches here only on the owning replica.
	switch oldPhase {
	case v1alpha1.ControllerPhaseProvisioning, v1alpha1.ControllerPhaseRunning, v1alpha1.ControllerPhaseConnected, v1alpha1.ControllerPhaseFailed:
		if r.miteTransport != nil {
			r.miteTransport.EnsureInbound(cr.Namespace, cr.Name)
		}
		secretsStateErr = r.offerSecretsState(ctx, cr)
	}

	// reconcileSharedHostMismatch for all active phases: set Degraded/True
	// when a path-mode controller's Host differs from the dashboard host;
	// clear the condition when the mismatch is resolved.
	r.reconcileSharedHostMismatch(cr)

	// Wake-token mint per D5: generate a 128-bit token when hibernation
	// is enabled (or the controller is already hibernated) and no token exists.
	// Persist immediately — the active-phase handlers below do not patch status,
	// so an in-memory-only assignment would be re-minted (and discarded) every
	// tick and never reach the wake surface.
	if cr.Status.WakeToken == "" {
		newToken, mintErr := mintWakeToken(cr.Spec.Hibernation, cr.Status.Hibernated, cr.Status.WakeToken, isCellController(cr))
		if mintErr != nil {
			logger.Warn("failed to mint wake token", "error", mintErr)
		} else if newToken != "" {
			cr.Status.WakeToken = newToken
			if perr := r.writeTickStatus(ctx, cr); perr != nil {
				logger.Warn("failed to persist wake token", "error", perr)
				// A conflict cancelled the tick. Stop before the phase
				// handlers: some of their side effects take no context.
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
			}
		}
	}

	// Write status.cell.instance from the running pod (design D13, task
	// 6.0), before the self-announcement below reads it: a controller
	// with no cell role announces its own instance as its rehydrated
	// one, and a cell reads it for cells.RehydrationInputs.
	r.updateCellInstance(ctx, cr)

	// Announce this controller's generation-zero placement row (design D6,
	// D7) before any phase handler below can build a desired-state command.
	// A controller that sets no cell role is its own tenant and its own
	// cell; the fence needs the row with no exemption.
	r.announceSingleTenantPlacement(ctx, cr)

	// Keep the Service and Ingress converged after provisioning.
	// handleProvisioning creates them initially; once the controller is past
	// provisioning, reconcile updates to ports, TLS, annotations, and host on
	// every tick. Non-fatal: an update failure must not wedge an otherwise-
	// healthy controller.
	rolled := false
	switch oldPhase {
	case v1alpha1.ControllerPhaseRunning, v1alpha1.ControllerPhaseConnected:
		r.refreshClassResolvedCondition(ctx, cr)
		if err := r.reconcileService(ctx, cr); err != nil {
			r.Logger.Warn("reconcile service", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
		if err := r.reconcileIngress(ctx, cr); err != nil {
			r.Logger.Warn("reconcile ingress", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
		// Renew a cell's STS artifact credential before the phase
		// dispatch, so the ArtifactStorage condition the dispatch writes
		// sees this tick's issue result.
		r.renewArtifactCredential(ctx, cr)
		// One runner contribution read for the whole tick (design D2, D11):
		// the NetworkPolicy egress peers and the desired-state node list
		// below must describe the same runner set, so contrib is computed
		// once here and handed to handleConnected instead of read again.
		contrib, contribErr = r.runnerContribution(ctx, cr)
		if contribErr != nil {
			r.Logger.Warn("build runner contribution", "controller", cr.Namespace+"/"+cr.Name, "error", contribErr)
		} else if err := r.reconcileCellNetworkPolicy(ctx, cr, contrib); err != nil {
			r.Logger.Warn("reconcile cell network policy", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
		rolled = r.reconcilePodRolls(ctx, cr)
		r.deleteWakeSlice(ctx, cr, logger)
	}

	// eventFrom is the phase the end-of-pass phase event starts from. A pass
	// that runs the Connected handler after handleRunning moves it forward.
	eventFrom := oldPhase
	if !rolled {
		switch oldPhase {
		case "":
			err = r.handlePending(ctx, cr)
			// Emit controller.created only once per CR.
			key := cr.Namespace + "/" + cr.Name
			if err == nil && !r.seenControllers[key] {
				r.seenControllers[key] = true
				r.emitOperatorEvent("controller.created", cr, "controller created", "")
			}
		case v1alpha1.ControllerPhasePending:
			err = r.handlePending(ctx, cr)
		case v1alpha1.ControllerPhaseProvisioning:
			err = r.handleProvisioning(ctx, cr)
		case v1alpha1.ControllerPhaseRunning:
			err = r.handleRunning(ctx, cr)
			if err == nil && r.connectsInSamePass(cr, contribErr) {
				r.emitPhaseEvent(cr, oldPhase)
				eventFrom = v1alpha1.ControllerPhaseConnected
				err = r.runConnectedAfterRunning(ctx, cr, contrib)
			}
		case v1alpha1.ControllerPhaseConnected:
			err = r.handleConnected(ctx, cr, contrib)
			// An explicit reprovision writes the StatefulSet again after the
			// forced push. A pass that already left Connected keeps its phase.
			// A failed runner read keeps it too: provisioning needs no runner,
			// so it would replace the pod while no push can fill the new one.
			// Provisioning repeats each other read of the push and waits there.
			if err == nil && contribErr == nil && cr.Annotations[annotationForceReprovision] != "" &&
				cr.Status.Phase == v1alpha1.ControllerPhaseConnected {
				r.enterProvisioning(ctx, cr, "re-provisioning on request")
			}
		case v1alpha1.ControllerPhaseStopped:
			// Idle: StatefulSet is at 0 replicas. No action needed.
			return nil
		case v1alpha1.ControllerPhaseHibernated:
			// Parked: StatefulSet is at 0 replicas. No action needed.
			return nil
		case v1alpha1.ControllerPhaseFailed:
			r.handleFailed(ctx, cr)
		default:
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedUnknownPhase, fmt.Sprintf("unknown phase: %s", cr.Status.Phase))
			return fmt.Errorf("unknown phase: %s", cr.Status.Phase)
		}
	}

	if cr.Annotations[annotationForceReprovision] != "" && (oldPhase == v1alpha1.ControllerPhaseProvisioning ||
		oldPhase == v1alpha1.ControllerPhaseConnected && cr.Status.Phase == v1alpha1.ControllerPhaseProvisioning) {
		markProvisioningOnRequest(cr)
	}

	if err != nil {
		return err
	}

	// Sync RBAC bindings from rbacSpec on every non-deleting pass.
	if syncErr := r.syncRBACBindings(ctx, cr); syncErr != nil {
		r.Logger.Warn("sync RBAC bindings failed", "error", syncErr)
	}

	// Sync the OverlayActive condition on every non-deleting pass.
	cr.Status.Conditions = setCondition(cr.Status.Conditions, overlayActiveCondition(cr))

	// Evaluate cell readiness on every non-deleting pass (design D6): the
	// CellReady/WarmPool conditions, the roll, and the evacuate signal.
	// Runs after the phase handler above, so it always reads this tick's
	// freshest ArtifactStorage condition. A no-op for a non-cell.
	r.evaluateCellReadiness(ctx, cr, time.Now())

	// Emit phase transition events if the phase changed.
	if cr.Status.Phase != eventFrom {
		r.emitPhaseEvent(cr, eventFrom)
	}

	return nil
}

func (r *Reconciler) handlePending(ctx context.Context, cr *v1alpha1.Controller) error {
	tracer := otel.Tracer("varroa-operator")
	ctx, span := tracer.Start(ctx, "reconcile.handlePending")
	defer span.End()

	// Add finalizer (persisted by the operator loop via PatchControllerFinalizers).
	if !containsString(cr.Finalizers, finalizerName) {
		cr.Finalizers = append(cr.Finalizers, finalizerName)
	}

	// Tenancy gate: if the namespace is not managed (scoped mode), hold in Pending
	// with ConditionDegraded / ReasonTargetNamespaceUnmanaged.
	if r.tenancy != nil {
		if state, err := r.tenancy.Classify(ctx, cr.Namespace); err == nil {
			if state == tenancy.NamespaceUnmanaged {
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
					Reason:             v1alpha1.ReasonTargetNamespaceUnmanaged,
					Message:            "namespace " + cr.Namespace + " is not in managedNamespaces; add it and helm upgrade",
					LastTransitionTime: metav1Now(),
				})
				return nil // hold in Pending; requeue on normal tick
			}
			// Ready: reason-scoped clear so we never clobber a Degraded set by another subsystem.
			if d := findCondition(cr.Status.Conditions, v1alpha1.ConditionDegraded); d != nil &&
				d.Status == metav1.ConditionTrue && d.Reason == v1alpha1.ReasonTargetNamespaceUnmanaged {
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
					Reason: v1alpha1.ReasonTargetNamespaceReady, LastTransitionTime: metav1Now(),
				})
			}
		}
	}

	// Verify the effective ComposedBundle exists. Any phase (including Invalid
	// and Pending) is accepted — the controller will wait in Provisioning if the
	// bundle is not Ready.
	//
	// A nil spec.composedBundleRef resolves to the built-in starter bundle
	// rather than failing, so the only way to land here is a bundle that is
	// genuinely absent: a named one that does not exist, or — if the operator
	// has not finished seeding on a fresh install — the starter itself, which
	// the next tick resolves.
	bundleRef := r.effectiveBundleRef(cr)
	if _, err := r.getComposedBundle(ctx, bundleRef.Name, bundleRef.Namespace); err != nil {
		msg := fmt.Sprintf("composed bundle %s: %v", bundleRef.Name, err)
		if cr.Spec.ComposedBundleRef == nil {
			msg = fmt.Sprintf("built-in starter bundle %s/%s is not available yet: %v",
				bundleRef.Namespace, bundleRef.Name, err)
		}
		condition := v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionBundleFailed,
			Status:  metav1.ConditionTrue,
			Reason:  "BundleResolutionFailed",
			Message: msg,
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, condition)
		cr.Status.Phase = v1alpha1.ControllerPhaseFailed
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedBundleUnreadable, msg)
		return err
	}

	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionBundleResolved,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1Now(),
		Reason:             "BundleReferenceValid",
	})

	// Transition to Provisioning
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	now := metav1Now()
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
	})
	return nil
}

// controllerPrefix returns a unique naming prefix for all Kubernetes resources
// owned by this Controller. It incorporates the first 8 characters of the CR's
// UID, guaranteeing names are unique even across delete/recreate cycles.
//
// Kubernetes resource names are limited to 253 characters. The longest name
// derived from this prefix is the PVC "jenkins-home-{prefix}-0" (15 extra
// characters), so the prefix is capped at 238 characters. Some child resources
// (notably Services) require DNS-1035 names that start with a letter, while the
// Controller CR name may start with a digit, so generated prefixes are made
// DNS-1035-safe without changing the Controller's own name.
func controllerPrefix(cr *v1alpha1.Controller) string {
	uid := string(cr.UID)
	if len(uid) > 8 {
		uid = uid[:8]
	}
	const maxPrefixLen = 253 - 15 // 238: reserved for "-jenkins-home-X"
	name := cr.Name
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = "c-" + name
	}
	if len(name)+1+len(uid) > maxPrefixLen {
		name = name[:maxPrefixLen-len(uid)-1]
	}
	return name + "-" + uid
}

// IngressName returns the name of the Ingress that the operator reconciles
// for cr. The Ingress has no owner reference, so its name is the only link
// from the object to its Controller. Preflight reads this name to tell a
// controller's own Ingress from another claim on the same host.
func IngressName(cr *v1alpha1.Controller) string {
	return controllerPrefix(cr) + "-ingress"
}

// PodName returns the StatefulSet pod name for the given controller and
// ordinal. Pods are named "<controllerPrefix>-<ordinal>" — i.e.
// "<name>-<uid8>-0" — not the bare CR name. Callers outside this package (e.g.
// the BFF log streamer) must use this to address a controller's pod; using
// "<name>-0" misses every UID-named controller.
func PodName(cr *v1alpha1.Controller, ordinal int) string {
	return fmt.Sprintf("%s-%d", controllerPrefix(cr), ordinal)
}

// cellExcludedPlugins lists the plugins that a cell never installs. A cell
// home is temporary, so a Job DSL seed job cannot keep the jobs it makes.
var cellExcludedPlugins = map[string]bool{"job-dsl": true}

// cellInstalledSet returns set without the cellExcludedPlugins entries when cr
// is a cell. Every other controller gets set unchanged.
func cellInstalledSet(cr *v1alpha1.Controller, set []pluginlock.PluginEntry) []pluginlock.PluginEntry {
	if !isCellController(cr) {
		return set
	}
	kept := make([]pluginlock.PluginEntry, 0, len(set))
	for _, e := range set {
		if !cellExcludedPlugins[e.ArtifactID] {
			kept = append(kept, e)
		}
	}
	return kept
}

// managedPluginLines returns the ordered, deduplicated managed plugin lines for
// plugins.txt. Core lockfile entries come first (pinned); non-core entries from
// PluginSpec (if non-empty) or bundle plugins.yaml follow, with duplicates of
// core entries dropped. Each line is "artifactId[:version]".
// coreSet is the resolved plugin set from a JenkinsVersionProfile (or the
// embedded baseline when no profile matched).
// On a cell, the function drops each plugin in cellExcludedPlugins from the core set and from the bundle or pluginSpec entries.
func managedPluginLines(cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle, coreSet []pluginlock.PluginEntry) []string {
	var excluded map[string]bool
	if isCellController(cr) {
		excluded = cellExcludedPlugins
	}
	coreIDs := make(map[string]bool, len(coreSet))
	var lines []string
	for _, e := range coreSet {
		if excluded[e.ArtifactID] {
			continue
		}
		coreIDs[e.ArtifactID] = true
		if e.Version != "" {
			lines = append(lines, e.ArtifactID+":"+e.Version)
		} else {
			lines = append(lines, e.ArtifactID)
		}
	}

	nonCore, _ := nonCorePluginEntries(cr, resolved)

	for _, e := range nonCore {
		if e.ArtifactId == "" || excluded[e.ArtifactId] {
			continue
		}
		if coreIDs[e.ArtifactId] {
			continue
		}
		if e.Version != "" {
			lines = append(lines, e.ArtifactId+":"+e.Version)
		} else {
			lines = append(lines, e.ArtifactId)
		}
		// Track to deduplicate later non-core entries with the same artifact ID.
		coreIDs[e.ArtifactId] = true
	}
	return lines
}

// nonCorePluginEntries returns the effective non-core plugin pins and the name
// of the surface they came from. The source is part of the return value rather
// than re-derived by callers: a second copy of this precedence would eventually
// disagree and send an operator to edit a file that holds no pin.
func nonCorePluginEntries(cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle) ([]v1alpha1.PluginEntry, string) {
	if cr.Spec.PluginSpec != nil && len(cr.Spec.PluginSpec.Entries) > 0 {
		return append([]v1alpha1.PluginEntry(nil), cr.Spec.PluginSpec.Entries...), "spec.pluginSpec"
	}
	if resolved != nil && resolved.PluginsYAML != "" {
		entries, err := parsePluginEntries(resolved.PluginsYAML)
		if err == nil {
			return entries, "the bundle"
		}
	}
	return nil, "the bundle"
}

func pluginVersionConflict(cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle, coreSet []pluginlock.PluginEntry) string {
	locked := make(map[string]string, len(coreSet))
	for _, e := range coreSet {
		if e.ArtifactID != "" && !ucmeta.IsLatest(e.Version) {
			locked[e.ArtifactID] = e.Version
		}
	}
	entries, pinSource := nonCorePluginEntries(cr, resolved)
	for _, e := range entries {
		if e.ArtifactId == "" || ucmeta.IsLatest(e.Version) {
			continue
		}
		if lockedVersion, ok := locked[e.ArtifactId]; ok && lockedVersion != e.Version {
			return fmt.Sprintf("plugin %s requested at %s conflicts with profile lock %s; pin %s to %s (the JenkinsVersionProfile lock for this Jenkins version) or drop the pin to defer to the lock", e.ArtifactId, e.Version, lockedVersion, pinSource, lockedVersion)
		}
	}
	return ""
}

// pluginChangeDiff computes the human-readable diff between new and old
// managed plugin lines, formatted as "+id:ver" (added/changed) or "-id:ver" (removed).
func pluginChangeDiff(newLines, oldLines []string) []string {
	if oldLines == nil {
		return nil
	}
	oldSet := make(map[string]bool, len(oldLines))
	for _, l := range oldLines {
		oldSet[l] = true
	}
	newSet := make(map[string]bool, len(newLines))
	for _, l := range newLines {
		newSet[l] = true
	}
	var changes []string
	for _, l := range newLines {
		if !oldSet[l] {
			changes = append(changes, "+"+l)
		}
	}
	for _, l := range oldLines {
		if !newSet[l] {
			changes = append(changes, "-"+l)
		}
	}
	sort.Strings(changes)
	return changes
}

// resourceOverlayService returns the ResourceOverlay.Service YAML string for a
// Controller CR, or "" if none is set.
func resourceOverlayService(cr *v1alpha1.Controller) string {
	if cr.Spec.ResourceOverlay != nil {
		return cr.Spec.ResourceOverlay.Service
	}
	return ""
}

// resourceOverlayIngress returns the ResourceOverlay.Ingress YAML string for a
// Controller CR, or "" if none is set.
func resourceOverlayIngress(cr *v1alpha1.Controller) string {
	if cr.Spec.ResourceOverlay != nil {
		return cr.Spec.ResourceOverlay.Ingress
	}
	return ""
}

// tokenNeedsRemint reports whether a stored bootstrap token must be re-minted.
// A token is rotated when it is missing, not a current-format (v2) unexpired
// token, or no longer validates under the CURRENT signer. The last case catches
// a token that is structurally valid and unexpired but was signed under a
// previous CA/HMAC key — e.g. after a hive cluster's control plane was
// reinstalled and regenerated the internal CA. Without the signature check such
// a token passes the format gate and is never rotated, so the gateway rejects
// every reconnect with "invalid or expired bootstrap token".
// ensureBootstrapToken guarantees an unexpired, current-format bootstrap token
// exists in <pre>-bootstrap. Re-mint only happens when there is no token, the
// stored token is not a current-format (v2), unexpired token, or it no longer
// validates under the current signer — e.g. after a signer/format upgrade,
// expiry, or a control-plane reinstall that regenerated the internal CA
// (leaving an unexpired token signed under the OLD HMAC key that the gateway
// now rejects). A token that still validates is left untouched so reconnecting
// mites are not invalidated before Kubernetes propagates the Secret to mounted
// volumes (up to ~60 s lag).
//
// Called from every pre-Connected phase tick (Provisioning AND Running), not
// just Provisioning: the token TTL (15 min) can elapse while the pod is still
// pulling plugins in init, and by the time the mite first registers the phase
// has already advanced to Running. Without a remint there, the controller
// wedges on Unauthenticated registrations until provisioningTimeout fails it.
// A connected mite never reads the bootstrap token (it holds an mTLS cert), so
// reminting outside Connected is always safe.
//
// A token also belongs to one pod instance: the Secret's "instance" key
// names the pod uid that first ran with it. A replaced pod re-mints, because
// the old pod may have consumed the single-use token and a cell's emptyDir
// home keeps no mite identity across pods, so the new mite must bootstrap
// again. A token minted before any pod exists adopts the first pod it sees.
func (r *Reconciler) ensureBootstrapToken(ctx context.Context, cr *v1alpha1.Controller, pre string) error {
	secretName := pre + "-bootstrap"
	existing, _ := r.client.GetSecret(ctx, secretName, cr.Namespace)
	instance := ""
	if cr.Status.Cell != nil {
		instance = cr.Status.Cell.Instance
	}
	if !tokenNeedsRemint(r.tokenSigner, string(existing["token"]), cr.Name, cr.Namespace) {
		minted := string(existing["instance"])
		if instance == "" || minted == instance {
			return nil
		}
		if minted == "" {
			return r.client.CreateOrUpdateSecret(ctx, secretName, cr.Namespace, map[string][]byte{
				"token":    existing["token"],
				"instance": []byte(instance),
			})
		}
	}
	token, err := r.tokenSigner.GenerateToken(cr.Name, cr.Namespace, 15*time.Minute)
	if err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedBootstrapTokenFailed, err.Error())
		return fmt.Errorf("generate token: %w", err)
	}
	if err := r.client.CreateOrUpdateSecret(ctx, secretName, cr.Namespace, map[string][]byte{
		"token":    []byte(token),
		"instance": []byte(instance),
	}); err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedBootstrapTokenFailed, err.Error())
		return fmt.Errorf("create bootstrap secret: %w", err)
	}
	return nil
}

func tokenNeedsRemint(signer *mite.TokenSigner, token, controllerName, namespace string) bool {
	if len(token) == 0 || !mite.IsCurrentTokenFormat(token) {
		return true
	}
	_, err := signer.ValidateToken(token, controllerName, namespace)
	return err != nil
}

func (r *Reconciler) handleProvisioning(ctx context.Context, cr *v1alpha1.Controller) error {
	tracer := otel.Tracer("varroa-operator")
	ctx, span := tracer.Start(ctx, "reconcile.handleProvisioning")
	defer span.End()

	// Resolve ControllerClass (if configured) before any provisioning work.
	// Fail closed: a dangling className blocks StatefulSet/ConfigMap creation.
	class, classOK := r.resolveClassForCr(ctx, cr)
	if !classOK {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionClassResolved,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonClassNotFound,
			Message: fmt.Sprintf("ControllerClass %q not found", cr.Spec.ClassName),
		})
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedClassResolutionFailed, fmt.Sprintf("ControllerClass %q not found", cr.Spec.ClassName))
		return fmt.Errorf("controller class %q not found", cr.Spec.ClassName)
	}
	if class != nil {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionClassResolved,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonClassResolved,
			Message: fmt.Sprintf("ControllerClass %q resolved", class.Name),
		})
	} else {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionClassResolved,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonNoClassConfigured,
			Message: "no className configured",
		})
	}

	pre := controllerPrefix(cr)

	// Create/update the Service. Shared with the post-provisioning reconcile
	// path so the desired-service derivation lives in one place.
	{
		_, span := tracer.Start(ctx, "provision.createService")
		err := r.reconcileService(ctx, cr)
		span.End()
		if err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedServiceReconcileFailed, err.Error())
			return fmt.Errorf("reconcile service: %w", err)
		}
	}

	// Create the cell NetworkPolicy on the first tick a cell sees it. A
	// tenant is placed only on a Connected cell, so the per-tick block below
	// is what actually keeps this converged; this call only makes sure a
	// fresh cell is never briefly unprotected. Non-fatal: a NetworkPolicy
	// write failure must not wedge provisioning.
	{
		_, span := tracer.Start(ctx, "provision.reconcileCellNetworkPolicy")
		provContrib, err := r.runnerContribution(ctx, cr)
		if err == nil {
			err = r.reconcileCellNetworkPolicy(ctx, cr, provContrib)
		}
		span.End()
		if err != nil {
			r.Logger.Warn("reconcile cell network policy", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
	}

	// Create ServiceAccount for StatefulSet pods.
	// Create agent ServiceAccount and RBAC. Fail provisioning if the operator
	// lacks permissions — silent RBAC gaps make agent pods impossible to debug.
	saName := pre + "-agent"
	if err := r.client.CreateServiceAccount(ctx, saName, cr.Namespace); err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedAgentRBACFailed, err.Error())
		return fmt.Errorf("create agent serviceaccount %q: %w", saName, err)
	}
	if err := r.client.CreateAgentRBAC(ctx, saName, cr.Namespace); err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedAgentRBACFailed, err.Error())
		return fmt.Errorf("create agent RBAC %q: %w", saName, err)
	}

	// Only create the bootstrap token if one does not already exist. Rotating
	// on every tick invalidates reconnecting mite sidecars before Kubernetes
	// propagates the updated Secret to mounted volumes (up to ~60 s lag).
	secretName := pre + "-bootstrap"
	if err := r.ensureBootstrapToken(ctx, cr, pre); err != nil {
		return err
	}

	// Create plugins ConfigMap
	pluginsCMName := pre + "-plugins"
	var pluginsTxt string
	// Read the existing ConfigMap for the diff and for a held plugin roll.
	oldCMData, oldCMErr := r.client.GetConfigMap(ctx, pluginsCMName, cr.Namespace)
	oldLines := strings.Split(oldCMData["plugins.txt"], "\n")
	if len(oldLines) == 1 && oldLines[0] == "" {
		oldLines = nil
	}

	resolved, targetBundleHash, bundleIdent, artifactCond, resolveErr := r.resolveBundleForController(ctx, cr)
	// A Secret read fault surfaces as ReconcileBlocked, not as a bundle wait:
	// the bundle itself resolved fine, and cellConfigGateReason below would
	// otherwise return nil on this same tick, before resolveArtifactSecret
	// ever runs, leaving the fault invisible on status.
	if errors.Is(resolveErr, errArtifactSecretRead) {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, artifactCond)
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedArtifactSecretFailed, resolveErr.Error())
		return fmt.Errorf("resolve artifact secret: %w", resolveErr)
	}
	if errors.Is(resolveErr, errProfileRead) {
		return r.blockOnProfileRead(ctx, cr, resolveErr)
	}
	// Every Controller now has an effective bundle — a named one or the built-in
	// starter — so a resolve failure is always worth blocking on. The former
	// `&& ComposedBundleRef != nil` exemption existed only for the no-bundle
	// case, which no longer occurs.
	// A refused items bundle is a fault, not a wait. Report it under its own
	// reason so the condition does not read as a bundle that still materializes.
	if errors.Is(resolveErr, errItemsRefused) {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionBundleResolved,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonItemsRefused,
			Message: resolveErr.Error(),
		})
		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("provisioning blocked: items refused: %w", resolveErr)
	}
	if resolveErr != nil {
		// The bundle's plugins.yaml drives plugins.txt, which is baked into the
		// plugins-init container at pod creation. handleProvisioning runs ONLY in
		// the Provisioning phase, so a core-only plugins.txt written here while the
		// ComposedBundle is still materializing never self-heals once the controller
		// connects — the bundle-declared plugins (e.g. workflow-aggregator) would be
		// silently dropped. Block provisioning until the bundle is resolved instead
		// of baking an incomplete plugin set; the next tick re-provisions with the
		// full set. (Matches the documented intent that a controller waits in
		// Provisioning until its bundle is Ready.)
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionBundleResolved,
			Status:  metav1.ConditionFalse,
			Reason:  "BundleNotMaterialized",
			Message: fmt.Sprintf("waiting for composed bundle to materialize before provisioning plugins: %v", resolveErr),
		})
		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("provisioning blocked until bundle materializes: %w", resolveErr)
	}
	// The bundle resolved, so clear a stale False left by an earlier tick.
	// setCondition keeps LastTransitionTime while the status is unchanged.
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionBundleResolved,
		Status: metav1.ConditionTrue,
		Reason: "BundleReferenceValid",
	})
	// Report the artifact-storage merge step's outcome (task 5.6): True/
	// External when the fragment applied, False/LocalOnly or
	// False/PluginMissing otherwise.
	if artifactCond.Type != "" {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, artifactCond)
	}
	// Cell configuration gate (design D6, task 5.1): a cell that fails the
	// record-store, blob-tier, or artifact-storage gate gets no pod. This
	// check must run here, immediately after resolveBundleForController,
	// because it reads the ArtifactStorage condition that call just
	// computed — evaluateCellReadiness (called once per tick from
	// reconcileController) sets the CellReady condition itself; this early
	// return only stops the StatefulSet build below.
	if isCellController(cr) && cellConfigGateReason(r.claimGate, r.blobstoreURL, &artifactCond) != "" {
		return nil
	}
	// Resolve the plugin set from JenkinsVersionProfile (or embedded baseline).
	profile, matchKind, err := r.resolveProfileForCr(ctx, cr)
	if err != nil {
		return r.blockOnProfileRead(ctx, cr, err)
	}
	// Bake-time compat gate (guard-version-upgrade-path §7): a provably-unsafe
	// core (older than the effective plugin-set source, or unparseable with no
	// vouching profile) would crash-loop plugins-init. Block BEFORE the
	// plugins.txt write and all StatefulSet work later in this function, so a
	// deny never rolls anything. The condition is (re)written every pass.
	compat := EvaluateCoreCompat(cr.Spec.Version, profile, matchKind, ProfilePluginSetReady(profile), pluginlock.Baseline(), pluginlock.SupportedFloor())
	r.setVersionUpgradeBlocked(cr, compat)
	if compat.Verdict != CompatOK {
		// The pod that ran before still starts, from the StatefulSet and the
		// ConfigMaps as they are. Only a new pod template is refused.
		exists, err := r.startUnchangedPod(ctx, cr)
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, err.Error())
			return fmt.Errorf("start statefulset: %w", err)
		}
		if !exists {
			r.persistStatusDiagnostics(ctx, cr)
			return fmt.Errorf("version upgrade blocked: %s", compat.Message)
		}
		defaults, err := r.readProvisioningDefaults(ctx)
		if err != nil {
			r.persistStatusDiagnostics(ctx, cr)
			return fmt.Errorf("read provisioning defaults: %w", err)
		}
		return r.awaitPodStart(ctx, cr, defaults)
	}
	coreSet, err := r.resolveCoreSet(ctx, cr, profile, r.Logger)
	if err != nil {
		return r.blockOnProfileRead(ctx, cr, err)
	}
	// The pin gates judge only the plugins this controller installs. A cell
	// never installs a cellExcludedPlugins entry, so its pin is not a conflict.
	installedSet := cellInstalledSet(cr, coreSet)
	// PluginPinConflict runs before the blocking pluginVersionConflict gate below
	// so it still fires on the same reconcile that gate blocks on — placing it
	// after would skip this independent signal exactly when it's most relevant.
	if report, pinErr := bundle.CheckPluginPins(resolved.RawPluginsYAML, installedSet); pinErr == nil {
		if len(report.Conflicts) > 0 {
			r.surfacePluginPinConflict(ctx, cr, bundleIdent, pluginPinConflictMessage(report))
		} else {
			r.clearPluginPinConflict(ctx, cr, bundleIdent)
		}
	}
	lines := managedPluginLines(cr, resolved, coreSet)
	pluginsTxt = strings.Join(lines, "\n")

	// plugins-init and casc-seed read the two ConfigMaps at each pod start,
	// so a held change must stay out of them until its approval, the end of
	// the rollout pause, or its wave.
	pol := r.effectivePolicy(cr)
	hold := r.rolloutHoldFor(ctx, cr, bundleIdent, targetBundleHash, pol.Mode, provisioningOnRequest(cr))
	if hold.err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedWaveGateCheckFailed, hold.err.Error())
		return fmt.Errorf("check the rollout gates of the pod start: %w", hold.err)
	}
	source, err := r.podStartSourceFor(ctx, cr, pol.Mode, hold.active())
	if err != nil {
		if errors.Is(err, errProfileRead) {
			return r.blockOnProfileRead(ctx, cr, err)
		}
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, err.Error())
		return fmt.Errorf("select the content of the pod start: %w", err)
	}

	// Compute gated plugins-checksum (design §3); the decision logic is
	// table-tested in desiredstate_test.go.
	desiredChecksum := sha256Hex([]byte(pluginsTxt))
	// An empty checksum means no StatefulSet and passes the gate, so a failed
	// read must not count as one: it rolls a plugin set that nobody approved.
	appliedChecksum, err := r.client.GetStatefulSetPluginsChecksum(ctx, pre, cr.Namespace)
	if err != nil {
		err = fmt.Errorf("read applied plugins checksum: %w", err)
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, err.Error())
		return fmt.Errorf("create statefulset: %w", err)
	}
	pluginRoll := func(pass bool) pluginRollDecision {
		return computePluginRollGate(desiredChecksum, appliedChecksum,
			cr.Status.ApprovedPluginRollChecksum, pol.Mode, pass)
	}
	roll := pluginRoll(cr.Annotations[annotationForceReprovision] != "" || source == podStartPresent)
	// A rollout hold defers the roll in each mode and past an approval. It
	// asks the gate as manual mode with no approval, so a recorded approval
	// stays for the pass after the hold.
	rolloutHeld := hold.active() && source == podStartApproved
	if rolloutHeld {
		roll = computePluginRollGate(desiredChecksum, appliedChecksum, "", v1alpha1.ReconciliationModeManual, false)
	}
	podPluginsTxt := pluginsTxt
	if roll.RaisePending && source == podStartApproved {
		if oldCMErr != nil && !apierrors.IsNotFound(oldCMErr) {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedPluginsConfigMapFailed, oldCMErr.Error())
			return fmt.Errorf("read plugins configmap: %w", oldCMErr)
		}
		switch old := oldCMData["plugins.txt"]; old {
		case "", pluginsTxt:
			// No other list exists, so the pod gets the present list and
			// the checksum must say so. An earlier pass that wrote the
			// list and then failed also ends here.
			if old == "" {
				r.Logger.Error("no approved plugin list exists; the pod starts with the present list",
					"controller", cr.Namespace+"/"+cr.Name, "configMap", pluginsCMName)
			}
			roll = pluginRoll(true)
		default:
			podPluginsTxt = old
		}
	}
	// A held pod start uses nothing of the target version, so a conflicting
	// pin of that version does not block it.
	if conflict := pluginVersionConflict(cr, resolved, installedSet); conflict != "" {
		r.surfacePluginConflict(ctx, cr, conflict)
		if !rolloutHeld {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedPluginConflict, conflict)
			return fmt.Errorf("plugin version conflict: %s", conflict)
		}
	} else {
		r.clearPluginConflict(ctx, cr)
	}
	// In manual mode, the existing seed holds the content that was approved
	// last. During a rollout hold, it holds the content that Jenkins accepted
	// last. A document that the live reload refused also keeps its existing
	// seed value, so this pod does not boot on a configuration that Jenkins
	// refused. An image change that fails puts both ConfigMaps back. Each of
	// these needs the existing content, so a failed read stops the pass before
	// the first write.
	refusal := cr.Status.CascRefusal
	keepSeed := source == podStartApproved && cr.Status.LastDesiredPushAt != nil &&
		(rolloutHeld || pol.Mode == v1alpha1.ReconciliationModeManual)
	putBack := source == podStartPresent && cr.Status.FirstConnectedAt != nil
	if putBack && oldCMErr != nil && !apierrors.IsNotFound(oldCMErr) {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedPluginsConfigMapFailed, oldCMErr.Error())
		return fmt.Errorf("read plugins configmap: %w", oldCMErr)
	}
	cascCMName := cascConfigMapName(pre)
	oldSeed, seedErr := r.client.GetConfigMap(ctx, cascCMName, cr.Namespace)
	if (refusal != nil || keepSeed || putBack) && seedErr != nil && !apierrors.IsNotFound(seedErr) {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedCascConfigMapFailed, seedErr.Error())
		return fmt.Errorf("read casc configmap: %w", seedErr)
	}
	stsWritten := false
	if putBack {
		defer func() {
			if !stsWritten {
				r.restorePodStart(ctx, cr, pol.Mode, hold.active(), oldCMData, oldSeed)
			}
		}()
	}
	{
		_, span := tracer.Start(ctx, "provision.createConfigMap")
		pluginsData := map[string]string{
			"plugins.txt": podPluginsTxt,
		}
		err := r.client.CreateOrUpdateConfigMap(ctx, pluginsCMName, cr.Namespace, pluginsData)
		span.End()
		if err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedPluginsConfigMapFailed, err.Error())
			return fmt.Errorf("create plugins configmap: %w", err)
		}
	}
	// Set PluginLockMissing condition based on profile resolution.
	if matchKind == MatchBaseline && profile == nil {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: v1alpha1.ConditionPluginLockMissing, Status: metav1.ConditionTrue,
			Reason:  "NoLockForCore",
			Message: fmt.Sprintf("no version profile for %q; using embedded baseline %q", cr.Spec.Version, pluginlock.Baseline()),
		})
	} else {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: v1alpha1.ConditionPluginLockMissing, Status: metav1.ConditionFalse,
			Reason:  "LockMatched",
			Message: fmt.Sprintf("version profile matched for %q", cr.Spec.Version),
		})
	}

	// Create init.groovy.d ConfigMap
	initCMName := pre + "-init"
	initScript := `// Varroa setup is in varroa-mite-auth.groovy.`

	authScript := `
import java.util.logging.Logger

def log = Logger.getLogger('varroa-mite-auth')
// Realm and authorization are applied declaratively by JCasC at boot via
// CASC_JENKINS_CONFIG. This script intentionally no longer imperatively
// installs the security realm or rebuilds the authorization strategy.
log.info('Varroa init: realm and RBAC are managed declaratively by JCasC')
`

	{
		_, span := tracer.Start(ctx, "provision.createConfigMap")
		err := r.client.CreateOrUpdateConfigMap(ctx, initCMName, cr.Namespace, map[string]string{
			"init.groovy":             initScript,
			"varroa-mite-auth.groovy": authScript,
		})
		span.End()
		if err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedInitConfigMapFailed, err.Error())
			return fmt.Errorf("create init configmap: %w", err)
		}
	}

	// Create per-controller CASC ConfigMap (next-boot seed).
	seedRBAC := ""
	rbacYAML, humanAdmin, rbacErr := r.rbacGenerator.GenerateWithAdminCheck(cr)
	if rbacErr != nil {
		r.Logger.Warn("rbac generation failed during provisioning; omitting authz from CASC bundle", "error", rbacErr)
	} else if !humanAdmin && !adminLockoutOverridden(cr) {
		r.Logger.Info("rbac lockout guard withholding authz from CASC bundle during provisioning")
	} else {
		seedRBAC = rbacYAML
	}
	cascData := cascSeedData(resolved, seedRBAC)
	var kept map[string]string // the approved seed, nil when the start does not keep it
	if refusal != nil || keepSeed {
		existing := oldSeed
		if keepSeed {
			kept, _ = cascSeedPromoted(oldSeed, r.miteTransport.Snapshot(cr.Namespace, cr.Name))
			existing = kept
			if _, ok := kept[cascSeedConfigKey]; !ok {
				r.Logger.Error("no approved configuration exists; the pod starts with the present one",
					"controller", cr.Namespace+"/"+cr.Name, "configMap", cascCMName)
			}
			cascData = cascSeedApproved(cascData, existing)
		}
		cascData = cascSeedWithoutRefused(cascData, existing, refusal)
	}
	// The pod template describes what Jenkins reads, so its hash leaves the
	// pushed documents out.
	cascHash := cascContentHash(cascData)
	for _, key := range cascPushedDocs {
		if doc, ok := kept[key]; ok {
			cascData[key] = doc
		}
	}
	{
		_, span := tracer.Start(ctx, "provision.createConfigMap")
		err := r.client.CreateOrUpdateConfigMap(ctx, cascCMName, cr.Namespace, cascData)
		span.End()
		if err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedCascConfigMapFailed, err.Error())
			return fmt.Errorf("create casc configmap: %w", err)
		}
	}

	// Create StatefulSet. Read cluster-wide defaults once — the desired-state
	// builder and the update-center gate below both consume them.
	// A StatefulSet without their values gets another storage class, which no
	// later write corrects, so a failed read stops the pass.
	defaults, err := r.readProvisioningDefaults(ctx)
	if err != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, err.Error())
		return fmt.Errorf("create statefulset: %w", err)
	}

	if roll.ClearApproved {
		cr.Status.ApprovedPluginRollChecksum = ""
	}
	stsPluginsChecksum := roll.STSChecksum

	// Task 6.1: Raise/clear PluginRollPending condition.
	if rolloutHeld && roll.RaisePending {
		markRolloutHold(&cr.Status, hold)
	}
	if roll.RaisePending && (pol.Mode == v1alpha1.ReconciliationModeAutomatic ||
		desiredChecksum == cr.Status.ApprovedPluginRollChecksum) {
		// Only the rollout hold defers this roll.
		endPendingPluginRoll(&cr.Status)
	} else if roll.RaisePending {
		// Manual/idle — defer the roll and surface pending condition.
		raisePendingPluginRoll(&cr.Status, desiredChecksum, pluginChangeDiff(lines, oldLines))
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionPluginRollPending,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonPluginRollPending,
			Message: fmt.Sprintf("plugin roll pending approval (checksum: %s)", desiredChecksum[:8]),
		})
	} else if roll.ResolvePending {
		cr.Status.PendingPluginRoll = nil
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionPluginRollPending,
			Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonPluginRollApproved,
		})
	}

	// Resolve and project a cell's artifact Secret (tasks 5.1a, 5.1b, design
	// D1). Independent of the artifact-storage condition computed above:
	// CreateStatefulSet mounts whatever artifact Secret exists, whether or
	// not the fragment currently references it. A read or projection fault
	// must not build a pod on a stale or missing projection.
	artifactSecretName, artifactSecretHash, artifactSecretErr := r.resolveArtifactSecret(ctx, cr)
	if artifactSecretErr != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedArtifactSecretFailed, artifactSecretErr.Error())
		return fmt.Errorf("resolve artifact secret: %w", artifactSecretErr)
	}

	// Resolve the pool confidential store a pool cell mounts (design D5).
	// Every fault blocks the reconcile: the operator never builds a pool
	// cell on a private store.
	cellSecretsName, cellSecretsErr := r.resolveCellSecretsName(ctx, cr)
	if cellSecretsErr != nil {
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedCellSecretsFailed, cellSecretsErr.Error())
		return fmt.Errorf("resolve cell secrets: %w", cellSecretsErr)
	}

	stsSpec := r.buildStatefulSetSpec(cr, class, defaults, profile, stsBuildInputs{
		Name:                      pre,
		BootstrapSecret:           secretName,
		InitConfigMap:             initCMName,
		CascConfigMap:             cascCMName,
		CascContentHash:           cascHash,
		PluginsConfigMap:          pluginsCMName,
		PluginsChecksum:           stsPluginsChecksum,
		Policy:                    pol,
		ArtifactSecretName:        artifactSecretName,
		ArtifactSecretHash:        artifactSecretHash,
		ArtifactSharedCredentials: artifactSecretName != "" && r.artifactSTS.Enabled(),
		CellSecretsName:           cellSecretsName,
	})
	// Resolve plugin update center URLs with 3-tier precedence.
	// Fetch the UpdateCenter CR best-effort for UC readiness gating.
	var uc *v1alpha1.UpdateCenter
	if r.ucBaseURL != "" {
		if u, err := crdstore.Get[v1alpha1.UpdateCenter](ctx, r.store, "varroa-update-center", ""); err == nil {
			uc = u
		} else if !apierrors.IsNotFound(err) {
			r.Logger.Warn("failed to fetch UpdateCenter during provisioning; treating as absent",
				"controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
		// Not-found or other error: uc stays nil (UC treated as absent).
	}
	ucGate := resolveUpdateCenterGate(defaults, uc, r.ucBaseURL)
	stsSpec.PluginUpdateCenterURL = ucGate.URL
	stsSpec.PluginUpdateCenterDownloadURL = ucGate.DownloadURL
	stsSpec.PluginInfoURL = ucGate.PluginInfoURL

	// §5.2 fallback semantics — the decision is table-tested in
	// desiredstate_test.go; this switch only applies it.
	switch ucGate.Outcome {
	case ucGateFallbackOnline:
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionUpdateCenterFallback,
			Status:  metav1.ConditionTrue,
			Reason:  "UpdateCenterUnavailable",
			Message: "update center configured but unreachable; init container will use tool defaults",
		})
		r.Logger.Info("update center fallback — online mode, provisioning continues",
			"controller", cr.Namespace+"/"+cr.Name)
	case ucGateBlockAirgap:
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionWaitingForUpdateCenter,
			Status:  metav1.ConditionTrue,
			Reason:  "UpdateCenterUnavailable",
			Message: ucBlockAirgapMessage(uc),
		})
		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("update center not ready in air-gap mode")
	case ucGateClear:
		// UC ready or not configured: clear any stale fallback/waiting
		// conditions. An explicit download URL never touches the UC, so the
		// gate makes no claim for it and only clears its own stale True
		// verdict. The download-URL check and the plugins-init report own
		// their reasons.
		fb := findCondition(cr.Status.Conditions, v1alpha1.ConditionUpdateCenterFallback)
		gateStale := fb != nil && fb.Status == metav1.ConditionTrue && !ucFallbackOwnReason(fb.Reason)
		if !ucGate.DownloadURLExplicit || gateStale {
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:   v1alpha1.ConditionUpdateCenterFallback,
				Status: metav1.ConditionFalse,
				Reason: "UpdateCenterAvailable",
			})
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionWaitingForUpdateCenter,
			Status: metav1.ConditionFalse,
			Reason: "UpdateCenterAvailable",
		})
	case ucGateNoop:
		// Explicit defaults override both URL tiers: leave conditions untouched.
	}
	// A wrong explicit download URL makes jenkins-plugin-cli fall back to the
	// public archive for every plugin. The check only warns: it never blocks
	// provisioning, because the operator can reach a different network than
	// the pod.
	if ucGate.DownloadURLExplicit && r.downloadProbe != nil {
		if name, version, ok := firstVersionedPin(lines); ok {
			res := r.downloadProbe(ctx, ucGate.DownloadURL, name, version)
			if res.Verdict == downloadProbeNotFound {
				r.Logger.Warn("explicit plugin download URL answers not found",
					"controller", cr.Namespace+"/"+cr.Name, "url", res.URL, "status", res.Status)
			}
			cr.Status.Conditions = applyDownloadURLProbe(cr.Status.Conditions, res)
		}
	}
	{
		_, span := tracer.Start(ctx, "provision.createStatefulSet")
		err := r.createTickStatefulSet(ctx, cr, stsSpec)
		span.End()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, err.Error())
			return fmt.Errorf("create statefulset: %w", err)
		}
		stsWritten = true
		clearPodChangePending(cr)
	}

	// Create/update the Ingress. Shared with the post-provisioning reconcile path
	// so the desired-ingress derivation lives in one place.
	{
		_, span := tracer.Start(ctx, "provision.createIngress")
		err := r.reconcileIngress(ctx, cr)
		span.End()
		if err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedIngressCreateFailed, err.Error())
			return fmt.Errorf("create ingress: %w", err)
		}
	}

	// Shared-host mismatch is reconciled globally in reconcileController.

	// Compute overlay warnings for status surface (warn-but-allow).
	{
		ws, err := overlay.ScanOverrides(cr.Spec.PodOverrides, cr.Spec.ResourceOverlay)
		if err != nil {
			r.Logger.Warn("scan overrides failed", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		} else {
			cr.Status.OverlayWarnings = make([]v1alpha1.OverlayWarning, 0, len(ws))
			for _, w := range ws {
				cr.Status.OverlayWarnings = append(cr.Status.OverlayWarnings, v1alpha1.OverlayWarning{
					Resource: w.Resource,
					Path:     w.Path,
					Message:  w.Message,
				})
			}
		}
	}

	return r.awaitPodStart(ctx, cr, defaults)
}

// awaitPodStart ends a provisioning pass whose StatefulSet is scaled up. It
// moves cr to Running when the pod is ready, and to Failed when the
// provisioning budget is spent.
func (r *Reconciler) awaitPodStart(ctx context.Context, cr *v1alpha1.Controller, defaults *v1alpha1.ProvisioningDefaults) error {
	// Enforce provisioning timeout against ProvisioningStartedAt, not
	// CreationTimestamp. CreationTimestamp is the age of the CR object and
	// would immediately fail any controller that re-enters this phase after
	// an operator restart (all live CRs are older than 5 minutes).
	if cr.Status.ProvisioningStartedAt == nil {
		now := metav1Now()
		cr.Status.ProvisioningStartedAt = &now
	}
	// One pod read serves the budget and both failure checks. A failed read
	// returns the error, so no verdict is spent without the image-pull and
	// plugin-download credits.
	pod, err := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	if err != nil {
		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("read controller pod for provisioning budget: %w", err)
	}
	budget := r.provisioningBudgetFor(ctx, cr, pod, provisioningLimitsFrom(defaults), time.Now())
	// The plugins-init failure check runs before the verdict, so a plugins-init
	// that fails past the base budget shows PluginRollFailed on the tick it fails.
	if pod != nil {
		r.applyProvisioningPluginInitFailure(cr, pod)
	}
	if budget.exceeded() {
		setProvisioningStepCondition(cr, provisioningBudget{})
		cr.Status.Phase = v1alpha1.ControllerPhaseFailed
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionFailed,
			Status:  metav1.ConditionTrue,
			Reason:  "ProvisioningTimeout",
			Message: budget.failureMessage(),
		})
		r.deleteWakeSlice(ctx, cr, r.Logger.With("controller", cr.Namespace+"/"+cr.Name))

		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("provisioning timeout exceeded")
	}
	setProvisioningStepCondition(cr, budget)

	// Surface a Jenkins boot failure during initial provisioning. Without this, a
	// bad plugin pin leaves the controller in Provisioning with no visible cause.
	if pod != nil {
		r.applyJenkinsBootFailure(ctx, cr, pod)
	}

	// Only transition to Running when the StatefulSet is actually ready.
	ready, err := r.client.IsStatefulSetReady(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		// applyProvisioningPluginInitFailure may have just recorded a
		// PluginRollFailed diagnostic; don't let this error return drop it.
		r.persistStatusDiagnostics(ctx, cr)
		return fmt.Errorf("check statefulset readiness: %w", err)
	}
	if !ready {
		return nil // stay in Provisioning
	}

	r.deleteWakeSlice(ctx, cr, r.Logger.With("controller", cr.Namespace+"/"+cr.Name))
	cr.Status.Phase = v1alpha1.ControllerPhaseRunning
	return nil
}

const (
	// staleMiteThreshold is how long after LastSeen we consider a mite
	// definitively gone, even if the registry has stale data. The gateway
	// warning and the dashboard back end use the same value.
	staleMiteThreshold = bus.PresenceStaleAfter

	// streamLossMisses is the number of counted presence misses in a row that
	// move a Connected controller to Running.
	streamLossMisses = 3
)

// countPresenceMiss adds one counted presence miss for key and returns the count.
// Reconciles of different controllers run at once, so disconnectedTicksMu guards the map.
func (r *Reconciler) countPresenceMiss(key string) int {
	r.disconnectedTicksMu.Lock()
	defer r.disconnectedTicksMu.Unlock()
	r.disconnectedTicks[key]++
	return r.disconnectedTicks[key]
}

// resetPresenceMisses drops the presence miss count for key.
func (r *Reconciler) resetPresenceMisses(key string) {
	r.disconnectedTicksMu.Lock()
	defer r.disconnectedTicksMu.Unlock()
	delete(r.disconnectedTicks, key)
}

// reconcileStreamDegradedCondition mirrors the gateway's bus→stream bridge
// health onto the Controller as ConditionMiteStreamDegraded.
//
// The gateway retries a failed KV watch forever, so this condition is
// self-healing — but while it is True, desired
// state is not reaching the mite even though the controller is Connected,
// Ready and reports no apply failure. Without it the only evidence of a
// starved mite is a single controller-scoped gateway log line.
func (r *Reconciler) reconcileStreamDegradedCondition(cr *v1alpha1.Controller, logger *slog.Logger) {
	if r.miteTransport == nil {
		return
	}
	reason, degraded := r.miteTransport.StreamDegraded(cr.Namespace, cr.Name)
	if degraded {
		if reason == "" {
			reason = "gateway bus watch is not established"
		}
		logger.Warn("mite bus bridge degraded; gateway traffic is not reaching the mite", "reason", reason)
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionMiteStreamDegraded,
			Status:  metav1.ConditionTrue,
			Reason:  "BusWatchFailed",
			Message: reason,
		})
		return
	}
	// Only write the False condition once it has actually been True, so healthy
	// controllers do not carry a permanent no-op condition.
	if existing := findCondition(cr.Status.Conditions, v1alpha1.ConditionMiteStreamDegraded); existing == nil {
		return
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionMiteStreamDegraded,
		Status:  metav1.ConditionFalse,
		Reason:  "BusWatchHealthy",
		Message: "gateway is bridging desired state to the mite",
	})
}

// contrib is the caller's own single runners.BuildContribution read for
// this tick (design D2, D11), the same value the caller passes into
// reconcileCellNetworkPolicy. Reading it again here would let the pushed
// node list disagree with the cell NetworkPolicy's egress peers.
func (r *Reconciler) handleConnected(ctx context.Context, cr *v1alpha1.Controller, contrib runners.RunnerContribution) error {
	tracer := otel.Tracer("varroa-operator")
	ctx, span := tracer.Start(ctx, "reconcile.handleConnected")
	defer span.End()

	key := cr.Namespace + "/" + cr.Name
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	// Keep StatefulSet OIDC env vars in sync with current operator config.
	// UpdateStatefulSetOIDCEnv reads the live StatefulSet and only patches
	// if values differ, so calling it every tick is safe and idempotent.
	currentIssuer := r.Resolver.OIDCIssuer()
	currentLoginURL := r.Resolver.LoginURL(r.varroaRedirectURL)
	if err := r.client.UpdateStatefulSetOIDCEnv(ctx, controllerPrefix(cr), cr.Namespace, JenkinsAuthEnv{
		OIDCIssuer:      currentIssuer,
		LocalIssuer:     r.Resolver.LocalIssuer(),
		LoginURL:        currentLoginURL,
		OIDCUserClaim:   r.Resolver.OIDCUserClaim(),
		OIDCGroupClaim:  r.Resolver.OIDCGroupClaim(),
		PubKeyPEM:       r.mitePubKeyPEM(),
		PubKeyKID:       r.mitePubKeyKID(),
		Aud:             cr.Namespace + "/" + cr.Name,
		ApikeyVerifyURL: r.apikeyVerifyURL(),
		CAPEM:           r.caPEM,
	}); err != nil {
		logger.Error("failed to sync StatefulSet OIDC env", "error", err)
	}
	r.reconcileFleetPodLabel(ctx, cr)

	// Gather the transport observation; derivation is table-tested in
	// desiredstate_test.go.
	info, transportConnected, readErr := r.readPresence(cr.Namespace, cr.Name)
	snapshot := r.miteTransport.Snapshot(cr.Namespace, cr.Name)
	if err := r.recordPendingSignatures(ctx, cr, snapshot); err != nil {
		logger.Warn("read pool approvals for pending signatures", "error", err)
	}
	health := deriveMiteHealth(miteObservation{
		TransportConnected: transportConnected,
		ReadErr:            readErr,
		Version:            info.Version,
		LastHeartbeat:      info.LastHeartbeat,
		CertExpiry:         info.CertExpiry,
		StreamOpen:         info.StreamOpen,
		Health:             r.miteTransport.Health(cr.Namespace, cr.Name),
		Snapshot:           snapshot,
	}, cr.Status.LiveDrift, metav1Now())

	if !health.Connected {
		key = cr.Namespace + "/" + cr.Name
		var lastSeen *metav1.Time
		if cr.Status.MiteStatus != nil {
			lastSeen = cr.Status.MiteStatus.LastSeen
		}
		faultAt := r.lastPresenceFault(key)
		if !presenceMissCounts(health.Miss, lastSeen, faultAt, time.Now()) {
			// A fresh read error, or a miss soon after a failed read of
			// this mite, keeps the phase and the miss count.
			if health.Miss == presenceMissUnreadable {
				logger.Warn("mite presence read failed; phase kept", "error", readErr, "lastSeen", lastSeen)
			} else {
				logger.Info("mite presence miss after a failed presence read; not counted", "cause", health.Miss,
					"faultAt", faultAt, "lastSeen", lastSeen)
			}
			return nil
		}
		// MiteStreamDegraded means "connected, but the bridge is starving it",
		// so it stops being meaningful the moment the mite is gone — including
		// during the reconnect grace window below. Nothing else clears it
		// outside the Connected phase, so drop it here rather than leaving a
		// stale True while the controller waits in Running.
		cr.Status.Conditions = removeConditionByType(cr.Status.Conditions,
			v1alpha1.ConditionMiteStreamDegraded)
		detail := presenceMissDetail(health.Miss, readErr, info)
		misses := r.countPresenceMiss(key)
		if misses < streamLossMisses {
			// Grace period: mite may be reconnecting after operator restart.
			// Stay in Connected for a few ticks to allow reconnection.
			logger.Info("mite presence miss", "cause", health.Miss, "detail", detail,
				"miss", misses, "limit", streamLossMisses)
			return nil
		}

		// Clear the token record so a fresh one is issued on reconnect.
		// The mite's in-memory token is lost when it restarts.
		r.miteTokenMu.Lock()
		delete(r.miteTokens, key)
		r.miteTokenMu.Unlock()
		r.resetPresenceMisses(key)
		logger.Warn("mite stream lost; phase set to Running", "cause", health.Miss,
			"detail", detail, "lastHeartbeat", info.LastHeartbeat)
		markStreamLost(cr, key, info.LastHeartbeat, detail)
		return nil
	}
	// Reset disconnected counter when mite is connected.
	r.resetPresenceMisses(cr.Namespace + "/" + cr.Name)

	// A mite can hold a healthy gRPC stream while the gateway's bus→stream
	// bridge is broken, in which case no desired state reaches it and every
	// other signal still reads as healthy. Surface that explicitly.
	// Only meaningful once the mite is known connected.
	r.reconcileStreamDegradedCondition(cr, logger)

	// Apply the derived mite health: MiteStatus fields, LiveDrift, and the
	// ApplyDeferred/LiveDrift/Ready conditions, in order.
	if cr.Status.MiteStatus == nil {
		cr.Status.MiteStatus = &v1alpha1.MiteStatus{}
	}
	hs := health.MiteStatus
	cr.Status.MiteStatus.Connected = hs.Connected
	cr.Status.MiteStatus.Version = hs.Version
	cr.Status.MiteStatus.LastSeen = hs.LastSeen
	cr.Status.MiteStatus.CertExpiry = hs.CertExpiry
	if hs.LastHealthCheck != nil { // snapshot was present at observation time
		cr.Status.MiteStatus.JenkinsVersion = hs.JenkinsVersion
		cr.Status.MiteStatus.JenkinsHealth = hs.JenkinsHealth
		cr.Status.MiteStatus.LastHealthCheck = hs.LastHealthCheck
	}
	if health.LiveDrift != nil {
		cr.Status.LiveDrift = health.LiveDrift
	}
	for _, c := range health.Conditions {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, c)
	}

	// Drain pending results
	//
	// recv aliases the Reconciler receiver so the results loop below can
	// still reach it: the type switch on res.Result rebinds the name r to
	// each case's own asserted value, shadowing the receiver for the rest
	// of the loop body.
	recv := r
	// seedResult is the newest desired-state result of this drain. The
	// next-boot CASC seed advances on it once the desired state of this
	// tick is built.
	var seedResult *mitev1.DesiredStateResult
	for _, taken := range r.takeCommandResults(ctx, cr) {
		res := taken.res
		switch r := res.Result.(type) {
		case *mitev1.CommandResult_DesiredState:
			if r.DesiredState != nil {
				seedResult = r.DesiredState
				if r.DesiredState.ConfigSuccess {
					cr.Status.ConfigHash = r.DesiredState.AppliedHash
				}
				if r.DesiredState.RbacSuccess {
					cr.Status.RBACHash = r.DesiredState.AppliedHash
				}
				// status.cell.appliedTenants: the list advances on an items
				// apply that walked every item, with or without refusals,
				// when the hash matches the tracked desired-state hash. The
				// hash is the only success signal, because ControllerStatus
				// carries no applied-hash field of its own. A walk with
				// refusals sets item_failures. A parse error, a deadline, or
				// a failed existence check does not set it, so those results
				// do not advance the list. A tenant that the cell holds, or
				// that owns a refused item, keeps its previous state. A
				// draining tenant never enters the list, because
				// status.cell.drainingTenants names it. A result from another
				// cell instance changes neither the list nor the refused
				// tenant warnings. A result from another instance waits for
				// the next successful pod read.
				if isCellController(cr) && r.DesiredState.AppliedHash != "" &&
					r.DesiredState.AppliedHash == cr.Status.DesiredStateHash {
					if cellResultFromCurrentInstance(cr, r.DesiredState) {
						applyCellItemsResult(cr, r.DesiredState)
					} else if r.DesiredState.CellInstance != "" &&
						(r.DesiredState.ItemsSuccess || len(r.DesiredState.ItemFailures) > 0) && !taken.repeat {
						// Only a walk result is worth replaying. A result without a walk
						// changes nothing, so it must not overwrite a parked walk.
						recv.parkCellResult(cr.Namespace+"/"+cr.Name, r.DesiredState)
					}
				}
				// Rehydration result (design D13, task 6.2): update only
				// the entries whose CommandID matches this result. The
				// in-flight push maps each command that carried its bundle
				// to the ID its entries carry, so the result of a push
				// that a later push re-attached still counts. A
				// whole-bundle rehydration_error applies to every matching
				// entry; the flat rehydration_deferred_jobs list is
				// partitioned back to each tenant by its own job-path
				// prefix first.
				rehydrationID := res.CommandId
				var resultMatch rehydrationResultMatch
				if isCellController(cr) {
					if match, ok := recv.takeRehydrationResult(cr.Namespace+"/"+cr.Name, res.CommandId); ok {
						taken.push = &match
					}
					if taken.push != nil {
						rehydrationID = taken.push.StampedID
						resultMatch = *taken.push
					}
				}
				if isCellController(cr) && cr.Status.Cell != nil && len(cr.Status.Cell.Rehydration) > 0 {
					tenants := make([]string, 0, len(cr.Status.Cell.Rehydration))
					for _, e := range cr.Status.Cell.Rehydration {
						tenants = append(tenants, e.Tenant)
					}
					deferredByTenant := partitionJobPathsByTenant(r.DesiredState.RehydrationDeferredJobs, tenants)
					coveredByTenant := partitionJobPathsByTenant(resultMatch.CoveredJobPaths, tenants)
					reloadFailedByTenant := partitionReloadFailuresByTenant(r.DesiredState.RehydrationReloadFailures, tenants)
					matchedTenants := make(map[string]bool)
					for _, e := range cr.Status.Cell.Rehydration {
						if e.CommandID == rehydrationID {
							matchedTenants[e.Tenant] = true
						}
					}
					cr.Status.Cell.Rehydration = applyRehydrationResult(
						cr.Status.Cell.Rehydration, rehydrationID,
						r.DesiredState.RehydrationSuccess, r.DesiredState.RehydrationError,
						deferredByTenant, coveredByTenant, reloadFailedByTenant, taken.takenAt.Time,
					)
					cr.Status.Cell.TenantWarnings = branchScanFailedAfter(
						cr.Status.Cell.TenantWarnings, cr.Status.Cell, r.DesiredState, matchedTenants)
					pruneBranchScanFailedWarnings(cr.Status.Cell)
					if !taken.repeat {
						recv.noteRepoScans(cr.Namespace+"/"+cr.Name, r.DesiredState, matchedTenants, tenants, time.Now())
					}
				}
				// Number-only progress (design D4, task 5.7): a block
				// counts as seeded only once this matching, successful
				// result confirms it. A job whose reload failed is not
				// confirmed either, so the number cache never marks it seeded
				// and the next push resends it. See commitNumberOnlyProgress.
				if isCellController(cr) && !taken.repeat {
					unconfirmed := append([]string(nil), r.DesiredState.RehydrationDeferredJobs...)
					for _, failure := range r.DesiredState.RehydrationReloadFailures {
						if failure != nil {
							unconfirmed = append(unconfirmed, failure.Item)
						}
					}
					recv.commitNumberOnlyProgress(cr.Namespace+"/"+cr.Name, resultMatch.CellInstance, resultMatch.NumberOnlyJobPaths,
						r.DesiredState.RehydrationSuccess, r.DesiredState.RehydrationError, unconfirmed)
				}
				// DeletionPending: surface deferred item deletions from the mite.
				applyDeferredDeletionsResult(cr, r.DesiredState, taken.takenAt)
				// Build ApplyResult from the mite's per-section outcomes — records
				// per-section errors structurally on status (config, rbac, plugins, items).
				d := r.DesiredState
				if resultFromReplacedPod(cr, d) {
					continue
				}
				// The mite no longer runs a plugins section (managed plugins converge
				// via the init-container pod roll), so the plugins section is
				// always reported OK and never penalizes Succeeded.
				pluginsOK := true
				// The mite gives rbac.yaml its own verdict, so a refused
				// rbac.yaml names the rbac section and not config. A push
				// with no rbac.yaml reports the section as converged.
				ar := v1alpha1.ApplyResult{
					Hash:      d.AppliedHash,
					Timestamp: taken.takenAt,
					Instance:  d.CellInstance,
					Succeeded: d.ConfigSuccess && d.RbacSuccess && pluginsOK && d.ItemsSuccess,
					Sections: []v1alpha1.ApplySectionResult{
						{Name: "config", OK: d.ConfigSuccess, Error: truncate(d.ConfigError, 1024)},
						{Name: "rbac", OK: d.RbacSuccess, Error: truncate(d.RbacError, 1024)},
						// plugins section always OK since the mite never runs it;
						// plugins converge via the init-container pod roll.
						{Name: "plugins", OK: pluginsOK, Error: truncate(d.PluginsError, 1024)},
						{Name: "items", OK: d.ItemsSuccess, Error: truncate(d.ItemsError, 1024)},
					},
				}
				if taken.inHistory {
					continue
				}
				if sameOutcome(cr.Status.LastApplyResult, ar) {
					cr.Status.LastApplyResult.Timestamp = ar.Timestamp
					cr.Status.LastApplyResult.Instance = ar.Instance
					if len(cr.Status.ApplyHistory) > 0 {
						cr.Status.ApplyHistory[0].Timestamp = ar.Timestamp
						cr.Status.ApplyHistory[0].Instance = ar.Instance
					}
					continue
				}
				cr.Status.LastApplyResult = &ar
				cr.Status.ApplyHistory = append([]v1alpha1.ApplyResult{ar}, cr.Status.ApplyHistory...)
				if len(cr.Status.ApplyHistory) > 10 {
					cr.Status.ApplyHistory = cr.Status.ApplyHistory[:10]
				}
			}
		default:
			// Every CommandResult without a DesiredState payload is an imperative
			// ack (DELETE_ITEM, TRIGGER_BUILD, etc.). Always record it
			// last-one-wins on LastImperativeResult.
			if !taken.repeat {
				recv.recordImperativeOutcome(ctx, cr, res)
			}
			applyDeleteItemResult(&cr.Status, res, taken.takenAt)
			cr.Status.LastImperativeResult = &v1alpha1.ImperativeResult{
				CommandID:  res.CommandId,
				Success:    res.Success,
				Error:      res.Error,
				FinishedAt: taken.takenAt,
			}
		}
	}

	// Set ConfigApplyFailed condition from LastApplyResult (derived every tick,
	// including empty-drain ticks, so a stale True persists until a successful apply).
	{
		configFailed := false
		configErr := ""
		if cr.Status.LastApplyResult != nil {
			for _, s := range cr.Status.LastApplyResult.Sections {
				if s.Name == "config" {
					if !s.OK {
						configFailed = true
						configErr = s.Error
					}
					break
				}
			}
		}
		if configFailed {
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionConfigApplyFailed,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.ReasonJCascApplyFailed,
				Message: configErr,
			})
		} else {
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:   v1alpha1.ConditionConfigApplyFailed,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReasonConfigApplied,
			})
		}
	}

	// Read current snapshot
	snapshot = r.miteTransport.Snapshot(cr.Namespace, cr.Name)

	// Resolve bundle content from the materialized ConfigMap.
	var (
		resolvedBundle   *bundle.MaterializedBundle
		targetBundleHash string
		bundleIdent      bundleIdentity
		artifactCond     v1alpha1.ControllerCondition
		coreSet          []pluginlock.PluginEntry
		bundleErr        error
	)
	func() {
		_, span := tracer.Start(ctx, "bundle.resolve")
		defer span.End()
		if bundleErr = contrib.ReadErr; bundleErr != nil {
			return
		}
		resolvedBundle, targetBundleHash, bundleIdent, artifactCond, bundleErr = r.resolveBundleForController(ctx, cr)
		if bundleErr == nil && resolvedBundle != nil {
			span.SetAttributes(
				attribute.Int("variables_count", len(resolvedBundle.Variables)),
			)
		}
	}()
	if bundleErr == nil {
		coreSet, bundleErr = r.coreSetForCr(ctx, cr, logger)
	}
	if errors.Is(bundleErr, errArtifactSecretRead) {
		// The bundle resolved; only the artifact Secret read failed. Retire
		// a stale BundleFailed from an earlier tick — this path never
		// reaches the success-path clearBundleFailed call. Report the
		// read-failed ArtifactStorage condition instead, and keep serving
		// the last pushed desired state instead of pushing an incomplete
		// one this tick.
		clearBundleFailed(cr)
		cr.Status.Conditions = setCondition(cr.Status.Conditions, artifactCond)
		logger.Warn("artifact secret read failed in connected phase; keeping last-good desired state", "error", bundleErr)
		if _, isNew := r.newMiteStream(cr); isNew {
			r.sendContentHeld(ctx, cr, r.effectivePolicy(cr), logger)
		}
		return nil //nolint:nilerr // non-fatal in Connected phase
	}
	if bundleErr != nil {
		// A version between its two writes is a wait, not a failure.
		if !errors.Is(bundleErr, errBundleVersionSplit) {
			reason := "BundleResolutionFailed"
			if errors.Is(bundleErr, errItemsRefused) {
				reason = v1alpha1.ReasonItemsRefused
			}
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionBundleFailed,
				Status:  metav1.ConditionTrue,
				Reason:  reason,
				Message: bundleErr.Error(),
			})
		}
		// Non-fatal in Connected: surface the error on status but don't
		// crash the reconcile loop. The controller keeps serving last-good.
		logger.Warn("bundle resolution failed in connected phase", "error", bundleErr)
		if _, isNew := r.newMiteStream(cr); isNew {
			r.sendContentHeld(ctx, cr, r.effectivePolicy(cr), logger)
		}
		return nil //nolint:nilerr // non-fatal in Connected phase
	}

	// Evaluate PluginInstallRequired: compare resolved managed plugin set against
	// the baked plugins.txt ConfigMap. Skip on unusable baseline (ConfigMap read error
	// or empty baked set); the BundleFailed condition already covers the bundle-err
	// early-return case.
	desiredLines := managedPluginLines(cr, resolvedBundle, coreSet)
	// An unusable baseline proves no match, so it leaves this false.
	pluginsInstalled := false
	var pluginConflict string
	policy := r.effectivePolicy(cr)
	hold := r.rolloutHoldFor(ctx, cr, bundleIdent, targetBundleHash, policy.Mode,
		cr.Annotations[annotationForceReprovision] != "")
	{
		// Detection-only plugin lock conflict check (C4): surface the condition,
		// metric, and edge event but do NOT disrupt a running Connected controller.
		// The provisioning path (handleProvisioning) blocks on this same check.
		if pluginConflict = pluginVersionConflict(cr, resolvedBundle, cellInstalledSet(cr, coreSet)); pluginConflict != "" {
			r.surfacePluginConflict(ctx, cr, pluginConflict)
		} else {
			r.clearPluginConflict(ctx, cr)
		}

		// PluginPinConflict (C1): same detection-only treatment as above, but an
		// independent condition/event pair — see surfacePluginPinConflict.
		if report, pinErr := bundle.CheckPluginPins(resolvedBundle.RawPluginsYAML, cellInstalledSet(cr, coreSet)); pinErr == nil {
			if len(report.Conflicts) > 0 {
				r.surfacePluginPinConflict(ctx, cr, bundleIdent, pluginPinConflictMessage(report))
			} else {
				r.clearPluginPinConflict(ctx, cr, bundleIdent)
			}
		}

		desiredChecksum := sha256Hex([]byte(strings.Join(desiredLines, "\n")))
		pluginsCMName := controllerPrefix(cr) + "-plugins"
		bakedData, cmErr := r.client.GetConfigMap(ctx, pluginsCMName, cr.Namespace)
		bakedLines := strings.Split(bakedData["plugins.txt"], "\n")
		if len(bakedLines) == 1 && bakedLines[0] == "" {
			bakedLines = nil
		}
		if cmErr != nil || len(bakedLines) == 0 {
			logger.Debug("skipping PluginInstallRequired evaluation, no usable baked baseline",
				"cmErr", cmErr, "bakedLinesLen", len(bakedLines))
		} else {
			bakedChecksum := sha256Hex([]byte(strings.Join(bakedLines, "\n")))
			diff := pluginChangeDiff(desiredLines, bakedLines)
			// A provisioning pass of a cell writes the present list also while
			// its roll waits for an approval. Only the template checksum then
			// records that the roll still waits.
			if isCellController(cr) && desiredChecksum == bakedChecksum {
				if applied, err := r.client.GetStatefulSetPluginsChecksum(ctx, controllerPrefix(cr), cr.Namespace); err == nil && applied != "" && applied != desiredChecksum {
					bakedChecksum = applied
					diff = []string{"the plugin list changed"}
				}
			}
			automatic := policy.Mode == v1alpha1.ReconciliationModeAutomatic
			approved := desiredChecksum == cr.Status.ApprovedPluginRollChecksum

			switch {
			case desiredChecksum == bakedChecksum:
				// Provisioning writes the list before the pod rolls, and the
				// mite of the old pod can still be connected then. A recorded
				// difference therefore ends only when the new pod is ready.
				pluginsInstalled = !pluginInstallRequired(cr) || r.podWithPlugins(ctx, cr) != nil
				if pluginsInstalled {
					cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
						Type:   v1alpha1.ConditionPluginInstallRequired,
						Status: metav1.ConditionFalse,
						Reason: v1alpha1.ReasonPluginsInstalled,
					})
				}
				cr.Status.PendingPluginRoll = nil // drop any stale pending roll
				if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginRollPending); c != nil && c.Status == metav1.ConditionTrue {
					cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
						Type:   v1alpha1.ConditionPluginRollPending,
						Status: metav1.ConditionFalse,
						Reason: v1alpha1.ReasonPluginsInstalled,
					})
				}

			case hold.active():
				// The new pod would start with the JCasC and the RBAC of the
				// held bundle version too, so the roll waits for the gates.
				cause := hold.reason()
				if automatic || approved {
					endPendingPluginRoll(&cr.Status)
				} else {
					raisePendingPluginRoll(&cr.Status, desiredChecksum, diff)
					cause += "; the plugin roll also waits for an approval (the `plugin-roll` action)"
				}
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionPluginInstallRequired,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.ReasonPluginInstallRequired,
					Message: pluginInstallMessage(diff, cause),
				})
				markRolloutHold(&cr.Status, hold)

			case versionRefused(cr) && (automatic || approved):
				// Provisioning installs nothing for a refused version, so
				// the roll waits until the version is accepted.
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionPluginInstallRequired,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.ReasonPluginInstallRequired,
					Message: pluginInstallMessage(pluginChangeDiff(desiredLines, bakedLines), "held while the Jenkins version is refused"),
				})

			case automatic || approved:
				// A roll is warranted — hand off to handleProvisioning via a phase
				// transition. PluginInstallRequired stays True until the rolled pod
				// re-bakes a matching <controller>-plugins set.
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionPluginInstallRequired,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.ReasonPluginInstallRequired,
					Message: pluginInstallMessage(diff, ""),
				})
				now := metav1Now()
				cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
				cr.Status.ProvisioningStartedAt = &now
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:               v1alpha1.ConditionProvisioning,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: now,
					Reason:             "ProvisioningStarted",
					Message:            PluginRollStartedMessage,
				})
				// No gate holds this roll, and this return skips the clear below.
				clearRolloutHold(&cr.Status, hold)
				return nil // skip the rest of handleConnected this tick; next tick rolls

			default:
				// Manual, unapproved — stay Connected, surface an approvable pending roll.
				message := pluginInstallMessage(diff, "approve the pending plugin roll (the `plugin-roll` action) or set reconciliationPolicy.mode: automatic")
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionPluginInstallRequired,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.ReasonPluginInstallRequired,
					Message: message,
				})
				raisePendingPluginRoll(&cr.Status, desiredChecksum, diff)
			}
		}
	}

	// ---- Plugin inventory classification ----
	// Runs every tick in Connected phase. Reads the raw inventory from the
	// transport, classifies it against the declared set and bootstrap root,
	// projects the bounded summary onto status, and persists the full result
	// to the read model (invc/ KV key).
	r.classifyPluginInventory(ctx, cr, coreSet, desiredLines)

	// The draining tenants of this desired state. They are recorded only
	// when the push below delivers, together with its hash.
	var drainingTenants []string
	// The homes and the rehydration use the tenants that the items were built
	// from, so one push never names two tenant sets.
	var cellTenants []*v1alpha1.Tenant
	if resolvedBundle != nil {
		drainingTenants = resolvedBundle.CellDrainingTenants
		cellTenants = resolvedBundle.CellTenants
	}

	// Build desired state from the contrib the caller already read this
	// tick (design D2, D11).
	desired, desiredHash, err := func() (*mitev1.DesiredStateCommand, string, error) {
		_, span := tracer.Start(ctx, "desiredState.build")
		defer span.End()
		d, buildErr := r.buildDesiredStateCommand(cr, resolvedBundle, contrib)
		if buildErr != nil {
			return nil, "", buildErr
		}
		// tenant_homes is inside the composite hash, so it is stamped
		// before the hash is computed. A home change therefore pushes a
		// new desired state.
		r.attachTenantHomes(ctx, cr, cellTenants, d)
		h := computeDesiredStateHash(d)
		d.DesiredStateHash = h
		span.SetAttributes(attribute.String("hash", h))
		return d, h, nil
	}()
	if err != nil {
		return fmt.Errorf("build desired state: %w", err)
	}
	// The wave gate compares bundle versions, so only the bundle sections
	// decide. A refused rbac.yaml does not hold the bundle back. The mite
	// result does not cover the plugins, so the version counts as applied only
	// when a ready pod with its plugins gave the result. Until then the
	// previous version stays, and both gates still cover the plugin roll. The
	// plugin list leaves a conflicting pin out, so a conflict also stops it.
	contentApplied := bundleSectionsApplied(cr.Status.LastApplyResult) &&
		cr.Status.LastApplyResult.Hash == desiredHash
	if contentApplied && pluginsInstalled && pluginConflict == "" && cr.Status.AppliedBundleHash != targetBundleHash &&
		r.podAppliedVersion(ctx, cr) {
		cr.Status.AppliedBundleHash = targetBundleHash
		hold = rolloutHold{}
	}
	if !hold.active() {
		clearRolloutHold(&cr.Status, hold)
	}
	// holdsPush is false when the hold covers only the plugins. The mite then
	// runs the desired state of this tick, so a redelivery changes nothing. It
	// is also false for the first push after a reprovision request, while the
	// pod has the plugins of the version. Without that push, the new pod keeps
	// the items of the previous version until the hold ends.
	onRequest := pushOnRequest(cr, policy.Mode) && pluginsInstalled
	holdsPush := hold.active() && !contentApplied && !onRequest
	// The seed advances only on a mite verdict for this desired state, never
	// before the push. This runs before the convergence short-circuit, so a
	// verdict that arrives inside the drift window still moves the seed.
	r.advanceCascSeed(ctx, cr, resolvedBundle, desired, seedResult, logger)
	// The bundle can change again before the verdict of a push, and that
	// verdict then answers an earlier desired state. Only a pod start in manual
	// mode or during a rollout hold keeps the seed.
	if policy.Mode == v1alpha1.ReconciliationModeManual || hold.active() {
		r.updatePushedSeed(ctx, cr, nil)
	}

	// Set FirstConnectedAt on first handshake.
	now := metav1Now()
	if cr.Status.FirstConnectedAt == nil {
		cr.Status.FirstConnectedAt = &now
	}
	r.reconcileConnectedJenkinsBoot(ctx, cr)

	// A cell whose plugin is not known sends nothing while a Kubernetes Secret has
	// a declared id, for at most pluginUnknownLimit. The epoch of a new stream stays
	// unrecorded, so the pass that ends the wait sends the state.
	pluginLimit := false
	if r.cellHasDeclarations(cr, cellTenants) {
		// The assembly read the snapshot at its own time, and its answer decides.
		undecided := resolvedBundle.CellSameIDUndecided
		_, known := pluginReadsDeclarations(snapshot)
		pluginLimit = r.notePluginWait(cr, known && !undecided, undecided, r.pluginNow())
		if undecided && !pluginLimit {
			logger.Info("desired state held; the plugin of the cell did not ask its mite yet")
			return nil
		}
		if undecided {
			r.setReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedCellPluginUnknown, pluginUnknownMessage(cr))
		}
	} else {
		r.forgetPluginWait(key)
	}

	// Detect (re)connection via epoch change and force a push so the
	// mite always gets a fresh token. Also clear the cached token so it
	// is re-minted for the new process. The epoch is recorded only after
	// a delivered push: NATS keeps no copy of the command, so every tick
	// that delivers nothing must force the push again.
	connEpoch, reconnected := r.newMiteStream(cr)
	if reconnected {
		r.miteTokenMu.Lock()
		delete(r.miteTokens, key)
		r.miteTokenMu.Unlock()
	}
	forcePush := reconnected

	// Build-record rehydration (design D3/D4/D13, tasks 5.7/5.8/6.0a/6.1/
	// 6.3/6.4): attach a bundle for every not-yet-applied tenant, or hold
	// the in-flight one. A new mite process holds no command, so a
	// reconnect ends the hold first.
	if reconnected {
		r.dropRehydrationInFlight(key)
	}
	rehydrationPlan := r.attachCellRehydration(ctx, cr, cellTenants, desired, pluginPinned(coreSet, "artifact-manager-s3"), now.Time)

	// A reconnected mite gets the state it already had again, past the
	// pause, manual-mode, and wave gates. Those gates hold back a new
	// state, and this one was already delivered.
	redeliver := reconnected && cr.Status.DesiredStateHash == desiredHash
	// The home of a new cell pod holds no items, so the first push to that
	// pod passes the same gates with the present state.
	startPush := reconnected && cellStartPushDue(cr)
	if isCellController(cr) && cr.Status.DesiredStateHash == desiredHash {
		// The cell got this state, so there is nothing to hold, and the
		// drift window sends it again when its apply gives no result.
		holdsPush = false
	}

	configH := sha256Hex([]byte(desired.JcascYaml))
	rbacH := sha256Hex([]byte(desired.RbacYaml))
	itemsH := sha256Hex([]byte(desired.ItemsYaml))

	// Decide the pending restart of the delivered content. This runs
	// before every gate below, because each of them can return. A mode
	// other than manual pushes without approval. In manual mode, a change
	// that was taken back leaves the delivered content as the desired
	// content. An approval for that content is due only when its push
	// failed. The decision reads the stored apply result, because a tick
	// drains each command result only once.
	contentHash := computeDesiredContentHash(desired)
	if pluginLimit {
		dropStalePendingRestart(&cr.Status, contentHash)
	}
	switch {
	case policy.Mode != v1alpha1.ReconciliationModeManual,
		manualOperatorOwnedChange(&cr.Status, contentHash) != placementApproval:
		if cr.Status.PendingRestart != nil {
			cr.Status.PendingRestart = nil
			logger.Info("cleared a pending restart that needs no approval")
		}
	case cr.Status.DesiredContentHash == contentHash &&
		(cr.Status.PendingRestart != nil || !deliveredPushInFlight(&cr.Status)):
		raisePendingRestart(&cr.Status, now, desiredHash, contentHash,
			failedSections(cr.Status.LastApplyResult))
	}

	// A reprovision request that no push carried yet sends the delivered state
	// past the convergence window and past the gates below. Any waiting change
	// keeps the request, and the push that ends the wait carries it. The
	// delivered content waits too when its apply failed.
	requestDue := r.reprovisionDue(cr) && cr.Status.PendingRestart == nil
	forcePush = forcePush || requestDue
	redeliver = redeliver || (requestDue && cr.Status.DesiredStateHash == desiredHash)

	// Every Connected pass owes the next two steps, so they run before
	// every gate below. A recorded plugin roll failure costs one pod read
	// for each pass until the pod is ready. A pass with no recorded failure
	// reads no pod, because a connected mite proves a complete plugins-init.
	if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginRollFailed); c != nil && c.Status == metav1.ConditionTrue {
		r.checkPluginRollFailed(ctx, cr, resolvedBundle, logger)
	}
	// Reconcile removed the reprovision request before this pass, so a sleep
	// on this pass loses the request. A request that no push carried yet goes
	// out before the sleep.
	held := cr.Annotations[annotationForceReprovision] != "" || requestDue ||
		changeHoldsSleep(&cr.Status, policy.Mode, contentHash, pluginsInstalled)
	if err := r.hibernateWhenIdle(ctx, cr, held, now.Time); err != nil {
		return err
	}
	if cr.Status.Hibernated {
		return nil
	}

	// Convergence short-circuit: skip the push if the desired state is
	// unchanged AND we pushed recently (within the 5-min drift-correction
	// window). Also verify the mite's actual applied RBAC matches — if the
	// snapshot reports a different rbacHash the mite hasn't confirmed the
	// push and we must retry regardless of the operator-side hash tracking.
	// Always push on a reconnect (forcePush) so the fresh token reaches the mite.
	// A refused rbac.yaml never reaches the snapshot. A refusal verdict for
	// this desired state therefore counts as in sync, and the drift window
	// limits the retries of the refused document.
	rbacInSync := snapshot == nil || desired.RbacYaml == "" || snapshot.RbacHash == rbacH ||
		rbacRefusedFor(cr.Status.LastApplyResult, desiredHash)
	// Field 17 stays out of desiredHash, so an attached rehydration bundle
	// bypasses the short-circuit on its own. A tick that attaches no
	// bundle only sends the delivered state again, so it waits for the
	// drift window like any converged tick.
	if !forcePush && desired.Rehydration == nil &&
		cr.Status.DesiredStateHash == desiredHash &&
		rbacInSync &&
		cr.Status.LastDesiredPushAt != nil &&
		now.Sub(cr.Status.LastDesiredPushAt.Time) < 5*time.Minute {
		return nil
	}
	snapH := "nil"
	if snapshot != nil {
		snapH = snapshot.ActualStateHash
	}
	short := func(s string) string {
		if len(s) < 16 {
			return s
		}
		return s[:16]
	}
	logger.Debug("hash comparison", "snap", short(snapH), "des", short(desiredHash),
		"config", short(configH), "rbac", short(rbacH),
		"items", short(itemsH))

	// Rollout gates: rolloutHoldFor decided them before the plugin check, so
	// one answer covers the plugins and the push. They run before the
	// manual-mode check, because a pause applies in each mode.
	if holdsPush && !redeliver && !startPush {
		if reconnected {
			r.sendContentHeld(ctx, cr, policy, logger)
		}
		if hold.err != nil {
			r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedWaveGateCheckFailed, hold.err.Error())
			return hold.err
		}
		markRolloutHold(&cr.Status, hold)
		if hold.paused && cr.Status.DesiredStateHash == desiredHash {
			cr.Status.DesiredStateHash = "" // clear stale desired hash so manual mode re-flags on resume
			cr.Status.DesiredContentHash = ""
		}
		logger.Info("rollout held", "bundle", bundleIdent.Namespace+"/"+bundleIdent.Name, "cause", hold.reason())
		return nil
	}

	// Check reconciliation mode.
	if policy.Mode == v1alpha1.ReconciliationModeManual && !redeliver && !startPush {
		// An unchanged hash means that the mite holds this desired state.
		// The pending restart of a failed apply is decided above.
		if cr.Status.DesiredStateHash == desiredHash {
			// The rehydration bundle stays outside the full hash, so a
			// pending bundle arrives with an unchanged hash. It is
			// operator-owned build-record data and needs no approval. It
			// waits for an apply result of the delivered push, the same
			// rule as a placement-only change.
			if desired.Rehydration == nil ||
				manualOperatorOwnedChange(&cr.Status, contentHash) != placementPush {
				return nil
			}
			logger.Info("manual mode, pending rehydration bundle, pushing without approval")
		} else {
			switch manualOperatorOwnedChange(&cr.Status, contentHash) {
			case placementPush:
				// The content is the delivered and applied content, so the
				// push carries only placement data. It needs no approval.
				logger.Info("manual mode, placement-only change, pushing without approval")
			case placementHold:
				logger.Debug("manual mode, placement-only change waits for the delivered push to apply")
				return nil
			default:
				// Manual mode: set PendingRestart instead of auto-pushing.
				raisePendingRestart(&cr.Status, now, desiredHash, contentHash,
					computeChangedSections(snapshot, desired))
				logger.Info("manual mode, config drift detected, pending approval")
				if reconnected {
					r.sendContentHeld(ctx, cr, policy, logger)
				}
				return nil
			}
		}
	}

	// Automatic mode: push desired state to mite.
	// Populate policy fields: idle mode sets ApplyWhen; drain timeout is always set.
	// A manual-mode redelivery keeps the idle gating its approval carried.
	if policy.Mode == v1alpha1.ReconciliationModeIdle ||
		(redeliver && policy.Mode == v1alpha1.ReconciliationModeManual) {
		desired.ApplyWhen = idleApplyWhen(cr)
	}
	desired.MaxDeferSec = int64(policy.MaxDeferSeconds)
	desired.DrainTimeoutSec = int64(policy.DrainTimeoutSeconds)

	// Post-boot updates use the reload path (write-then-reload).
	desired.Reload = true

	// A push that goes out while a rehydration push is in flight carries
	// the held bundle. The mite keeps only the newest desired state, so a
	// push without the bundle can replace the held push before it starts.
	if rehydrationPlan != nil && rehydrationPlan.Held && desired.Rehydration == nil {
		desired.Rehydration = rehydrationPlan.Bundle
	}
	r.attachRepoGoneFolders(desired, cr.Namespace+"/"+cr.Name)

	// The hash and the push time are stamped only after a delivered push.
	// NATS keeps no copy of the command, so a stamp after a failed push
	// would let the convergence short-circuit skip the retry.
	sendErr := func() error {
		_, span := tracer.Start(ctx, "desiredState.push")
		defer span.End()
		span.SetAttributes(attribute.String("hash", desiredHash))
		return r.miteTransport.Send(ctx, cr.Namespace, cr.Name, &mitev1.OperatorMessage{
			Message: &mitev1.OperatorMessage_DesiredState{
				DesiredState: desired,
			},
		})
	}()
	switch {
	case errors.Is(sendErr, transport.ErrMiteUnreachable):
		// No gateway holds the mite stream. This is not a blocked
		// reconcile: nothing is stamped, so the next tick pushes again.
		logger.Info("desired state not delivered; no gateway holds the mite stream", "error", sendErr)
	case sendErr != nil:
		r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedDesiredStatePushFailed, sendErr.Error())
		return fmt.Errorf("send desired state: %w", sendErr)
	default:
		if startPush {
			r.recordCellStartPush(cr, policy.Mode, contentHash, holdsPush, hold)
			cr.Status.PendingRestart = nil
		}
		cr.Status.DesiredStateHash = desiredHash
		cr.Status.DesiredContentHash = computeDesiredContentHash(desired)
		recordCellDrainingTenants(&cr.Status, isCellController(cr), drainingTenants)
		cr.Status.LastDesiredPushAt = &now
		r.markRehydrationSent(cr, rehydrationPlan, desired, now.Time)
		r.updatePushedSeed(ctx, cr, desired)
		r.markReprovisionSent(cr)
		endReprovisionRequest(cr)
		if reconnected {
			r.miteTokenMu.Lock()
			r.lastMiteEpoch[key] = connEpoch
			r.miteTokenMu.Unlock()
			if isCellController(cr) && cr.Status.Cell != nil {
				cr.Status.Cell.PushedInstance = cr.Status.Cell.Instance
			}
		}
	}

	return nil
}

// newMiteStream reports whether the present stream of the mite got no desired
// state yet, and the epoch of that stream. Each stream is new again after a
// restart of the operator, because lastMiteEpoch is in memory only.
func (r *Reconciler) newMiteStream(cr *v1alpha1.Controller) (epoch int64, isNew bool) {
	epoch, ok := r.miteTransport.ConnEpoch(cr.Namespace, cr.Name)
	if !ok {
		return 0, false
	}
	// miteTokenMu also guards lastMiteEpoch, because reconciles of different
	// controllers run at once.
	r.miteTokenMu.Lock()
	defer r.miteTokenMu.Unlock()
	return epoch, epoch != r.lastMiteEpoch[cr.Namespace+"/"+cr.Name]
}

// sendContentHeld tells a new mite stream that no desired state follows for
// now, so the mite starts builds on the items that its Jenkins home holds. A
// gate can hold a change, or the operator cannot read the content. Each
// Connected return without a push to a new stream must call it.
//
// A cell gets no notice, because its home is temporary and holds no items
// after a pod replace. A controller with no delivered state has no earlier
// content.
//
// The caller records no delivered epoch, so each tick sends the notice again
// until a full push goes out. A lost notice thus needs no state, and a change
// that is taken back still gets its redelivery.
func (r *Reconciler) sendContentHeld(ctx context.Context, cr *v1alpha1.Controller,
	policy v1alpha1.ReconciliationPolicy, logger *slog.Logger) {
	if isCellController(cr) || cr.Status.LastDesiredPushAt == nil {
		return
	}
	err := r.miteTransport.Send(ctx, cr.Namespace, cr.Name, &mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_ContentHeld{
			ContentHeld: &mitev1.ContentHeld{DrainTimeoutSec: int64(policy.DrainTimeoutSeconds)},
		},
	})
	if err != nil {
		logger.Info("content-held notice not delivered; the next tick sends it again", "error", err)
	}
}

// hibernateWhenIdle parks an idle controller whose hibernation is on. held
// keeps the controller awake and still records its last activity. A cell
// keeps nothing on disk, so it never parks: it accepts
// spec.hibernation.enabled and records a warning for every placed tenant.
func (r *Reconciler) hibernateWhenIdle(ctx context.Context, cr *v1alpha1.Controller, held bool, now time.Time) error {
	if cr.Spec.Hibernation == nil || !cr.Spec.Hibernation.Enabled {
		return nil
	}
	if isCellController(cr) {
		r.recordCellHibernationIgnored(cr)
		return nil
	}
	return r.evaluateHibernationPolicy(ctx, cr, held, now)
}

// wakeKeepsJenkinsImage reports whether a wake starts the Jenkins image that
// the StatefulSet of cr was built with. Provisioning does not ask
// versionRollGate, so a wake installs an upgrade that the gate holds back. A
// failed read proves nothing and answers false.
func (r *Reconciler) wakeKeepsJenkinsImage(ctx context.Context, cr *v1alpha1.Controller) bool {
	computed, live, err := r.client.GetStatefulSetImages(ctx, controllerPrefix(cr), cr.Namespace)
	var desired string
	if err == nil {
		desired, err = r.effectiveDesiredJenkinsImage(ctx, cr)
	}
	if err != nil {
		r.Logger.Warn("automatic hibernation held: jenkins image not comparable",
			"controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	return live == nil || appliedJenkinsImage(computed, live) == desired
}

// evaluateHibernationPolicy runs the ordinary (non-cell) auto-hibernate
// gates and, when they pass and no change is held, parks the controller.
func (r *Reconciler) evaluateHibernationPolicy(ctx context.Context, cr *v1alpha1.Controller, held bool, now time.Time) error {
	{
		gauges, receivedAt, ok := r.miteTransport.IdleGauges(cr.Namespace, cr.Name)
		if ok {
			shouldHib, lastActivity := shouldHibernate(cr, gauges, receivedAt, now)

			// Keep status.lastActivityAt current every tick (rate-limited to >60s
			// advances to avoid needless status churn), regardless of whether we
			// hibernate — the UI/troubleshooting reads it. The end-of-reconcile
			// PatchControllerStatus in operator.go persists it.
			if !lastActivity.IsZero() &&
				(cr.Status.LastActivityAt == nil || lastActivity.Sub(cr.Status.LastActivityAt.Time) > 60*time.Second) {
				cr.Status.LastActivityAt = &metav1.Time{Time: lastActivity}
			}

			if shouldHib && !held && r.wakeKeepsJenkinsImage(ctx, cr) {
				// Persist status.hibernated conditionally on the tick's read,
				// then wake the follow-up reconcile so it observes the flag
				// and scales the StatefulSet down. Persist FIRST:
				// enqueueReconcile is a non-blocking send drained after this
				// reconcile returns, so waking first could let the follow-up
				// read a stale false and skip the scale-down.
				changed, terr := r.setTickHibernated(ctx, cr, true)
				if terr != nil {
					// A conflict cancelled the tick: a newer write, such as
					// a wake by the new shard owner, supersedes this
					// decision. Reconcile requeues without an error.
					if ctx.Err() != nil {
						return context.Cause(ctx)
					}
					r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedHibernateTransitionFailed, terr.Error())
					return fmt.Errorf("hibernate setHibernated: %w", terr)
				}
				if changed {
					if r.Logger != nil {
						r.Logger.Info("hibernating idle controller", "controller", cr.Name, "namespace", cr.Namespace, "lastActivityAt", lastActivity)
					}

					// Set HibernationCronTriggersSkipped when timer triggers exist.
					if gauges.TimerTriggerJobs > 0 {
						cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
							Type:    v1alpha1.ConditionHibernationCronTriggersSkipped,
							Status:  metav1.ConditionTrue,
							Reason:  v1alpha1.ReasonCronTriggersSkipped,
							Message: fmt.Sprintf("hibernation skipped %d TimerTrigger job(s)", gauges.TimerTriggerJobs),
						})
					}
				}
				r.wakeController(cr.Namespace + "/" + cr.Name)
			}
		}
	}

	return nil
}

func (r *Reconciler) checkPluginRollFailed(ctx context.Context, cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle, logger *slog.Logger) {
	pre := controllerPrefix(cr)
	appliedChecksum, err := r.client.GetStatefulSetPluginsChecksum(ctx, pre, cr.Namespace)
	if err != nil {
		return
	}
	// Resolve bundle if not provided (e.g. called from handleRunning).
	if resolved == nil {
		var resolveErr error
		resolved, _, _, _, resolveErr = r.resolveBundleForController(ctx, cr)
		if resolveErr != nil {
			// Only the read of the artifact Secret, of the version profile,
			// of the provisioning defaults, of a Tenant, or of a
			// credential Secret of the cell failed, or the bundle is
			// between the two writes of a version. A verdict computed
			// without the bundle's own plugin pins would be wrong, so the
			// check gives no verdict and waits for the next tick instead of
			// clearing or flagging PluginRollFailed on an incomplete plugin
			// set.
			if errors.Is(resolveErr, errArtifactSecretRead) || errors.Is(resolveErr, errProfileRead) ||
				errors.Is(resolveErr, errDefaultsRead) || errors.Is(resolveErr, errTenantRead) ||
				errors.Is(resolveErr, errCredentialRead) || errors.Is(resolveErr, errBundleVersionSplit) {
				return
			}
			resolved = nil
		}
	}
	coreSet, err := r.coreSetForCr(ctx, cr, logger)
	if err != nil {
		return
	}
	lines := managedPluginLines(cr, resolved, coreSet)
	desiredChecksum := sha256Hex([]byte(strings.Join(lines, "\n")))

	// No roll annotation means never provisioned — nothing to check.
	if appliedChecksum == "" {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionPluginRollFailed,
			Status: metav1.ConditionFalse,
			Reason: "RollComplete",
		})
		return
	}

	// A roll is in flight or recently completed — inspect the pod.
	pod, err := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	if err != nil {
		logger.Warn("failed to get controller pod for roll-failed check", "error", err)
		return
	}
	// The termination record of plugins-init outlives the roll, so the
	// download report runs before the early return for a completed roll.
	if pod != nil {
		cr.Status.Conditions = applyPluginInitUCReport(cr.Status.Conditions, pluginInitUCReport(pod))
	}

	// If no pod OR the pod is Ready and checksums match, the roll completed.
	if pod == nil || (appliedChecksum == desiredChecksum && isPodReady(pod)) {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionPluginRollFailed,
			Status: metav1.ConditionFalse,
			Reason: "RollComplete",
		})
		return
	}

	if reason, failed := pluginInitFailureMessage(pod); failed {
		msg := "plugin roll failed"
		if reason != "" {
			msg = reason
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionPluginRollFailed,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonPluginRollFailed,
			Message: msg,
		})
	}
}

func (r *Reconciler) applyProvisioningPluginInitFailure(cr *v1alpha1.Controller, pod *corev1.Pod) {
	cr.Status.Conditions = applyPluginInitUCReport(cr.Status.Conditions, pluginInitUCReport(pod))
	if reason, failed := pluginInitFailureMessage(pod); failed {
		msg := "plugins-init failed during provisioning"
		if reason != "" {
			msg = reason
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionPluginRollFailed,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonPluginRollFailed,
			Message: msg,
		})
		return
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionPluginRollFailed,
		Status: metav1.ConditionFalse,
		Reason: "PluginInitPending",
	})
}

func pluginInitFailureMessage(pod *corev1.Pod) (string, bool) {
	for _, s := range pod.Status.InitContainerStatuses {
		if s.Name != "plugins-init" {
			continue
		}
		if t := s.State.Terminated; t != nil && t.ExitCode != 0 {
			if text, ok := describePluginInitMarker(t.Message); ok {
				return text, true
			}
			reason := t.Message
			if reason == "" {
				reason = t.Reason
			}
			return reason, true
		}
		// An init container restarts in place after a failure, so its current
		// state is Running or Waiting and the failure sits only in
		// LastTerminationState.
		// A terminated container never reads this history, so a recovered
		// plugins-init clears the condition.
		if t := s.LastTerminationState.Terminated; s.State.Terminated == nil && s.RestartCount > 0 && t != nil && t.ExitCode != 0 {
			reason := t.Message
			if text, ok := describePluginInitMarker(t.Message); ok {
				reason = text
			} else if reason == "" {
				reason = t.Reason
			}
			return fmt.Sprintf("plugins-init exited with code %d (%d restarts): %s", t.ExitCode, s.RestartCount, reason), true
		}
		if w := s.State.Waiting; w != nil {
			switch w.Reason {
			case "CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull":
				if w.Message == "" {
					return w.Reason, true
				}
				return w.Reason + ": " + w.Message, true
			}
		}
		break
	}
	return "", false
}

// jenkinsBootFailureMessage reports whether the Jenkins main container is
// failing to boot. Init-container failures are pluginInitFailureMessage's
// domain; this looks only at the container Jenkins runs in.
func jenkinsBootFailureMessage(pod *corev1.Pod) (string, bool) {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name != overlay.JenkinsContainerName {
			continue
		}
		if w := s.State.Waiting; w != nil {
			switch w.Reason {
			case "ImagePullBackOff", "ErrImagePull":
				if w.Message == "" {
					return w.Reason, true
				}
				return w.Reason + ": " + w.Message, true
			case "CrashLoopBackOff":
				detail := w.Reason
				if w.Message != "" {
					detail += ": " + w.Message
				}
				if t := s.LastTerminationState.Terminated; t != nil {
					return fmt.Sprintf("jenkins container exited with code %d (%d restarts): %s", t.ExitCode, s.RestartCount, detail), true
				}
				return detail, true
			}
		}
		// LastTerminationState survives for the life of the pod, so it is
		// history, not a verdict: ungated it would re-flag a container that
		// crashed once and then stabilized, and no recovery could ever clear
		// the condition. A Ready Jenkins is never a boot
		// failure whatever its history; one that is restarting and not yet
		// Ready still reports the exit that put it there.
		if t := s.LastTerminationState.Terminated; t != nil && t.ExitCode != 0 && s.RestartCount > 0 && !s.Ready {
			reason := t.Message
			if reason == "" {
				reason = t.Reason
			}
			return fmt.Sprintf("jenkins container exited with code %d (%d restarts): %s", t.ExitCode, s.RestartCount, reason), true
		}
		break
	}
	return "", false
}

// reconcileJenkinsBootFailure mirrors applyProvisioningPluginInitFailure
// for the Jenkins container. It runs in Provisioning and Running so a
// crash-loop after a plugin/CASC roll is surfaced the same way as at first boot.
// miteJenkinsHealthy is the one MiteStatus.JenkinsHealth value that vouches for
// the Jenkins process. Every other value ("unhealthy", "unreachable",
// "unknown", "") withholds that verdict rather than contradicting it.
const miteJenkinsHealthy = "healthy"

// reconcileConnectedJenkinsBoot decides JenkinsBootFailed for a Connected
// controller. A connected mite is NOT proof that Jenkins booted: the mite is a
// sibling container, so it holds its stream while kubelet restarts only the
// crash-looping Jenkins container next to it. The mite's own health verdict is
// the proof, and it already rides the heartbeat, so the pod is fetched solely
// when that verdict is missing or negative — a pod GET on every Connected tick
// is the fleet-wide cost this gate exists to avoid.
//
// That verdict is a cache, not a live read: it is copied from the last snapshot
// that carried one, so it lags the probe interval and survives untouched across
// ticks where the mite reports no snapshot at all. Hence the asymmetry — a
// cached "healthy" may KEEP the condition False, but it may never CLEAR a True.
// Retiring a recorded boot failure costs one pod GET, on the few controllers
// that carry one.
func (r *Reconciler) reconcileConnectedJenkinsBoot(ctx context.Context, cr *v1alpha1.Controller) {
	failed := findCondition(cr.Status.Conditions, v1alpha1.ConditionJenkinsBootFailed)
	alreadyFailed := failed != nil && failed.Status == metav1.ConditionTrue
	if !alreadyFailed && cr.Status.MiteStatus != nil && cr.Status.MiteStatus.JenkinsHealth == miteJenkinsHealthy {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionJenkinsBootFailed,
			Status: metav1.ConditionFalse,
			Reason: "Booted",
		})
		return
	}
	r.reconcileJenkinsBootFailure(ctx, cr)
}

func (r *Reconciler) reconcileJenkinsBootFailure(ctx context.Context, cr *v1alpha1.Controller) {
	pod, err := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	if err != nil || pod == nil {
		return
	}
	r.applyJenkinsBootFailure(ctx, cr, pod)
}

// applyJenkinsBootFailure sets JenkinsBootFailed from a pod already read.
func (r *Reconciler) applyJenkinsBootFailure(ctx context.Context, cr *v1alpha1.Controller, pod *corev1.Pod) {
	if state, failed := jenkinsBootFailureMessage(pod); failed {
		// The first line is the failure line of the last boot, when the log
		// holds one. The second line is the container state.
		msg := state
		if cause := r.jenkinsBootCauseFor(ctx, cr, pod); cause != "" {
			msg = cause + "\n" + state
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionJenkinsBootFailed,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonJenkinsBootFailed,
			Message: msg,
		})
		r.replaceStaleBootFailedPod(ctx, cr, pod)
		return
	}
	r.forgetBootCause(cr.Namespace + "/" + cr.Name)
	// Not failing is two different states, and the reason has to say which:
	// a Ready container has booted, an unready one has not booted yet. Without
	// the split a recovered controller reads "BootPending" until some later
	// tick happens to take the mite-vouched path.
	reason := "BootPending"
	if jenkinsContainerReady(pod) {
		reason = "Booted"
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionJenkinsBootFailed,
		Status: metav1.ConditionFalse,
		Reason: reason,
	})
}

// replaceStaleBootFailedPod deletes a boot-failed pod that runs an older
// StatefulSet revision than status.updateRevision. Under OrderedReady the
// StatefulSet controller waits for the pod to become Ready before it rolls
// it. A crash-looping pod therefore blocks its own replacement. The
// StatefulSet recreates the deleted pod at the update revision. A pod that
// already runs the update revision is kept, which prevents a delete loop
// when the new revision also fails to boot. A terminating pod is kept so
// the delete and its event fire once. OnDelete and partitioned strategies
// hand pod recycling to the user, so the helper does nothing for them.
func (r *Reconciler) replaceStaleBootFailedPod(ctx context.Context, cr *v1alpha1.Controller, pod *corev1.Pod) {
	if pod.DeletionTimestamp != nil {
		return
	}
	podRevision := pod.Labels[appsv1.StatefulSetRevisionLabel]
	if podRevision == "" {
		return
	}
	rollout, err := r.client.GetStatefulSetRollout(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		r.Logger.Warn("read statefulset rollout failed", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return
	}
	if !rollout.RollingUpdate || rollout.UpdateRevision == "" || rollout.UpdateRevision == podRevision {
		return
	}
	deleted, err := r.deleteControllerPodAs(ctx, cr, pod.Name, pod.UID, 0)
	if err != nil {
		r.Logger.Warn("delete stale boot-failed pod failed", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return
	}
	if !deleted {
		r.Logger.Info("stale boot-failed pod delete skipped: the pod is gone or another pod holds its name",
			"controller", cr.Namespace+"/"+cr.Name, "uid", pod.UID)
		return
	}
	r.Logger.Info("deleted boot-failed pod that lags the statefulset revision",
		"controller", cr.Namespace+"/"+cr.Name, "uid", pod.UID, "podRevision", podRevision, "updateRevision", rollout.UpdateRevision)
	r.emitPodDeletedEvent(podReplacedEventType, cr,
		"deleted the boot-failed pod so the StatefulSet can roll the new revision",
		v1alpha1.ReasonJenkinsBootFailed, string(pod.UID))
}

// deleteControllerPodAs deletes the Jenkins pod of cr that uid names, under a
// UID precondition, and reports whether the API server accepted the delete.
// A pod that is gone, or a new pod under the same name, answers false: the
// caller then writes no pod delete row, because a row names the UID of a pod
// that the operator removed. An empty podName takes PodName(cr, 0).
//
// An empty uid means that no read named the pod. The delete then goes by
// name with no precondition, as DeleteControllerPod does, and answers true.
// The caller's row then names no pod, so the record store gives it to no run.
func (r *Reconciler) deleteControllerPodAs(ctx context.Context, cr *v1alpha1.Controller, podName string, uid types.UID,
	graceSeconds int64) (bool, error) {
	if uid == "" {
		return true, r.client.DeleteControllerPod(ctx, cr.Namespace, cr.Name)
	}
	if podName == "" {
		podName = PodName(cr, 0)
	}
	return r.client.DeleteControllerPodUID(ctx, cr.Namespace, podName, uid, graceSeconds)
}

// jenkinsContainerReady reports the Jenkins container's own readiness, which is
// narrower than isPodReady: the pod's Ready condition also folds in the mite
// sidecar, so it can be false while Jenkins itself is serving.
func jenkinsContainerReady(pod *corev1.Pod) bool {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == overlay.JenkinsContainerName {
			return s.Ready
		}
	}
	return false
}

func isPodReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// connectsInSamePass reports whether a pass that moved the phase from
// Running to Connected runs the Connected handler too. A failed runner
// contribution read waits for the next pass. An armed force-reprovision
// annotation also waits, because only a pass that starts in Connected consumes
// it.
func (r *Reconciler) connectsInSamePass(cr *v1alpha1.Controller, contribErr error) bool {
	return cr.Status.Phase == v1alpha1.ControllerPhaseConnected &&
		contribErr == nil &&
		cr.Annotations[annotationForceReprovision] == ""
}

// runConnectedAfterRunning runs the Connected-only roll checks and then
// handleConnected, so the first desired-state push follows a mite connect
// in the same pass. A failed reconcile writes no status, so on an error
// this writes the status first. Otherwise the Connected phase is lost and
// the Running timeout guard can fail a connected controller.
func (r *Reconciler) runConnectedAfterRunning(ctx context.Context, cr *v1alpha1.Controller, contrib runners.RunnerContribution) error {
	if !versionRefused(cr) &&
		(r.reconcileHeadlessRoll(ctx, cr) || r.reconcileArtifactSecretRoll(ctx, cr) || r.reconcileJenkinsUpstreamRoll(ctx, cr)) {
		return nil
	}
	err := r.handleConnected(ctx, cr, contrib)
	if err != nil && ctx.Err() == nil {
		r.persistStatusDiagnostics(ctx, cr)
	}
	return err
}

// restartScaledDownController moves a Running controller back to Pending
// when its pod is absent and its StatefulSet holds 0 replicas, while neither
// spec.powerState Stopped nor status.hibernated asks for 0. A power-on that
// lands between the scale-down fence and the end write of a tick leaves this
// state, and only handleProvisioning scales a StatefulSet up. The
// StatefulSet read runs only when the pod is absent, so a pod that boots
// costs no extra read.
func (r *Reconciler) restartScaledDownController(ctx context.Context, cr *v1alpha1.Controller, pod *corev1.Pod, podErr error) {
	if podErr != nil || pod != nil || cr.Status.Hibernated || cr.Spec.PowerState == "Stopped" {
		return
	}
	rollout, err := r.client.GetStatefulSetRollout(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		r.Logger.Warn("read statefulset replicas of a disconnected controller",
			"controller", cr.Namespace+"/"+cr.Name, "error", err)
		return
	}
	if !rollout.ScaledToZero {
		return
	}
	r.Logger.Warn("statefulset has 0 replicas while the controller is not stopped or hibernated; provisioning again",
		"controller", cr.Namespace+"/"+cr.Name)
	cr.Status.Phase = v1alpha1.ControllerPhasePending
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  "ScaledDownWhileAwake",
		Message: "the StatefulSet has 0 replicas while the controller is not stopped or hibernated; provisioning again",
	})
}

func (r *Reconciler) handleRunning(ctx context.Context, cr *v1alpha1.Controller) error {
	tracer := otel.Tracer("varroa-operator")
	_, span := tracer.Start(ctx, "reconcile.handleRunning")
	defer span.End()

	// Refresh the bootstrap token BEFORE the timeout guard: the mite may be
	// failing to register precisely because its 15-minute token expired while
	// the pod was still in init (long plugin pulls routinely outlive it), and
	// a tick that fails the controller without reminting leaves even the
	// mite's post-Failed retries presenting a dead token. A connected mite
	// never reads this token, so the refresh is always safe; a still-valid
	// token is never rotated. Warn-only on failure — the next tick retries.
	if _, connectedNow, _ := r.readPresence(cr.Namespace, cr.Name); !connectedNow {
		if err := r.ensureBootstrapToken(ctx, cr, controllerPrefix(cr)); err != nil {
			r.Logger.Warn("bootstrap token remint failed",
				"controller", cr.Namespace+"/"+cr.Name, "error", err)
		}
	}

	// A controller that reached Running and then crash-loops must be flagged
	// too, not only one that never booted. One pod read also serves the
	// timeout budget below.
	pod, podErr := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	if podErr == nil && pod != nil {
		r.applyJenkinsBootFailure(ctx, cr, pod)
	}

	// Same timeout guard as handleProvisioning — use ProvisioningStartedAt
	// so an operator restart doesn't immediately fail long-lived controllers.
	// A stream lost after the last provisioning run is not a connect timeout:
	// ProvisioningStartedAt predates the loss, so the guard skips it.
	// The verdict applies the image-pull and plugin-download credits of the pod read above.
	// The guard reads ProvisioningDefaults on each tick, so a changed budget applies at once.
	if started := cr.Status.ProvisioningStartedAt; started != nil && !streamLostSince(cr, started.Time) {
		limits, limitsErr := r.currentProvisioningLimits(ctx)
		if limitsErr != nil {
			// The default budget can be shorter than the configured one, so a
			// failed read skips the verdict for this tick.
			r.Logger.Error("skip mite connect timeout: provisioning defaults read failed",
				"controller", cr.Namespace+"/"+cr.Name, "error", limitsErr)
		} else if time.Since(started.Time) > limits.Base {
			// A failed read skips the verdict for this tick, so no credit is lost.
			if podErr != nil && r.Logger != nil {
				r.Logger.Warn("skip mite connect timeout: pod read failed",
					"controller", cr.Namespace+"/"+cr.Name, "error", podErr)
			}
			if podErr == nil && r.provisioningBudgetFor(ctx, cr, pod, limits, time.Now()).exceeded() {
				cr.Status.Phase = v1alpha1.ControllerPhaseFailed
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type:    v1alpha1.ConditionFailed,
					Status:  metav1.ConditionTrue,
					Reason:  "ProvisioningTimeout",
					Message: "timed out waiting for mite connection",
				})

				r.markReconcileBlocked(ctx, cr, v1alpha1.ReasonReconcileBlockedMiteConnectTimeout, "timed out waiting for mite connection")
				return fmt.Errorf("provisioning timed out waiting for mite connection")
			}
		}
	}

	// Check if the mite sidecar has connected. Before that, check for
	// failed plugin roll (pod stuck in init).
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	r.reconcileFleetPodLabel(ctx, cr)
	r.checkPluginRollFailed(ctx, cr, nil, logger)

	info, connected, _ := r.readPresence(cr.Namespace, cr.Name)
	// handleConnected treats a stale heartbeat as a lost stream. The same rule
	// applies here, or the two handlers flap the phase on one presence record.
	connected = connected && !heartbeatStale(info.LastHeartbeat)
	version, lastHeartbeat, certExpiry := info.Version, info.LastHeartbeat, info.CertExpiry
	if !connected {
		// A disconnected mite never moves a Running controller back to
		// Pending. Reprovisioning an unchanged pod does not reconnect it.
		// reconcileMiteTransportEnvRoll rolls the pod when its transport env
		// is stale, and provisioningTimeout fails a pod that never connects.
		// The one exception is a StatefulSet at 0 replicas.
		r.restartScaledDownController(ctx, cr, pod, podErr)
		return nil
	}
	r.resetPresenceMisses(cr.Namespace + "/" + cr.Name)

	// Mite is connected — transition to Connected and populate MiteStatus.
	cr.Status.Phase = v1alpha1.ControllerPhaseConnected
	cr.Status.MiteStatus = &v1alpha1.MiteStatus{
		Connected:  true,
		Version:    version,
		LastSeen:   &metav1.Time{Time: lastHeartbeat},
		CertExpiry: &metav1.Time{Time: certExpiry},
	}
	snapshot := r.miteTransport.Snapshot(cr.Namespace, cr.Name)
	if snapshot != nil {
		cr.Status.MiteStatus.JenkinsVersion = snapshot.JenkinsVersion
		cr.Status.MiteStatus.JenkinsHealth = snapshot.JenkinsHealth
		cr.Status.MiteStatus.LastHealthCheck = &metav1.Time{Time: lastHeartbeat}
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  "MiteConnected",
		Message: "mite sidecar connected and streaming",
	})
	// MiteConnected exists only after a loss, so a first connect writes none.
	if existing := findCondition(cr.Status.Conditions, v1alpha1.ConditionMiteConnected); existing != nil {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionMiteConnected,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonStreamRestored,
			Message: fmt.Sprintf("mite %s/%s reconnected", cr.Namespace, cr.Name),
		})
	}
	return nil
}

// markStreamLost moves a Connected controller whose mite stream stays lost to
// Running. The pod is unchanged, so the controller must not reprovision.
// lastHeartbeat is the transport's last heartbeat; a zero value falls back to
// status.miteStatus.lastSeen. cause names the miss, and the MiteConnected
// message carries it.
func markStreamLost(cr *v1alpha1.Controller, key string, lastHeartbeat time.Time, cause string) {
	if lastHeartbeat.IsZero() && cr.Status.MiteStatus != nil && cr.Status.MiteStatus.LastSeen != nil {
		lastHeartbeat = cr.Status.MiteStatus.LastSeen.Time
	}
	last := "never"
	if !lastHeartbeat.IsZero() {
		last = lastHeartbeat.UTC().Format(time.RFC3339)
	}
	cr.Status.Phase = v1alpha1.ControllerPhaseRunning
	clearMiteConnection(cr)
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  "MiteDisconnected",
		Message: "mite sidecar disconnected",
	})
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionMiteConnected,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.ReasonStreamLost,
		Message: fmt.Sprintf("mite %s command stream lost: %s; last heartbeat %s", key, cause, last),
	})
}

// heartbeatStale reports whether a transport heartbeat is older than
// staleMiteThreshold. deriveMiteHealth applies the same rule.
func heartbeatStale(lastHeartbeat time.Time) bool {
	return time.Since(lastHeartbeat) > staleMiteThreshold
}

// streamLostSince reports whether the mite stream is lost and the loss
// happened after t.
func streamLostSince(cr *v1alpha1.Controller, t time.Time) bool {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionMiteConnected)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonStreamLost &&
		c.LastTransitionTime.After(t)
}

// isStreamLost reports whether the controller carries MiteConnected=False
// with reason StreamLost.
func isStreamLost(cr *v1alpha1.Controller) bool {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionMiteConnected)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonStreamLost
}

// reconcileMiteTransportEnvRoll rolls the pod of a controller that lost its
// mite stream only when a reprovision changes the pod. It compares the
// StatefulSet template's mite VARROA_CA_PEM and VARROA_ENDPOINT with the
// operator's values, and rolls when either differs or the StatefulSet is gone.
// A new CA after a control-plane reinstall is the case this catches. An
// OnDelete or partitioned overlay keeps the old pod, as for every template
// roll. Returns true when it moved the phase to Provisioning; the caller then
// skips the phase dispatch this tick.
func (r *Reconciler) reconcileMiteTransportEnvRoll(ctx context.Context, cr *v1alpha1.Controller) bool {
	if cr.Status.Phase != v1alpha1.ControllerPhaseRunning || !isStreamLost(cr) {
		return false
	}
	info, present, readErr := r.readPresence(cr.Namespace, cr.Name)
	if readErr != nil {
		// A failed read says nothing about the mite, so it must not drive a roll.
		r.Logger.Warn("mite transport env roll evaluation skipped: presence read failed",
			"controller", cr.Namespace+"/"+cr.Name, "error", readErr)
		return false
	}
	if present && !heartbeatStale(info.LastHeartbeat) {
		return false
	}
	env, found, err := r.client.GetStatefulSetContainerEnv(ctx, controllerPrefix(cr), cr.Namespace, overlay.MiteContainerName)
	if err != nil {
		r.Logger.Warn("mite transport env roll evaluation skipped", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	var deltas []string
	switch {
	case !found:
		deltas = append(deltas, "StatefulSet or mite container missing")
	default:
		if env["VARROA_CA_PEM"] != r.caPEM {
			deltas = append(deltas, "VARROA_CA_PEM changed")
		}
		if env["VARROA_ENDPOINT"] != r.varroaEndpoint {
			deltas = append(deltas, fmt.Sprintf("VARROA_ENDPOINT %q -> %q", env["VARROA_ENDPOINT"], r.varroaEndpoint))
		}
	}
	if len(deltas) == 0 {
		return false
	}
	now := metav1Now()
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
		Message:            "re-provisioning to apply mite transport change: " + strings.Join(deltas, "; "),
	})
	return true
}

func (r *Reconciler) handleFailed(_ context.Context, cr *v1alpha1.Controller) {
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	// Reset to Pending to retry provisioning. The mite may have reconnected
	// through a different gateway, or the operator may have restarted.
	cr.Status.Phase = v1alpha1.ControllerPhasePending
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionFailed,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1Now(),
		Reason:             "Retrying",
		Message:            "retrying provisioning after failure",
	})
	logger.Info("retrying provisioning after failed phase")
}

// Finalize cleans up resources when a Controller is deleted.
func (r *Reconciler) Finalize(ctx context.Context, cr *v1alpha1.Controller) error {
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	logger.Info("finalizing controller")

	// Delete JenkinsRoleBindings owned by this controller.
	if err := r.deleteControllerBindings(ctx, cr); err != nil {
		logger.Warn("failed to delete controller bindings", "error", err)
	}

	pre := controllerPrefix(cr)

	// Delete StatefulSet
	if err := r.client.DeleteResource(ctx, "StatefulSet", pre, cr.Namespace); err != nil {
		return err
	}
	// Delete the init, plugins, and casc ConfigMaps.
	for _, name := range []string{pre + "-init", pre + "-plugins", cascConfigMapName(pre)} {
		_ = r.client.DeleteResource(ctx, "ConfigMap", name, cr.Namespace)
	}
	// Delete bootstrap Secret
	_ = r.client.DeleteSecret(ctx, pre+"-bootstrap", cr.Namespace)
	// Delete Service
	r.deleteWakeSlice(ctx, cr, logger)
	_ = r.client.DeleteResource(ctx, "Service", pre+"-svc", cr.Namespace)
	// Delete the PVC (StatefulSet volumeClaimTemplates are not auto-deleted).
	// A cell has none — NotFound tolerates that.
	_ = r.client.DeleteResource(ctx, "PersistentVolumeClaim", "jenkins-home-"+pre+"-0", cr.Namespace)
	// Delete Ingress
	_ = r.client.DeleteResource(ctx, "Ingress", IngressName(cr), cr.Namespace)
	// Delete the cell NetworkPolicy. It has no owner reference, so it never
	// self-cleans; a non-cell controller never had one — NotFound tolerates
	// that.
	_ = r.client.DeleteCellNetworkPolicy(ctx, pre+"-cell", cr.Namespace)
	// Delete the agent RoleBinding, Role, and ServiceAccount. Provisioning
	// creates all three under this same name; a controller that never left
	// Pending has none, and NotFound tolerates that. Any other error keeps
	// the finalizer so the next pass retries instead of leaking the objects.
	agentName := pre + "-agent"
	for _, kind := range []string{"RoleBinding", "Role", "ServiceAccount"} {
		if err := r.client.DeleteResource(ctx, kind, agentName, cr.Namespace); err != nil {
			return fmt.Errorf("delete agent %s %q: %w", kind, agentName, err)
		}
	}
	// The bundle is last, so a failed read of its users never holds the delete
	// of the workload.
	if err := r.deleteInlineBundle(ctx, cr); err != nil {
		return fmt.Errorf("delete inline bundle: %w", err)
	}
	return nil
}

func containsString(slice []string, s string) bool {
	for _, item := range slice {
		if item == s {
			return true
		}
	}
	return false
}

func removeString(slice []string, s string) []string {
	var result []string
	for _, item := range slice {
		if item != s {
			result = append(result, item)
		}
	}
	return result
}

// overlayActiveCondition builds the OverlayActive condition for a Controller
// based on whether spec.resourceOverlay has any sub-field set.
func overlayActiveCondition(cr *v1alpha1.Controller) v1alpha1.ControllerCondition {
	ro := cr.Spec.ResourceOverlay
	var set []string
	if ro != nil {
		if ro.StatefulSet != "" {
			set = append(set, "statefulSet")
		}
		if ro.Service != "" {
			set = append(set, "service")
		}
		if ro.Ingress != "" {
			set = append(set, "ingress")
		}
	}
	if len(set) == 0 {
		return v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionOverlayActive,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonNoResourceOverlay,
			Message: "no resource overlay configured",
		}
	}
	return v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionOverlayActive,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.ReasonResourceOverlaySet,
		Message: strings.Join(set, ", "),
	}
}

// setCondition upserts a condition by Type — only one entry per ConditionType.
// removeCondition removes conditions with the given type and reason.
func removeCondition(conditions []v1alpha1.ControllerCondition, ctype v1alpha1.ControllerConditionType, reason string) []v1alpha1.ControllerCondition {
	var result []v1alpha1.ControllerCondition
	for _, c := range conditions {
		if c.Type == ctype && c.Reason == reason {
			continue
		}
		result = append(result, c)
	}
	return result
}

// removeConditionByType removes every condition with the given type, whatever
// its reason. Use when a condition stops being meaningful at all (rather than
// changing state) — removeCondition matches on reason too, so it silently
// no-ops when the live reason differs from the one you pass.
func removeConditionByType(conditions []v1alpha1.ControllerCondition, ctype v1alpha1.ControllerConditionType) []v1alpha1.ControllerCondition {
	var result []v1alpha1.ControllerCondition
	for _, c := range conditions {
		if c.Type == ctype {
			continue
		}
		result = append(result, c)
	}
	return result
}

// clearBundleFailed retires a stale BundleFailed condition. Bundle
// resolution can fail on one reconcile pass and succeed on the next; a
// status merge patch never clears a condition on its own, so every phase
// or action that re-resolves the bundle must call this on success, before
// the status patch goes out. Idempotent: a no-op when the condition is
// already absent.
func clearBundleFailed(cr *v1alpha1.Controller) {
	cr.Status.Conditions = removeConditionByType(cr.Status.Conditions, v1alpha1.ConditionBundleFailed)
}

// setCondition upserts a condition by Type — only one entry per ConditionType.
func setCondition(conditions []v1alpha1.ControllerCondition, c v1alpha1.ControllerCondition) []v1alpha1.ControllerCondition {
	// Stamp LastTransitionTime with standard k8s-condition semantics: preserve it
	// while the Status is unchanged, and advance it only on an actual transition.
	// This gives, e.g., the Ready condition a reliable "last entered this state"
	// timestamp (the hibernation connect-time floor relies on it). Conditions are
	// persisted every reconcile (operator.go), so `existing` carries the stored
	// time. An explicit non-zero LastTransitionTime from the caller wins.
	stamp := func(cond v1alpha1.ControllerCondition, prev *v1alpha1.ControllerCondition) v1alpha1.ControllerCondition {
		if !cond.LastTransitionTime.IsZero() {
			return cond
		}
		if prev != nil && prev.Status == cond.Status && !prev.LastTransitionTime.IsZero() {
			cond.LastTransitionTime = prev.LastTransitionTime
		} else {
			cond.LastTransitionTime = metav1.Now()
		}
		return cond
	}
	for i, existing := range conditions {
		if existing.Type == c.Type {
			conditions[i] = stamp(c, &existing)
			return conditions
		}
	}
	return append(conditions, stamp(c, nil))
}

// findCondition returns a pointer to the condition with the given type, or nil.
func findCondition(conds []v1alpha1.ControllerCondition, t v1alpha1.ControllerConditionType) *v1alpha1.ControllerCondition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// shouldEmitPluginConflictEvent reports whether a plugin-lock-conflict activity
// event should be emitted for this pass: only on the False/absent -> True edge.
func shouldEmitPluginConflictEvent(prior *v1alpha1.ControllerCondition, conflictNow bool) bool {
	if !conflictNow {
		return false
	}
	return prior == nil || prior.Status != metav1.ConditionTrue
}

// surfacePluginConflict sets ConditionPluginConflict=True, records the gauge,
// and emits a pluginConflict.detected activity event on the False/absent→True
// edge. It does NOT markReconcileBlocked or return an error — the caller
// decides whether the conflict should block the current phase.
func (r *Reconciler) surfacePluginConflict(ctx context.Context, cr *v1alpha1.Controller, conflict string) {
	// Read prior state BEFORE setCondition — findCondition returns a pointer
	// into the slice, and setCondition overwrites the same memory location.
	prior := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginConflict)
	shouldEmit := shouldEmitPluginConflictEvent(prior, true)

	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionPluginConflict,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.ReasonPluginConflict,
		Message: conflict,
	})
	r.metrics.pluginLockConflictGauge.Record(ctx, 1, metric.WithAttributes(
		attribute.String("namespace", cr.Namespace),
		attribute.String("controller", cr.Name),
	))
	if shouldEmit {
		if r.activityPublisher != nil {
			r.activityPublisher.Publish(activity.Event{
				Type:       "pluginConflict.detected",
				Source:     "operator",
				Controller: cr.Name,
				Namespace:  cr.Namespace,
				Message:    conflict,
				Reason:     v1alpha1.ReasonPluginConflict,
				Severity:   "warning",
			})
		}
	}
}

// clearPluginConflict clears ConditionPluginConflict (sets False/NoConflict)
// and resets the gauge to 0.
func (r *Reconciler) clearPluginConflict(ctx context.Context, cr *v1alpha1.Controller) {
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionPluginConflict,
		Status: metav1.ConditionFalse,
		Reason: "NoConflict",
	})
	r.metrics.pluginLockConflictGauge.Record(ctx, 0, metric.WithAttributes(
		attribute.String("namespace", cr.Namespace),
		attribute.String("controller", cr.Name),
	))
}

// pluginPinConflictMessage formats a PinPreflightReport's conflicts for
// ConditionPluginPinConflict's message, naming each conflicting artifact.
func pluginPinConflictMessage(report bundle.PinPreflightReport) string {
	parts := make([]string, 0, len(report.Conflicts))
	for _, c := range report.Conflicts {
		parts = append(parts, fmt.Sprintf("%s (bundle pins %s, set has %s)", c.ArtifactID, c.BundleVersion, c.SetVersion))
	}
	return "plugin pin conflict: " + strings.Join(parts, ", ")
}

// surfacePluginPinConflict sets ConditionPluginPinConflict=True on cr, patches
// the referenced ComposedBundle's own PluginPinConflict condition, and emits a
// pluginPinConflict.detected activity event on the False/absent→True edge.
// This is a distinct signal from ConditionPluginConflict — it does NOT
// markReconcileBlocked and never blocks the calling phase.
func (r *Reconciler) surfacePluginPinConflict(ctx context.Context, cr *v1alpha1.Controller, bundleIdent bundleIdentity, message string) {
	// Read prior state BEFORE setCondition — findCondition returns a pointer
	// into the slice, and setCondition overwrites the same memory location.
	prior := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginPinConflict)
	shouldEmit := shouldEmitPluginConflictEvent(prior, true)

	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionPluginPinConflict,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.ReasonPluginPinConflict,
		Message: message,
	})
	r.patchBundlePluginPinConflict(ctx, cr, bundleIdent, true, message)
	if shouldEmit && r.activityPublisher != nil {
		r.activityPublisher.Publish(activity.Event{
			Type:       "pluginPinConflict.detected",
			Source:     "operator",
			Controller: cr.Name,
			Namespace:  cr.Namespace,
			Message:    message,
			Reason:     v1alpha1.ReasonPluginPinConflict,
			Severity:   "warning",
		})
	}
}

// clearPluginPinConflict clears ConditionPluginPinConflict (False/NoConflict)
// on cr and on the referenced ComposedBundle.
func (r *Reconciler) clearPluginPinConflict(ctx context.Context, cr *v1alpha1.Controller, bundleIdent bundleIdentity) {
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionPluginPinConflict,
		Status: metav1.ConditionFalse,
		Reason: "NoConflict",
	})
	r.patchBundlePluginPinConflict(ctx, cr, bundleIdent, false, "")
}

// patchBundlePluginPinConflict patches the referenced ComposedBundle's own
// PluginPinConflict condition with a Conditions-only status merge, bypassing
// CatalogReconciler.buildStatus/patchStatus entirely. Multiple controllers
// reconciling the same ComposedBundle leave last-writer-wins semantics on this
// condition — it is not an aggregate across referencing controllers, so the
// message names which controller last set it.
func (r *Reconciler) patchBundlePluginPinConflict(ctx context.Context, cr *v1alpha1.Controller, bundleIdent bundleIdentity, conflictNow bool, message string) {
	cb, err := r.getComposedBundle(ctx, bundleIdent.Name, bundleIdent.Namespace)
	if err != nil {
		return
	}
	status, reason, msg := metav1.ConditionFalse, "NoConflict", ""
	if conflictNow {
		status = metav1.ConditionTrue
		reason = v1alpha1.ReasonPluginPinConflict
		msg = fmt.Sprintf("%s (controller %s/%s)", message, cr.Namespace, cr.Name)
	}
	conditions := setTemplateCatalogCondition(cb.Status.Conditions, v1alpha1.TemplateCatalogCondition{
		Type:    string(v1alpha1.ConditionPluginPinConflict),
		Status:  status,
		Reason:  reason,
		Message: msg,
	})
	if err := crdstore.PatchStatus[v1alpha1.ComposedBundle](ctx, r.store, cb.Name, cb.Namespace, &v1alpha1.ComposedBundleStatus{
		Conditions: conditions,
	}); err != nil {
		r.Logger.Warn("failed to patch composed bundle PluginPinConflict condition", "name", cb.Name, "namespace", cb.Namespace, "error", err)
	}
}

// setTemplateCatalogCondition upserts a condition by Type in a
// []TemplateCatalogCondition slice — the ComposedBundle-status analogue of
// setCondition, needed because TemplateCatalogCondition.Type is a plain string
// rather than ControllerConditionType.
func setTemplateCatalogCondition(conditions []v1alpha1.TemplateCatalogCondition, c v1alpha1.TemplateCatalogCondition) []v1alpha1.TemplateCatalogCondition {
	for i, existing := range conditions {
		if existing.Type == c.Type {
			if existing.Status == c.Status && !existing.LastTransitionTime.IsZero() {
				c.LastTransitionTime = existing.LastTransitionTime
			} else {
				c.LastTransitionTime = metav1Now()
			}
			conditions[i] = c
			return conditions
		}
	}
	c.LastTransitionTime = metav1Now()
	return append(conditions, c)
}

func metav1Now() metav1.Time {
	return metav1.Time{Time: time.Now()}
}

//nolint:unparam
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func sameOutcome(prev *v1alpha1.ApplyResult, next v1alpha1.ApplyResult) bool {
	if prev == nil {
		return false
	}
	if prev.Hash != next.Hash || len(prev.Sections) != len(next.Sections) {
		return false
	}
	for i := range prev.Sections {
		if prev.Sections[i] != next.Sections[i] {
			return false
		}
	}
	return true
}

// controllerServicePort is the HTTP port of each controller Service.
const controllerServicePort int32 = 8080

// reconcileService derives the desired Service for a controller and creates or
// updates it. Shared by handleProvisioning (initial create) and the
// post-provisioning reconcile path so port changes converge instead of going
// stale — a Service missing the inbound agent port must converge to add it.
// An update that the API server refuses sets ServiceUpdateRefused and returns
// nil, because the live Service still serves the controller.
func (r *Reconciler) reconcileService(ctx context.Context, cr *v1alpha1.Controller) error {
	err := r.client.CreateService(ctx, controllerPrefix(cr)+"-svc", cr.Namespace, controllerServicePort, resourceOverlayService(cr))
	return r.recordRefusedUpdate(cr, v1alpha1.ConditionServiceUpdateRefused, err)
}

// recordRefusedUpdate turns a refused update of a live object into the condition
// ctype and returns nil. It clears the condition when err is nil, and it returns
// each other error.
func (r *Reconciler) recordRefusedUpdate(cr *v1alpha1.Controller, ctype v1alpha1.ControllerConditionType, err error) error {
	var refused *refusedUpdateError
	if errors.As(err, &refused) {
		r.Logger.Warn("the API server refused an update", "controller", cr.Namespace+"/"+cr.Name, "condition", ctype, "error", err)
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    ctype,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonUpdateRefused,
			Message: capConditionMessage(err.Error()),
		})
		return nil
	}
	if c := findCondition(cr.Status.Conditions, ctype); err == nil && c != nil && c.Status == metav1.ConditionTrue {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    ctype,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonUpdateAccepted,
			Message: "",
		})
	}
	return err
}

// reconcileIngress converges the Ingress of a controller. An update that the API
// server refuses sets IngressUpdateRefused and returns nil.
func (r *Reconciler) reconcileIngress(ctx context.Context, cr *v1alpha1.Controller) error {
	return r.recordRefusedUpdate(cr, v1alpha1.ConditionIngressUpdateRefused, r.applyIngress(ctx, cr))
}

// applyIngress derives the desired Ingress for a controller and creates or
// updates it. It is the single source of truth for ingress derivation,
// shared by handleProvisioning (initial create) and the post-provisioning
// reconcile path so changes to TLS, annotations, or host converge instead of
// going stale. Returns nil when no host resolves (nothing to reconcile).
func (r *Reconciler) applyIngress(ctx context.Context, cr *v1alpha1.Controller) error {
	if v1alpha1.IsHeadless(cr) {
		// A headless controller gets no route in. This rule covers a cell and
		// a one-tenant controller that opts in. Delete an Ingress from an
		// earlier reconcile. DeleteResource already treats a missing object
		// as success, so any error here is a real failure — it must reach
		// the caller, or the reconcile reports success while the old
		// Ingress still routes in.
		if err := r.client.DeleteResource(ctx, "Ingress", IngressName(cr), cr.Namespace); err != nil {
			return fmt.Errorf("delete ingress for headless controller: %w", err)
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:               v1alpha1.ConditionNoExternalURL,
			Status:             metav1.ConditionTrue,
			Reason:             "Headless",
			Message:            "this controller has no external URL. Use the Pipelines surface, or run `varroactl break-glass` for a temporary admin session.",
			LastTransitionTime: metav1Now(),
		})
		cr.Status.Endpoint = ""
		return nil
	}
	// A failed read is not an absent object. A write without the values of the
	// defaults or of the class removes their annotations from the live Ingress.
	defaults, err := orAbsent(crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, r.store, provisioningDefaultsName, ""))
	if err != nil {
		return fmt.Errorf("read provisioning defaults: %w", err)
	}

	rootDomain := ""
	if defaults != nil {
		rootDomain = defaults.Spec.RootDomain
	}
	resolvedHost := v1alpha1.ResolveHost(cr, rootDomain)
	if resolvedHost == "" {
		// No spec.ingressSpec.host and no ProvisioningDefaults.rootDomain: there
		// is nothing to put in an Ingress rule. That is a supported way to run —
		// evaluation and CI use kubectl port-forward — so this is not an error.
		// It is surfaced as a condition because returning nil silently made a
		// missing rootDomain look exactly like a broken ingress controller.
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:               v1alpha1.ConditionNoExternalURL,
			Status:             metav1.ConditionTrue,
			Reason:             "NoHostResolved",
			Message:            "no ingress host resolved; reach this controller with `kubectl port-forward` or set ProvisioningDefaults.rootDomain (or spec.ingressSpec.host)",
			LastTransitionTime: metav1Now(),
		})
		cr.Status.Endpoint = ""
		return nil
	}
	if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionNoExternalURL); c != nil &&
		c.Status == metav1.ConditionTrue {
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:               v1alpha1.ConditionNoExternalURL,
			Status:             metav1.ConditionFalse,
			Reason:             "HostResolved",
			Message:            "ingress host " + resolvedHost,
			LastTransitionTime: metav1Now(),
		})
	}
	// The member's own operator publishes the URL, so the BFF never derives
	// it from a root domain of another cluster.
	cr.Status.Endpoint = v1alpha1.ExternalURL(cr, resolvedHost)

	var class *v1alpha1.ControllerClass
	if name := cr.Spec.ClassName; name != "" {
		if class, err = orAbsent(crdstore.Get[v1alpha1.ControllerClass](ctx, r.store, name, "")); err != nil {
			return fmt.Errorf("read controller class: %w", err)
		}
	}
	in := deriveIngressInputs(cr, class, defaults)
	return r.client.CreateIngress(ctx, IngressName(cr), cr.Namespace, resolvedHost, in.pathPrefix, in.tlsSecretName, in.ingressClass, in.annotations, resourceOverlayIngress(cr))
}

// orAbsent returns nil for an object that does not exist. Each other error of
// the read stays an error.
func orAbsent[T any](obj *T, err error) (*T, error) {
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

// ingressInputs holds the values of a controller Ingress that come from the
// spec, the class, and the ProvisioningDefaults.
type ingressInputs struct {
	pathPrefix    string
	tlsSecretName string
	ingressClass  string
	annotations   map[string]string
}

// deriveIngressInputs resolves the Ingress values of cr except its host.
// reconcileIngress and the overlay preview use it. A nil class or nil defaults
// adds nothing.
func deriveIngressInputs(cr *v1alpha1.Controller, class *v1alpha1.ControllerClass, defaults *v1alpha1.ProvisioningDefaults) ingressInputs {
	// Path-mode routing shares the dashboard host and terminates TLS upstream,
	// so the per-controller Ingress carries a path prefix and no TLS block.
	in := ingressInputs{ingressClass: "nginx"}
	if cr.Spec.IngressSpec != nil {
		in.tlsSecretName = cr.Spec.IngressSpec.TLSSecretName
		if cr.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModePath {
			in.pathPrefix = v1alpha1.PathPrefix(cr.Namespace, cr.Name)
			in.tlsSecretName = ""
		}
	}

	if defaults != nil {
		if defaults.Spec.IngressClassName != "" {
			in.ingressClass = defaults.Spec.IngressClassName
		}
		in.annotations = defaults.Spec.IngressAnnotations
	}
	// Class tier: insert between ProvisioningDefaults and Controller spec.
	if class != nil {
		if class.Spec.IngressClassName != "" {
			in.ingressClass = class.Spec.IngressClassName
		}
		in.annotations = v1alpha1.MergeStringMaps(in.annotations, class.Spec.IngressAnnotations)
	}
	if cr.Spec.IngressSpec != nil {
		if cr.Spec.IngressSpec.IngressClassName != "" {
			in.ingressClass = cr.Spec.IngressSpec.IngressClassName
		}
		in.annotations = v1alpha1.MergeIngressAnnotations(in.annotations, cr.Spec.IngressSpec.Annotations)
	}
	return in
}

// appliedJenkinsImage returns the Jenkins image that the operator last wrote
// to a StatefulSet. A StatefulSet with no stamp answers its live image.
func appliedJenkinsImage(computed, live map[string]string) string {
	if image, ok := computed["jenkins"]; ok {
		return image
	}
	return live["jenkins"]
}

// reconcileVersionRoll compares the effective desired jenkins image against
// the applied (stamped) image and, on a gate-allowed delta, transitions a
// Running/Connected controller to Provisioning so the existing provisioning
// flow rolls the StatefulSet image. Returns true when it transitioned the
// phase (caller must skip the normal phase dispatch this tick). Design section 3.
func (r *Reconciler) reconcileVersionRoll(ctx context.Context, cr *v1alpha1.Controller) bool {
	gate := r.versionRollGate
	if gate == nil {
		gate = allowAllVersionRolls
	}
	desired, err := r.effectiveDesiredJenkinsImage(ctx, cr)
	var computed, live map[string]string
	if err == nil {
		computed, live, err = r.client.GetStatefulSetImages(ctx, controllerPrefix(cr), cr.Namespace)
	}
	if err != nil {
		r.Logger.Warn("version-roll evaluation skipped", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	if live == nil {
		return false // no StatefulSet yet: nothing to roll
	}
	applied := appliedJenkinsImage(computed, live)
	if applied == "" {
		return false // defensive: unrecognizable StatefulSet
	}

	// Does the resourceOverlay declare the jenkins image? (for the converged message)
	overlayGoverns := false
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if _, ovOK, ovErr := overlay.ImageOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), "jenkins"); ovErr == nil && ovOK {
			overlayGoverns = true
		}
	}

	if applied == desired {
		msg := fmt.Sprintf("jenkins image converged: %s", desired)
		if overlayGoverns {
			msg += "; desired image declared by resourceOverlay"
		} else if live["jenkins"] != desired {
			msg += fmt.Sprintf("; live image %s preserved (out-of-band override)", live["jenkins"])
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionVersionRollPending,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonVersionConverged,
			Message: msg,
		})
		clearUpgradePending(cr)
		return false
	}

	allow, reason, message := gate(ctx, cr, applied, desired)
	if !allow {
		if reason == "" {
			reason = "VersionRollHeld"
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionVersionRollPending,
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: message,
		})
		return false
	}

	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionVersionRollPending,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.ReasonVersionRollStarted,
		Message: fmt.Sprintf("rolling jenkins image %s -> %s", applied, desired),
	})
	now := metav1Now()
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
		Message:            "re-provisioning to apply jenkins image change",
	})
	return true
}

// reconcileHeadlessRoll compares the desired headless flag (v1alpha1.IsHeadless)
// against the live VARROA_HEADLESS environment entry and, on a delta,
// transitions a Connected controller to Provisioning so the existing
// provisioning flow re-renders the pod template. Returns true when it
// transitioned the phase (caller must skip the normal phase dispatch this
// tick). Design section 3.
func (r *Reconciler) reconcileHeadlessRoll(ctx context.Context, cr *v1alpha1.Controller) bool {
	desired := v1alpha1.IsHeadless(cr)
	env, found, err := r.client.GetStatefulSetContainerEnv(ctx, controllerPrefix(cr), cr.Namespace, overlay.JenkinsContainerName)
	if err != nil {
		r.Logger.Warn("headless-roll evaluation skipped", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	if !found {
		return false // no StatefulSet yet: nothing to roll
	}
	// An absent VARROA_HEADLESS entry means false.
	live := env["VARROA_HEADLESS"] == "true"
	if live == desired {
		return false
	}
	now := metav1Now()
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
		Message:            fmt.Sprintf("re-provisioning to apply headless change: %t -> %t", live, desired),
	})
	return true
}

// reconcileSharedHostMismatch sets or clears the Degraded/SharedHostMismatch
// condition depending on whether the path-mode controller's Host matches the
// dashboard host. Non-path-mode controllers get the condition cleared.
func (r *Reconciler) reconcileSharedHostMismatch(cr *v1alpha1.Controller) {
	if cr.Spec.IngressSpec == nil || cr.Spec.IngressSpec.RoutingMode() != v1alpha1.RoutingModePath || v1alpha1.IsHeadless(cr) {
		// Clear any stale SharedHostMismatch condition. A headless controller
		// renders no Ingress, so a host mismatch has no effect.
		cr.Status.Conditions = removeCondition(cr.Status.Conditions, v1alpha1.ConditionDegraded, "SharedHostMismatch")
		return
	}
	frontendURL := varroaBaseURL(r.varroaRedirectURL)
	u, err := url.Parse(frontendURL)
	if err != nil || u.Hostname() == "" || u.Hostname() == cr.Spec.IngressSpec.Host {
		cr.Status.Conditions = removeCondition(cr.Status.Conditions, v1alpha1.ConditionDegraded, "SharedHostMismatch")
		return
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionDegraded,
		Status:  metav1.ConditionTrue,
		Reason:  "SharedHostMismatch",
		Message: fmt.Sprintf("ingressSpec.host %q does not match dashboard host %q; browser auth will fail", cr.Spec.IngressSpec.Host, u.Hostname()),
	})
}

func adminLockoutOverridden(cr *v1alpha1.Controller) bool {
	return cr.Annotations[annotationAllowAdminLockout] == "true"
}

// bundlePluginEntry is a single plugin entry from a bundle's plugins.yaml.
type bundlePluginEntry struct {
	ArtifactID string `yaml:"artifactId"`
	Version    string `yaml:"version"`
}

// parsePluginEntries parses a plugins.yaml file from a bundle and returns
// CRD PluginEntry values.
func parsePluginEntries(yamlContent string) ([]v1alpha1.PluginEntry, error) {
	type pluginsFile struct {
		Plugins []bundlePluginEntry `yaml:"plugins"`
	}
	var pf pluginsFile
	if err := yaml.Unmarshal([]byte(yamlContent), &pf); err != nil {
		return nil, err
	}
	var entries []v1alpha1.PluginEntry
	for _, p := range pf.Plugins {
		entries = append(entries, v1alpha1.PluginEntry{
			ArtifactId: p.ArtifactID,
			Version:    p.Version,
		})
	}
	return entries, nil
}

// runnerContribution reads a cell's whole runner output — the node list, the
// SSH credentials, and the egress peers — fresh from the CRDs on every call
// (design D2). It is a no-op for a controller that is not a cell. The
// caller passes the result into buildDesiredStateCommand once, so the
// pushed node list and the rendered cell NetworkPolicy always describe the
// same runner set.
//
// internal/controller/runners.BuildContribution fills Nodes and
// EgressPeers, and Credentials from the labelled Secrets that r.client lists.
// A failed read is an error, also in ReadErr, and never a smaller runner set.
func (r *Reconciler) runnerContribution(ctx context.Context, cr *v1alpha1.Controller) (runners.RunnerContribution, error) {
	if !isCellController(cr) {
		return runners.RunnerContribution{}, nil
	}

	contrib, err := runners.BuildContribution(ctx, r.store, r.client, cr)
	if err != nil {
		err = fmt.Errorf("build runner contribution: %w", err)
		return runners.RunnerContribution{ReadErr: err}, err
	}
	return contrib, nil
}

// buildDesiredStateCommand takes contrib rather than reading it, so the
// pushed node list and the rendered cell NetworkPolicy always describe the
// same runner set (design D2). It performs no I/O of its own: every value
// it injects is read by the caller beforehand, at the same place contrib
// itself is built. It returns an error because the runner-node injector
// (design D3) rejects a node-name collision.
func (r *Reconciler) buildDesiredStateCommand(cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle, contrib runners.RunnerContribution) (*mitev1.DesiredStateCommand, error) {
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name, "phase", cr.Status.Phase)
	cmd := &mitev1.DesiredStateCommand{
		CommandId: fmt.Sprintf("%d", time.Now().UnixNano()),
		// Config push always uses the MANAGE-gated /configuration-as-code/reload
		// path, never the admin-gated apply path, so the mite can run without
		// Jenkins.ADMINISTER. Reload is always true; the flag is retained on the
		// proto for compatibility.
		Reload: true,
		Cell:   isCellController(cr),
		// The hashes leave this field out, as they leave out Cell.
		SecretsEngine: r.secretsState != nil && isCellController(cr),
		// The hashes leave this field out too: a request changes no content.
		ReprovisionRequest: reprovisionRequest(cr),
	}

	// JCasC and items YAML from resolved bundle.
	// Varroa owns the authorization strategy — strip any
	// authorizationStrategy key the bundle may carry.
	if resolved != nil {
		// Varroa owns the authorization strategy; also inject the project
		// naming strategy so item/folder role patterns are enforced at
		// job-create time.
		cmd.JcascYaml = injectProjectNamingStrategy(
			stripAuthorizationStrategy(resolved.JenkinsYAML))
		cmd.ItemsYaml = resolved.ItemsYAML

		// A cell's SYSTEM-scope tenant-cloud credentials (design D8, D11)
		// are injected here, on the command's own JcascYaml, and nowhere
		// else. resolved.JenkinsYAML — the same string the CASC ConfigMap
		// write uses — never carries them, so no secret value enters a
		// ConfigMap.
		if len(resolved.CellCloudCredentials) > 0 {
			withCreds, credErr := injectTenantCloudCredentials(cmd.JcascYaml, resolved.CellCloudCredentials)
			if credErr != nil {
				logger.Warn("tenant cloud credential injection failed; the mite gets a cell jcasc with no cloud credential",
					"error", credErr)
			} else {
				cmd.JcascYaml = withCreds
			}
		}

		// A cell's runner nodes (design D3) and their SSH credentials
		// (design D5) are injected here, on the same JcascYaml, for the
		// same ConfigMap-avoidance reason: neither resolved.JenkinsYAML
		// nor the ConfigMap it feeds ever carries a runner node or a
		// private key.
		if isCellController(cr) {
			withNodes, nodeErr := bundle.InjectRunnerNodes(cmd.JcascYaml, contrib.Nodes)
			if nodeErr != nil {
				return nil, fmt.Errorf("inject runner nodes: %w", nodeErr)
			}
			cmd.JcascYaml = withNodes

			if len(contrib.Credentials) > 0 {
				withRunnerCreds, credErr := appendSystemCredentials(cmd.JcascYaml, contrib.Credentials)
				if credErr != nil {
					logger.Warn("runner credential injection failed; the mite gets a cell jcasc with no runner credential",
						"error", credErr)
				} else {
					cmd.JcascYaml = withRunnerCreds
				}
			}

			// A pool library's login follows the same
			// rule: it reaches the mite command only.
			if len(resolved.CellPoolLibraryCredentials) > 0 {
				withLibCreds, credErr := appendSystemCredentials(cmd.JcascYaml, resolved.CellPoolLibraryCredentials)
				if credErr != nil {
					logger.Warn("pool library credential injection failed; the mite gets a cell jcasc with no pool library credential",
						"error", credErr)
				} else {
					cmd.JcascYaml = withLibCreds
				}
			}

			// A pool's SMTP setting follows the same rule: its mailer
			// password reaches the mite command only.
			if len(resolved.CellPoolMail) > 0 {
				withMail, mailErr := injectPoolMail(cmd.JcascYaml, resolved.CellPoolMail)
				if mailErr != nil {
					logger.Warn("pool mail injection failed; the mite gets a cell jcasc with no pool mail",
						"error", mailErr)
				} else {
					cmd.JcascYaml = withMail
				}
			}
		}
	}

	// RBAC: generate from Group/JenkinsRole CRDs.
	// Authz is kept separate (RbacYaml) — not merged into JcascYaml —
	// so it can be written as a distinct file (rbac.yaml) for CASC boot
	// and reload. The same value is passed to both the ConfigMap bundle
	// and the mite command.
	rbacYAML, humanAdmin, err := r.rbacGenerator.GenerateWithAdminCheck(cr)
	switch {
	case err != nil:
		logger.Error("rbac generation failed", "error", err)
	case !humanAdmin && !adminLockoutOverridden(cr):
		logger.Warn("skipping RBAC push: generated authz would leave no human admin",
			"controller", cr.Namespace+"/"+cr.Name)
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: v1alpha1.ConditionRBACLockoutRisk, Status: metav1.ConditionTrue,
			Reason:  "NoHumanAdmin",
			Message: "generated RBAC grants admin only to the operator mite; refusing to push (set annotation varroa.dev/allow-admin-lockout=true to override)",
		})
	default:
		cmd.RbacYaml = rbacYAML
		reason, msg := "HumanAdminPresent", "a human/group administrator is present in generated RBAC"
		if !humanAdmin {
			reason, msg = "LockoutOverridden", "no human admin, but varroa.dev/allow-admin-lockout=true was set"
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: v1alpha1.ConditionRBACLockoutRisk, Status: metav1.ConditionFalse, Reason: reason, Message: msg,
		})
	}

	// Attach a mite Jenkins token to every desired-state command.
	// The token is cached in-memory and regenerated only when missing or
	// within the refresh window. Always attach the cached token so a
	// mite that restarts (losing in-memory state) gets a valid token on
	// the very next push — even if the desired state is unchanged.
	if r.miteTokenSigner != nil {
		key := cr.Namespace + "/" + cr.Name
		token, exp := r.mintOrGetMiteToken(key)
		cmd.MiteJenkinsToken = token
		cmd.MiteJenkinsTokenExp = exp
	}

	// Push ProvisioningDefaults fields. Snapshot under mutex to avoid
	// races with the provisioning-defaults runnable writer.
	r.provisioningDefaultsMu.Lock()
	defs := r.provisioningDefaults
	r.provisioningDefaultsMu.Unlock()
	if defs != nil && defs.Spec.CommandDeadlineSec > 0 {
		cmd.CommandDeadlineSec = int64(defs.Spec.CommandDeadlineSec)
	}
	if defs != nil && defs.Spec.LiveFingerprintIntervalSec != 0 {
		cmd.LiveFingerprintIntervalSec = int64(defs.Spec.LiveFingerprintIntervalSec)
	}

	cmd.DesiredStateHash = computeDesiredStateHash(cmd)
	return cmd, nil
}

// appendSystemCredentials appends SYSTEM-scope credentials to jenkins.yaml's
// global credentials domain. It serves a cell's ssh runner keys (design D5)
// and its pool library logins. It mirrors
// injectTenantCloudCredentials's list-aware edit: MergeJenkinsYAML replaces
// a list wholesale on conflict, so this edit runs on the already-parsed
// document instead. Each entry in creds is already shaped as one Jenkins
// credential block, such as {"basicSSHUserPrivateKey": {...}}.
//
// The caller MUST run this only on the JcascYaml sent to the mite, never on
// content that reaches a ConfigMap (design D5: "The key value never enters
// a ConfigMap"). buildDesiredStateCommand is the one caller.
func appendSystemCredentials(yamlDoc string, creds []any) (string, error) {
	if len(creds) == 0 {
		return yamlDoc, nil
	}

	var doc map[string]any
	if strings.TrimSpace(yamlDoc) != "" {
		if err := yaml.Unmarshal([]byte(yamlDoc), &doc); err != nil {
			return "", fmt.Errorf("parse jcasc for runner credential injection: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}

	credentials, _ := doc["credentials"].(map[string]any)
	if credentials == nil {
		credentials = map[string]any{}
		doc["credentials"] = credentials
	}
	system, _ := credentials["system"].(map[string]any)
	if system == nil {
		system = map[string]any{}
		credentials["system"] = system
	}
	domainCredentials, _ := system["domainCredentials"].([]any)

	var globalDomain map[string]any
	for _, d := range domainCredentials {
		dm, ok := d.(map[string]any)
		if !ok {
			continue
		}
		if _, hasDomain := dm["domain"]; !hasDomain {
			globalDomain = dm
			break
		}
	}
	if globalDomain == nil {
		globalDomain = map[string]any{"credentials": []any{}}
		domainCredentials = append(domainCredentials, globalDomain)
	}

	existing, _ := globalDomain["credentials"].([]any)
	globalDomain["credentials"] = append(existing, creds...)
	system["domainCredentials"] = domainCredentials

	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal jcasc after runner credential injection: %w", err)
	}
	return string(out), nil
}

// MintMiteTokenForce is the force-mint variant used for token refresh grants.
// It always mints a fresh token whose expiry strictly exceeds any cached token
// for the same mite, updates the per-mite cache, and returns the new token and
// expiry. The full mint+cache update is serialized under miteTokenMu to prevent
// concurrent refreshes from regressing the cache.
func (r *Reconciler) MintMiteTokenForce(key string) (token string, expUnix int64, err error) {
	if r.miteTokenSigner == nil {
		return "", 0, fmt.Errorf("mite token signer not configured")
	}

	const defaultTTL = 60 * time.Minute

	r.miteTokenMu.Lock()
	defer r.miteTokenMu.Unlock()

	ttl := defaultTTL
	if existing, ok := r.miteTokens[key]; ok {
		minTTL := time.Until(existing.exp) + time.Second
		if minTTL > ttl {
			ttl = minTTL
		}
	}

	token, err = r.miteTokenSigner.GenerateMiteJenkinsToken(keyToName(key), keyToNamespace(key), ttl)
	if err != nil {
		return "", 0, fmt.Errorf("generate mite jenkins token: %w", err)
	}
	expUnix = time.Now().Add(ttl).Unix()

	r.miteTokens[key] = miteTokenEntry{token: token, exp: time.Unix(expUnix, 0)}
	return token, expUnix, nil
}

// mintOrGetMiteToken returns a cached or freshly minted Jenkins token for the
// mite identified by key ("ns/name"). It is guarded by miteTokenMu and mints
// only on miss or when the cached token is within the refresh window (default:
// <10m remaining of a 60m TTL). Concurrent callers see the same cached entry.
func (r *Reconciler) mintOrGetMiteToken(key string) (token string, expUnix int64) {
	const (
		tokenTTL      = 60 * time.Minute
		refreshWindow = 10 * time.Minute
	)
	r.miteTokenMu.Lock()
	defer r.miteTokenMu.Unlock()

	entry, ok := r.miteTokens[key]
	if !ok || time.Until(entry.exp) < refreshWindow {
		token, err := r.miteTokenSigner.GenerateMiteJenkinsToken(keyToName(key), keyToNamespace(key), tokenTTL)
		if err != nil {
			r.Logger.Warn("failed to generate mite jenkins token", "key", key, "error", err)
			// Return the existing entry if we had one (even if stale),
			// otherwise empty strings.
			if ok {
				return entry.token, entry.exp.Unix()
			}
			return "", 0
		}
		entry = miteTokenEntry{token: token, exp: time.Now().Add(tokenTTL)}
		r.miteTokens[key] = entry
	}
	return entry.token, entry.exp.Unix()
}

// keyToName extracts the controller name from a "ns/name" key.
func keyToName(key string) string {
	idx := strings.Index(key, "/")
	if idx < 0 {
		return key
	}
	return key[idx+1:]
}

// keyToNamespace extracts the namespace from a "ns/name" key.
func keyToNamespace(key string) string {
	idx := strings.Index(key, "/")
	if idx < 0 {
		return ""
	}
	return key[:idx]
}

func defaultMiteImage() string {
	if img := os.Getenv("VARROA_MITE_IMAGE"); img != "" {
		return img
	}
	return "ghcr.io/varroaci/varroa-jenkins:main"
}

// jenkinsImageForVersion returns the operator-computed Jenkins image for a
// spec.version value. When the matched profile pins spec.version to an LTS line
// (2-segment) and carries a ResolveVersion (the exact patch its plugin set was
// resolved against), ResolveVersion is deployed instead of the bare line —
// otherwise the running core can be older than the core the pinned plugins
// require, crash-looping plugins-init
// (AggregatePluginPrerequisitesNotMetException).
//
// The unpinned sentinels "" and "lts" resolve to the embedded plugin-lock
// baseline, NOT to a floating :latest or :lts tag. ResolveProfile returns
// (nil, MatchBaseline) for both unconditionally, and resolveCoreSet then pins
// plugins to pluginlock.Baseline() — so deploying a moving core against a
// build-time-pinned plugin set reproduces exactly the mismatch this
// function exists to avoid. Keeping both sides on Baseline() makes core and
// plugin set agree by construction, and keeps this in step with
// EvaluateCoreCompat, which reports both sentinels as baseline-backed.
func jenkinsImageForVersion(version string, profile *v1alpha1.JenkinsVersionProfile) string {
	return jenkinsImageRepository() + ":" + deployedCore(version, profile)
}

// defaultJenkinsImageRepository is the Jenkins controller image repository the
// operator uses when VARROA_JENKINS_IMAGE_REPOSITORY is unset.
const defaultJenkinsImageRepository = "jenkins/jenkins"

// jenkinsImageRepository returns the Jenkins controller image repository. The
// chart sets VARROA_JENKINS_IMAGE_REPOSITORY from jenkins.image.repository, so
// an internal registry can mirror the image. The core version is the tag.
func jenkinsImageRepository() string {
	if repo := os.Getenv("VARROA_JENKINS_IMAGE_REPOSITORY"); repo != "" {
		return repo
	}
	return defaultJenkinsImageRepository
}

// deployedCore returns the Jenkins core version a Controller runs for version and
// profile. The profile's ResolveVersion wins. Otherwise the trimmed version is used,
// and an empty version or "lts" resolves to the build-time baseline.
func deployedCore(version string, profile *v1alpha1.JenkinsVersionProfile) string {
	if profile != nil && profile.Spec.ResolveVersion != "" {
		return profile.Spec.ResolveVersion
	}
	// Trim to stay in step with ResolveProfile and EvaluateCoreCompat, which both
	// normalize before matching. Without this, a whitespace-only spec.version
	// misses the sentinel check here while hitting it there, and emits an invalid
	// "jenkins/jenkins: " tag.
	v := strings.TrimSpace(version)
	if v == "" || v == "lts" {
		return pluginlock.Baseline()
	}
	return v
}

// effectiveDesiredMiteImage returns the mite sidecar image that provisioning
// bakes into the StatefulSet (mite/init-groovy/casc-seed containers all share
// it) and that reconcileContainerSpecRoll compares against — a single function so
// the two call sites can never diverge on the defaulting rule. Precedence: an
// explicit resourceOverlay.statefulSet image for the
// mite container wins (mirrors effectiveDesiredJenkinsImage — CreateStatefulSet
// applies overlays before stamping varroa.dev/computed-images, so the stamped/
// live image reflects the overlay, not the class/default; comparing against the
// class/default here instead would desync from that stamp forever and the mite
// image would appear perpetually out of convergence); otherwise the Controller's
// spec.miteSpec.image (when set — takes precedence over the class tier below);
// otherwise the resolved ControllerClass's spec.mite.image (when class is
// configured and resolved); otherwise the operator-wide default from
// defaultMiteImage() (VARROA_MITE_IMAGE env var, or the baked-in fallback). An
// empty class image must never be treated as a live delta against that default.
func (r *Reconciler) effectiveDesiredMiteImage(cr *v1alpha1.Controller) string {
	desired := defaultMiteImage()
	// Class tier: class.Spec.Mite.Image wins over operator default (when class
	// is configured, resolved, and its mite image is non-empty).
	if class, ok := r.resolveClassForCr(context.TODO(), cr); ok && class != nil &&
		class.Spec.Mite != nil && class.Spec.Mite.Image != "" {
		desired = class.Spec.Mite.Image
	}
	// Controller-level tier wins over class/default, loses to resourceOverlay.
	if cr.Spec.MiteSpec != nil && cr.Spec.MiteSpec.Image != "" {
		desired = cr.Spec.MiteSpec.Image
	}
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if img, ok, err := overlay.ImageOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), overlay.MiteContainerName); err != nil {
			r.Logger.Debug("overlay image parse failed; using class/default mite image", "error", err)
		} else if ok {
			desired = img
		}
	}
	return desired
}

// resolveRunningMiteImage returns the mite image actually observed for cr,
// and whether any observation was possible at all (found).
//
// Read order (first usable wins):
//  1. Pod container image (ground truth: what the kubelet actually has
//     scheduled right now).
//  2. StatefulSet computed-images stamp, else StatefulSet live template
//     image — used for Stopped/Hibernated (no Pod) and for a Pod that
//     exists but hasn't picked up a mite container image yet.
//  3. Neither observable: return ("", false). Caller must leave any prior
//     MiteStatus.Image/condition untouched, not clear it.
//
// A genuine Pod-read error (not "not found") is NOT the same signal as "no
// Pod scheduled yet" — it skips this tick entirely rather than falling back
// to the StatefulSet tier and reporting a comparison that isn't ground-truth.
func (r *Reconciler) resolveRunningMiteImage(ctx context.Context, cr *v1alpha1.Controller) (image string, found bool) {
	pod, err := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	if err != nil {
		if r.Logger != nil {
			r.Logger.Error("resolveRunningMiteImage: pod read failed, skipping this tick",
				"controller", cr.Name, "namespace", cr.Namespace, "error", err)
		}
		return "", false
	}
	if pod != nil {
		for _, c := range pod.Spec.Containers {
			if c.Name == overlay.MiteContainerName && c.Image != "" {
				return c.Image, true
			}
		}
	}
	computedMiteImage, liveMiteImage, _, _, _, _, stsFound, err := r.client.GetStatefulSetContainerSpecs(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		if r.Logger != nil {
			r.Logger.Error("resolveRunningMiteImage: statefulset read failed, skipping this tick",
				"controller", cr.Name, "namespace", cr.Namespace, "error", err)
		}
		return "", false
	}
	if !stsFound {
		return "", false
	}
	if computedMiteImage != "" {
		return computedMiteImage, true
	}
	return liveMiteImage, liveMiteImage != ""
}

// refreshMiteImageStaleness compares the running mite image (see
// resolveRunningMiteImage) against effectiveDesiredMiteImage(cr) and updates
// MiteStatus.Image, the MiteImageStale condition, and the
// varroa_controller_mite_image_stale gauge. Detection only — never
// initiates a roll. Safe to call every tick regardless of phase; a no-op
// when nothing is observable yet.
func (r *Reconciler) refreshMiteImageStaleness(ctx context.Context, cr *v1alpha1.Controller) {
	running, found := r.resolveRunningMiteImage(ctx, cr)
	if !found {
		return
	}
	if cr.Status.MiteStatus == nil {
		cr.Status.MiteStatus = &v1alpha1.MiteStatus{}
	}
	cr.Status.MiteStatus.Image = running

	desired := r.effectiveDesiredMiteImage(cr)
	stale := running != desired
	status, reason := metav1.ConditionFalse, v1alpha1.ReasonMiteImageCurrent
	if stale {
		status, reason = metav1.ConditionTrue, v1alpha1.ReasonMiteImageStale
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionMiteImageStale,
		Status:  status,
		Reason:  reason,
		Message: fmt.Sprintf("running mite image %q, desired %q", running, desired),
	})

	var gaugeVal int64
	if stale {
		gaugeVal = 1
	}
	r.metrics.miteImageStaleGauge.Record(ctx, gaugeVal, metric.WithAttributes(
		attribute.String("namespace", cr.Namespace),
		attribute.String("controller", cr.Name),
	))
}

// defaultMiteImagePullPolicy is the pull policy baked onto the mite sidecar
// (and the init containers that share the mite image) when
// spec.miteSpec.imagePullPolicy is unset.
const defaultMiteImagePullPolicy = "IfNotPresent"

const alwaysMiteImagePullPolicy = "Always"

// defaultPullPolicyForImage mirrors k8s SetDefaults_Container: an image tagged
// ":latest" or fully untagged (no tag, no digest) defaults to Always; a
// non-latest tag or a digest-pinned reference defaults to IfNotPresent.
func defaultPullPolicyForImage(image string) string {
	if image == "" {
		return defaultMiteImagePullPolicy
	}
	ref := image
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		if ref[lastColon+1:] == "latest" {
			return alwaysMiteImagePullPolicy
		}
		return defaultMiteImagePullPolicy
	}
	if strings.Contains(image, "@") {
		return defaultMiteImagePullPolicy
	}
	return alwaysMiteImagePullPolicy
}

// effectiveDesiredMiteImagePullPolicy returns the image pull policy the
// operator bakes onto the mite container. The default is derived from the
// mite image via k8s-mirroring defaultPullPolicyForImage (:latest/untagged →
// Always; otherwise IfNotPresent). Same precedence and overlay-desync
// hazard as effectiveDesiredMiteImage (a raw resourceOverlay.statefulSet
// patch can set imagePullPolicy on the mite container directly, and
// CreateStatefulSet applies it before stamping — so ignoring it here would
// desync from the live template the same way ignoring the image override
// did): an explicit resourceOverlay.statefulSet imagePullPolicy for the mite
// container wins; otherwise the Controller's spec.miteSpec.imagePullPolicy
// (when set — takes precedence over the class tier below); otherwise the
// resolved ControllerClass's spec.mite.imagePullPolicy (when class is
// configured and resolved); otherwise the k8s-mirroring default.
func (r *Reconciler) effectiveDesiredMiteImagePullPolicy(cr *v1alpha1.Controller) string {
	desired := defaultPullPolicyForImage(r.effectiveDesiredMiteImage(cr))
	// Class tier: class.Spec.Mite.ImagePullPolicy wins over operator default.
	if class, ok := r.resolveClassForCr(context.TODO(), cr); ok && class != nil &&
		class.Spec.Mite != nil && class.Spec.Mite.ImagePullPolicy != "" {
		desired = class.Spec.Mite.ImagePullPolicy
	}
	// Controller-level tier wins over class/default, loses to resourceOverlay.
	if cr.Spec.MiteSpec != nil && cr.Spec.MiteSpec.ImagePullPolicy != "" {
		desired = string(cr.Spec.MiteSpec.ImagePullPolicy)
	}
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if pp, ok, err := overlay.PullPolicyOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), overlay.MiteContainerName); err != nil {
			r.Logger.Debug("overlay image-pull-policy parse failed; using class/default mite pull policy", "error", err)
		} else if ok {
			desired = pp
		}
	}
	return desired
}

// resourceListsEqual generalizes the old resourceListsEqual(a, b string) scalar
// comparison to a map: two corev1.ResourceList values are equal iff every resource name
// present in either map compares equal by quantity value (not string spelling) in both.
// A resource name present in one list and absent in the other is a delta — matches the
// old function's "empty string never equals a set quantity" rule, generalized to
// "absent key never equals a present key" (same rule, map-shaped).
func resourceListsEqual(a, b corev1.ResourceList) bool {
	keys := map[corev1.ResourceName]struct{}{}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	for k := range keys {
		qa, okA := a[k]
		qb, okB := b[k]
		if okA != okB {
			return false
		}
		if okA && qa.Cmp(qb) != 0 {
			return false
		}
	}
	return true
}

// mergeResourceRequirementsOverride merges an overlay override into a base
// ResourceRequirements per-resource-key: each resource name present in
// override.Requests overwrites only that key in base.Requests (and likewise
// for Limits), and each resource name in nullRequests/nullLimits is deleted
// from the merged result — matching the strategic-merge DELETE semantics of
// an explicit YAML null value in the resource overlay patch (both per-key
// nulls like requests.cpu: null and map-level nulls like requests: null, which
// ResourcesOverride signals via dropAllRequests/dropAllLimits). When
// dropAllRequests is true, no base request key is copied and override.Requests
// is ignored (every request key is deleted, including keys like
// ephemeral-storage that are not in the per-key cpu/memory set). Same for
// dropAllLimits. An override of just requests.cpu must not clear
// requests.memory or limits.* inherited from spec. Returns a freshly allocated
// ResourceRequirements; nil base is treated as an empty struct.
func mergeResourceRequirementsOverride(base, override *corev1.ResourceRequirements, nullRequests, nullLimits []corev1.ResourceName, dropAllRequests, dropAllLimits bool) *corev1.ResourceRequirements {
	result := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{},
		Limits:   corev1.ResourceList{},
	}
	if base != nil && !dropAllRequests {
		for k, v := range base.Requests {
			result.Requests[k] = v.DeepCopy()
		}
	}
	if base != nil && !dropAllLimits {
		for k, v := range base.Limits {
			result.Limits[k] = v.DeepCopy()
		}
	}
	if override != nil && !dropAllRequests {
		for k, v := range override.Requests {
			result.Requests[k] = v.DeepCopy()
		}
	}
	if override != nil && !dropAllLimits {
		for k, v := range override.Limits {
			result.Limits[k] = v.DeepCopy()
		}
	}
	for _, k := range nullRequests {
		delete(result.Requests, k)
	}
	for _, k := range nullLimits {
		delete(result.Limits, k)
	}
	// If both sub-maps ended up empty, return nil so the caller sees
	// "no resources" rather than an empty struct — matches the convention
	// that nil means "unset" everywhere in this file.
	if len(result.Requests) == 0 && len(result.Limits) == 0 {
		return nil
	}
	return result
}

// effectiveDesiredResources returns the desired corev1.ResourceRequirements
// for the named container on a Controller. For the mite container the source
// is cr.Spec.MiteSpec.Resources; for Jenkins it is cr.Spec.Resources.
// A resourceOverlay.statefulSet override, when present and parseable,
// partially overrides per-resource-key (mergeResourceRequirementsOverride) —
// an overlay declaring only requests.cpu leaves requests.memory and all
// limits from spec intact. Returns nil when neither spec nor overlay
// declares resources for the container (matching the old zero-value
// convention: an unset resources field never reads as drift against history,
// since the mite container's pre-existing zero-value behavior had no
// resource requests).
func (r *Reconciler) effectiveDesiredResources(cr *v1alpha1.Controller, containerName string) *corev1.ResourceRequirements {
	var desired *corev1.ResourceRequirements
	switch containerName {
	case overlay.MiteContainerName:
		if cr.Spec.MiteSpec != nil {
			desired = cr.Spec.MiteSpec.Resources
		}
	case overlay.JenkinsContainerName:
		desired = cr.Spec.Resources
	}
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if ov, nullReqs, nullLims, dropAllReqs, dropAllLims, ok, err := overlay.ResourcesOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), containerName); err != nil {
			r.Logger.Debug("overlay resources parse failed; using spec/default resources", "container", containerName, "error", err)
		} else if ok {
			desired = mergeResourceRequirementsOverride(desired, ov, nullReqs, nullLims, dropAllReqs, dropAllLims)
		}
	}
	return desired
}

// normalizeResourceList returns rr's Requests or Limits list, or an empty
// (non-nil) ResourceList if rr is nil — the single choke point every
// comparison in reconcileContainerSpecRoll must go through so that "no
// resources block" on either the live or desired side normalizes to the
// same empty value instead of panicking or being mistaken for a real empty
// map on only one side.
func normalizeResourceList(rr *corev1.ResourceRequirements, which string) corev1.ResourceList {
	if rr == nil {
		return corev1.ResourceList{}
	}
	switch which {
	case "requests":
		return rr.Requests
	case "limits":
		return rr.Limits
	}
	return corev1.ResourceList{}
}

// reconcileContainerSpecRoll compares the mite and Jenkins containers'
// independently editable fields — mite image (effectiveDesiredMiteImage,
// now reflecting the full four-tier precedence chain: resourceOverlay,
// spec.miteSpec, class, operator default — the new spec.miteSpec tier
// participates in the existing image/pull-policy diff with no
// special-casing), mite resources (effectiveDesiredResources(cr, "mite")),
// mite imagePullPolicy (effectiveDesiredMiteImagePullPolicy), and Jenkins
// resources (effectiveDesiredResources(cr, "jenkins")) — against what's live
// on the StatefulSet and, on ANY delta, transitions a Running/Connected
// controller to Provisioning so the existing provisioning flow rolls the
// containers.
//
// Resource deltas use a three-way decision driven by the
// varroa.dev/resources-source stamp written at provisioning time:
//  1. desired != nil → compare live vs desired (EDITS converge).
//  2. desired == nil AND source == "spec" → DELTA (the block was spec-managed
//     and is now gone; one roll re-provisions and re-stamps as "class"/"none",
//     then stable — no roll loop).
//  3. desired == nil AND source in {"class", "none", missing/""} → skip
//     (provision-gated, D-6, or pre-epic STS with no stamp yet).
//
// Returns true when it transitioned the phase (caller must skip the normal
// phase dispatch this tick).
func (r *Reconciler) reconcileContainerSpecRoll(ctx context.Context, cr *v1alpha1.Controller) bool {
	// Do not initiate a roll while the class reference is dangling — the mite
	// image/pull-policy values we would roll toward are exactly the ones that
	// failed to resolve. The rest of this reconcile tick's work is unaffected.
	if _, ok := r.resolveClassForCr(ctx, cr); !ok {
		return false
	}

	desiredImage := r.effectiveDesiredMiteImage(cr)
	desiredMiteResources := r.effectiveDesiredResources(cr, overlay.MiteContainerName)
	desiredJenkinsResources := r.effectiveDesiredResources(cr, overlay.JenkinsContainerName)
	desiredPullPolicy := r.effectiveDesiredMiteImagePullPolicy(cr)

	computedMiteImage, liveMiteImage, liveMiteResources, liveJenkinsResources, livePullPolicy, resourcesSource, found, err := r.client.GetStatefulSetContainerSpecs(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		r.Logger.Warn("container-spec-roll evaluation skipped", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	if !found {
		return false // no StatefulSet yet: nothing to roll
	}
	appliedImage := computedMiteImage
	if appliedImage == "" {
		appliedImage = liveMiteImage // pre-stamp fallback
	}
	if appliedImage == "" {
		return false // defensive: unrecognizable StatefulSet
	}

	// A live template that predates spec.miteSpec.imagePullPolicy being
	// baked onto the mite container has no imagePullPolicy set at all,
	// reading back as "". Defaulting it to the same k8s-mirroring rule
	// buildStatefulSet uses (defaultPullPolicyForImage) avoids treating
	// "runtime behavior already matches the default" as drift and
	// triggering an unnecessary fleet-wide Provisioning roll immediately
	// after this change deploys.
	if livePullPolicy == "" {
		livePullPolicy = defaultPullPolicyForImage(appliedImage)
	}

	imageDelta := appliedImage != desiredImage
	// Resource deltas use a three-way decision driven by the
	// varroa.dev/resources-source stamp written at provisioning time.
	//
	// 1. desired != nil → compare live vs desired (EDITS always converge).
	// 2. desired == nil AND source == "spec" → the block was previously
	//    spec-managed and is now gone; DELTA = true (one roll to re-provision,
	//    recompute fallback, re-stamp as "class"/"none", then stable).
	// 3. desired == nil AND source in {"class", "none", missing/""} →
	//    skip (provision-gated, D-6, or pre-epic STS with no stamp yet).
	resourceDelta := func(desiredRR, liveRR *corev1.ResourceRequirements, container string) bool {
		if desiredRR != nil {
			return !resourceListsEqual(
				normalizeResourceList(liveRR, "requests"),
				normalizeResourceList(desiredRR, "requests"),
			) || !resourceListsEqual(
				normalizeResourceList(liveRR, "limits"),
				normalizeResourceList(desiredRR, "limits"),
			)
		}
		// desired is nil: only a previously spec-managed block triggers a roll.
		src := resourcesSource[container]
		return src == "spec"
	}
	miteResourcesDelta := resourceDelta(desiredMiteResources, liveMiteResources, overlay.MiteContainerName)
	pullPolicyDelta := livePullPolicy != desiredPullPolicy
	jenkinsResourcesDelta := resourceDelta(desiredJenkinsResources, liveJenkinsResources, overlay.JenkinsContainerName)

	// Does the resourceOverlay declare the mite image? (for the converged message)
	overlayGoverns := false
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if _, ovOK, ovErr := overlay.ImageOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), overlay.MiteContainerName); ovErr == nil && ovOK {
			overlayGoverns = true
		}
	}

	if !imageDelta && !miteResourcesDelta && !pullPolicyDelta && !jenkinsResourcesDelta {
		msg := fmt.Sprintf("container specs converged: image=%s pullPolicy=%s", desiredImage, desiredPullPolicy)
		if overlayGoverns {
			msg += "; image declared by resourceOverlay"
		} else if liveMiteImage != desiredImage {
			msg += fmt.Sprintf("; live image %s preserved (out-of-band override)", liveMiteImage)
		}
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionMiteSpecRollPending,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ReasonMiteSpecConverged,
			Message: msg,
		})
		return false
	}

	var deltas []string
	if imageDelta {
		deltas = append(deltas, fmt.Sprintf("image %s -> %s", appliedImage, desiredImage))
	}
	if miteResourcesDelta {
		deltas = append(deltas, "mite resources changed")
	}
	if jenkinsResourcesDelta {
		deltas = append(deltas, "jenkins resources changed")
	}
	if pullPolicyDelta {
		deltas = append(deltas, fmt.Sprintf("imagePullPolicy %s -> %s", livePullPolicy, desiredPullPolicy))
	}

	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionMiteSpecRollPending,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.ReasonMiteSpecRollStarted,
		Message: fmt.Sprintf("rolling container specs: %s", strings.Join(deltas, "; ")),
	})
	now := metav1Now()
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
		Message:            "re-provisioning to apply container spec change",
	})
	return true
}

// effectiveDesiredJenkinsImage returns the image the operator will converge the
// jenkins container to: jenkinsImageForVersion(spec.version, matched profile),
// unless resourceOverlay.statefulSet declares a jenkins-container image
// (design section 1).
func (r *Reconciler) effectiveDesiredJenkinsImage(ctx context.Context, cr *v1alpha1.Controller) (string, error) {
	profile, _, err := r.resolveProfileForCr(ctx, cr)
	if err != nil {
		return "", err
	}
	desired := jenkinsImageForVersion(cr.Spec.Version, profile)
	if cr.Spec.ResourceOverlay != nil && cr.Spec.ResourceOverlay.StatefulSet != "" {
		if img, ok, err := overlay.ImageOverride([]byte(cr.Spec.ResourceOverlay.StatefulSet), "jenkins"); err != nil {
			r.Logger.Debug("overlay image parse failed; using version-computed image", "error", err)
		} else if ok {
			desired = img
		}
	}
	return desired, nil
}

// inClusterEndpoint returns the Service address of a controller's Jenkins
// HTTP port. It names the UID-based Service that handleProvisioning creates.
func inClusterEndpoint(cr *v1alpha1.Controller) string {
	return fmt.Sprintf("http://%s-svc.%s.svc.cluster.local:8080", controllerPrefix(cr), cr.Namespace)
}

// varroaBaseURL returns scheme+host from an OIDC redirect URL (e.g. "https://varroa.example.com/callback" → "https://varroa.example.com").
func varroaBaseURL(redirectURL string) string {
	if redirectURL == "" {
		return ""
	}
	u, err := url.Parse(redirectURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// computeDesiredStateHash answers the composite hash of a desired state:
// the content hash and the tenant homes hash, each framed with its name
// and length. Plugins stay outside, because they converge through the
// init-container pod roll. The rehydration bundle stays outside, because
// it changes after every build. The cell flag stays outside, because the
// role of a controller does not change the applied content.
func computeDesiredStateHash(cmd *mitev1.DesiredStateCommand) string {
	h := sha256.New()
	writeFramedPart(h, "content", computeDesiredContentHash(cmd))
	writeFramedPart(h, "homes", tenantHomesHash(cmd.TenantHomes))
	return hex.EncodeToString(h.Sum(nil))
}

// computeDesiredContentHash answers the hash of the content that a user
// reviews before an approval: the JCasC, RBAC, and items. Tenant homes are
// placement data that the operator owns, so they stay outside this hash.
// Each section is framed with its name and length, so content that moves
// from one section to another changes the hash. Stored pending restarts
// hold this value, so its encoding must not change.
func computeDesiredContentHash(cmd *mitev1.DesiredStateCommand) string {
	h := sha256.New()
	writeFramedPart(h, "jcasc", cmd.JcascYaml)
	writeFramedPart(h, "rbac", cmd.RbacYaml)
	writeFramedPart(h, "items", cmd.ItemsYaml)
	return hex.EncodeToString(h.Sum(nil))
}

// writeFramedPart writes one part of a composite hash as "name:length:"
// and then the body. The frame makes the boundary of each part
// unambiguous, so an empty part cannot shift the next part into its place.
func writeFramedPart(h hash.Hash, name, body string) {
	fmt.Fprintf(h, "%s:%d:", name, len(body))
	_, _ = io.WriteString(h, body)
}

// raisePendingRestart records a pending restart for a desired state. While
// the content hash stays the same, it keeps DetectedAt and Changes and
// updates only the full hash. A tenant home move thus does not change what
// the user reviews.
func raisePendingRestart(status *v1alpha1.ControllerStatus, now metav1.Time, desiredHash, contentHash string, changes []string) {
	if p := status.PendingRestart; p != nil && contentHash != "" && p.ContentHash == contentHash {
		p.DesiredStateHash = desiredHash
		return
	}
	status.PendingRestart = &v1alpha1.PendingRestart{
		DetectedAt:       now,
		DesiredStateHash: desiredHash,
		ContentHash:      contentHash,
		Changes:          changes,
	}
}

// placementVerdict is the manual-mode answer for a desired state that
// differs from the delivered one only in operator-owned data: the tenant
// homes or the rehydration bundle.
type placementVerdict int

const (
	// placementApproval: the content changed, the delivered content hash
	// is unknown, or the delivered push failed. A user must approve.
	placementApproval placementVerdict = iota
	// placementPush: only placement data changed, and the delivered push
	// applied. The tick pushes at once.
	placementPush
	// placementHold: only placement data changed, but the delivered push
	// has no apply result yet. The tick sends nothing, so a newer push
	// does not replace an approved push that waits for idle builds.
	placementHold
)

// manualOperatorOwnedChange classifies a manual-mode change by its content
// hash. Tenant homes and the rehydration bundle stay outside the content
// hash, so a change that keeps the delivered content hash changes only
// operator-owned data.
func manualOperatorOwnedChange(status *v1alpha1.ControllerStatus, contentHash string) placementVerdict {
	if status.DesiredContentHash == "" || status.DesiredContentHash != contentHash {
		return placementApproval
	}
	applied := status.LastApplyResult
	if applied == nil || applied.Hash != status.DesiredStateHash {
		return placementHold
	}
	if applied.Succeeded {
		return placementPush
	}
	return placementApproval
}

// deliveredPushInFlight reports whether the mite has no apply result yet for
// the newest push of the delivered state. A push that repeats a failed state
// keeps its hash, so the times decide for it.
func deliveredPushInFlight(status *v1alpha1.ControllerStatus) bool {
	applied := status.LastApplyResult
	return applied == nil || applied.Hash != status.DesiredStateHash ||
		applied.Timestamp.Before(status.LastDesiredPushAt)
}

// failedSections names the sections of ar that did not apply.
func failedSections(ar *v1alpha1.ApplyResult) []string {
	var failed []string
	if ar != nil {
		for _, s := range ar.Sections {
			if !s.OK {
				failed = append(failed, s.Name)
			}
		}
	}
	return failed
}

// changeHoldsSleep reports whether a change keeps an idle controller awake.
// A wake keeps a change that waits for an approval, a rollout pause, or a wave
// out of the pod. While such a change is held, the operator delivers no
// desired state to the new mite, so no build that Varroa sends can start. An
// approval of a pending restart also needs an awake controller. A push in
// flight applies before the sleep.
// pluginsInstalled is false for a pending plugin roll and for a plugin set
// that this pass could not compare.
func changeHoldsSleep(status *v1alpha1.ControllerStatus, mode v1alpha1.ReconciliationMode, contentHash string, pluginsInstalled bool) bool {
	if status.PendingRestart != nil || (mode != v1alpha1.ReconciliationModeAutomatic && !pluginsInstalled) {
		return true
	}
	return status.DesiredContentHash != contentHash || deliveredPushInFlight(status)
}

// tenantHomesHash answers a stable hash of a desired state's tenant home
// entries. The entries are sorted by tenant, then slot, then role.
// encoding/json sorts each JobHomes map and quotes every string, so a
// control byte in a value cannot shift a field boundary.
func tenantHomesHash(homes []*mitev1.TenantHomes) string {
	if len(homes) == 0 {
		return ""
	}
	sorted := make([]*mitev1.TenantHomes, len(homes))
	copy(sorted, homes)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Tenant != sorted[j].Tenant {
			return sorted[i].Tenant < sorted[j].Tenant
		}
		if sorted[i].Slot != sorted[j].Slot {
			return sorted[i].Slot < sorted[j].Slot
		}
		return sorted[i].Role < sorted[j].Role
	})
	b, err := json.Marshal(sorted)
	if err != nil {
		return ""
	}
	return sha256Hex(b)
}

func sha256Hex(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	h := sha256.New()
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// cascContentHash returns a deterministic hash of the CASC ConfigMap payload
// (the same key/value pairs written to the casc ConfigMap: realm.yaml,
// config.yaml, and, when RBAC is federated, rbac.yaml). encoding/json sorts
// map[string]string keys and escapes values unambiguously, so two distinct
// payloads can never encode identically the way a delimiter-joined
// concatenation could (e.g. {"a":"x\x00b\x00y"} vs {"a":"x","b":"y"}).
func cascContentHash(data map[string]string) string {
	b, err := json.Marshal(data)
	if err != nil {
		// Marshal of a map[string]string cannot fail; guarded only so a
		// future change to data's type can't turn this into a panic.
		return ""
	}
	return sha256Hex(b)
}

// bundleIdentOf returns the resolved bundle identity for a sibling controller.
//
// It is effectiveBundleRef under another name, and must stay that way: siblings
// on the starter bundle share an identity with each other, so a fleet of
// zero-config Controllers coordinates through the same wave gate as any other
// fleet. Special-casing a nil ref here would silently exempt them.
func (r *Reconciler) bundleIdentOf(s *v1alpha1.Controller) bundleIdentity {
	return r.effectiveBundleRef(s)
}

// siblingHealthyOn reports whether s is healthy on targetBundleHash:
// same AppliedBundleHash, every bundle section of the last apply applied,
// and fresh mite heartbeat. A refused rbac section does not hold later waves.
func siblingHealthyOn(s *v1alpha1.Controller, targetBundleHash string) bool {
	if s.Status.AppliedBundleHash != targetBundleHash {
		return false
	}
	if !bundleSectionsApplied(s.Status.LastApplyResult) {
		return false
	}
	ms := s.Status.MiteStatus
	if ms == nil || !ms.Connected || ms.LastSeen == nil {
		return false
	}
	return time.Since(ms.LastSeen.Time) <= staleMiteThreshold
}

// waveGateCleared returns cleared=true when every earlier-wave sibling that is
// Connected or rolls its plugins is healthy on targetBundleHash. waitingOn lists
// "namespace/name" of the siblings that are NOT yet healthy.
func (r *Reconciler) waveGateCleared(ctx context.Context, cr *v1alpha1.Controller, ident bundleIdentity, myWave int, targetBundleHash string) (cleared bool, waitingOn []string, err error) {
	sibs, err := crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
	if err != nil {
		return false, nil, err
	}
	for _, s := range sibs {
		if s.Namespace == cr.Namespace && s.Name == cr.Name {
			continue
		}
		if r.bundleIdentOf(s) != ident {
			continue
		}
		sWave := 0
		if s.Spec.ReconciliationPolicy != nil {
			sWave = s.Spec.ReconciliationPolicy.RolloutWave
		}
		if sWave >= myWave {
			continue
		}
		if s.Status.Phase != v1alpha1.ControllerPhaseConnected && !rollsPluginsTo(s, targetBundleHash) {
			continue
		}
		if !siblingHealthyOn(s, targetBundleHash) {
			waitingOn = append(waitingOn, s.Namespace+"/"+s.Name)
		}
	}
	sort.Strings(waitingOn)
	return len(waitingOn) == 0, waitingOn, nil
}

// stripAuthorizationStrategy removes the jenkins.authorizationStrategy key
// from a JCasC YAML document. Varroa owns the authorization strategy and
// injects it separately via RbacYaml; any authorizationStrategy carried by
// the bundle must not reach Jenkins.
func stripAuthorizationStrategy(yamlDoc string) string {
	if yamlDoc == "" {
		return ""
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlDoc), &doc); err != nil {
		return yamlDoc
	}
	jenkins, ok := doc["jenkins"].(map[string]any)
	if !ok {
		return yamlDoc // nothing to strip
	}
	if _, has := jenkins["authorizationStrategy"]; !has {
		return yamlDoc // nothing to strip
	}
	delete(jenkins, "authorizationStrategy")
	if len(jenkins) == 0 {
		delete(doc, "jenkins")
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return yamlDoc
	}
	return string(out)
}

// injectProjectNamingStrategy ensures jenkins.projectNamingStrategy is set
// to "roleBased" in the JCasC YAML. This enforces item/folder role patterns
// at job-create time. If the key is already set by the bundle it is
// overwritten (Varroa owns authz).
func injectProjectNamingStrategy(yamlDoc string) string {
	if yamlDoc == "" {
		return ""
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlDoc), &doc); err != nil {
		return yamlDoc
	}
	jenkins, ok := doc["jenkins"].(map[string]any)
	if !ok {
		jenkins = make(map[string]any)
		doc["jenkins"] = jenkins
	}
	jenkins["projectNamingStrategy"] = map[string]any{
		"roleBased": map[string]any{
			"forceExistingJobs": false,
		},
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return yamlDoc
	}
	return string(out)
}

// emitOperatorEvent emits an activity event with source "operator".
func (r *Reconciler) emitOperatorEvent(eventType string, cr *v1alpha1.Controller, message string, reason string) {
	if r.activityPublisher == nil {
		return
	}
	r.activityPublisher.Publish(activity.Event{
		Type:       eventType,
		Source:     "operator",
		Controller: cr.Name,
		Namespace:  cr.Namespace,
		Message:    message,
		Reason:     reason,
	})
}

// emitPodDeletedEvent emits the operator activity event of a pod delete that
// the operator made. See podDeletedEvent.
func (r *Reconciler) emitPodDeletedEvent(eventType string, cr *v1alpha1.Controller, message, reason, instance string) {
	if r.activityPublisher == nil {
		return
	}
	r.activityPublisher.Publish(podDeletedEvent(eventType, cr.Namespace, cr.Name, message, reason, instance))
}

// podDeletedEvent builds the operator activity event of a pod delete that the
// operator made to the Jenkins pod of the controller namespace/name. instance
// is the metadata.uid of the deleted pod. The record store matches it with
// the owning instance of an interrupted run, and copies reason onto that run
// as the cause of its end. reason must therefore be one condition reason
// word, never free text: a tenant reader reads the run. The severity is
// fixed, so Normalize never reads a word such as JenkinsBootFailed as an
// error token.
func podDeletedEvent(eventType, namespace, name, message, reason, instance string) activity.Event {
	return activity.Event{
		Type:       eventType,
		Source:     "operator",
		Severity:   "info",
		Controller: name,
		Namespace:  namespace,
		Message:    message,
		Reason:     reason,
		Instance:   instance,
	}
}

// phaseEventReason returns the cause of a stream-loss phase change: the
// MiteConnected message. Other phase changes carry no reason.
func phaseEventReason(cr *v1alpha1.Controller, oldPhase v1alpha1.ControllerPhase) string {
	if oldPhase != v1alpha1.ControllerPhaseConnected || cr.Status.Phase != v1alpha1.ControllerPhaseRunning || !isStreamLost(cr) {
		return ""
	}
	return findCondition(cr.Status.Conditions, v1alpha1.ConditionMiteConnected).Message
}

// emitPhaseEvent emits a phase transition event plus any associated
// provisioning lifecycle events (started, completed, failed).
func (r *Reconciler) emitPhaseEvent(cr *v1alpha1.Controller, oldPhase v1alpha1.ControllerPhase) {
	newPhase := cr.Status.Phase
	if r.activityPublisher == nil {
		return
	}

	// Phase transition event (source: mite, same as existing phase events).
	event := activity.Event{
		Type:       "phase",
		Source:     "mite",
		Controller: cr.Name,
		Namespace:  cr.Namespace,
		Message:    "phase changed from " + string(oldPhase) + " to " + string(newPhase),
		Phase:      string(newPhase),
		Reason:     phaseEventReason(cr, oldPhase),
	}
	if event.Reason != "" {
		// A fixed severity keeps Normalize from reading the cause text.
		event.Severity = "warning"
	}
	r.activityPublisher.Publish(event)

	// Emit provisioning lifecycle events.
	if oldPhase == v1alpha1.ControllerPhasePending && newPhase == v1alpha1.ControllerPhaseProvisioning {
		r.emitOperatorEvent("provisioning.started", cr, "provisioning started", "")
	}
	if oldPhase == v1alpha1.ControllerPhaseProvisioning && newPhase == v1alpha1.ControllerPhaseRunning {
		r.emitOperatorEvent("provisioning.completed", cr, "provisioning completed", "")
	}
	if newPhase == v1alpha1.ControllerPhaseFailed {
		reason := "provisioning failed"
		msg := "provisioning failed"
		if len(cr.Status.Conditions) > 0 {
			latest := cr.Status.Conditions[len(cr.Status.Conditions)-1]
			if latest.Message != "" {
				reason = latest.Message
				msg = latest.Message
			}
		}
		r.emitOperatorEvent("provisioning.failed", cr, msg, reason)
	}
}

// generateRealmDocument returns a JCasC YAML document that selects
// VarroaSecurityRealm using the varroaMiteAuth symbol.  Values use
// JCasC ${ENV} interpolation so the realm picks up the OIDC issuer and
// claim names from the environment variables set on the Jenkins container.
func generateRealmDocument() string {
	return `jenkins:
  securityRealm:
    varroaMiteAuth:
      oidcIssuer: "${VARROA_OIDC_ISSUER}"
      localIssuer: "${VARROA_LOCAL_ISSUER:-}"
      userClaimNames: "${VARROA_OIDC_USER_CLAIM}"
      groupClaimNames: "${VARROA_OIDC_GROUP_CLAIM}"
`
}

// hibernationIgnoreRegex extracts the activity ignore regex from the
// hibernation spec, or returns "" if not configured.
func hibernationIgnoreRegex(spec *v1alpha1.HibernationSpec) string {
	if spec != nil {
		return spec.ActivityIgnoreRegex
	}
	return ""
}

// mintWakeToken generates a wake token if needed per D5:
// when (hibernation.enabled OR status.hibernated) AND currentToken == ""
// AND the controller is not a cell, a 128-bit crypto/rand hex token is
// returned. Otherwise returns "". isCell is a separate flag, never derived
// from spec: a cell may legally carry hibernation.enabled=true while the
// operator ignores it (design D16), so the exclusion must test the cell
// role directly.
func mintWakeToken(spec *v1alpha1.HibernationSpec, hibernated bool, currentToken string, isCell bool) (string, error) {
	if isCell {
		return "", nil
	}
	needed := (spec != nil && spec.Enabled) || hibernated
	if !needed || currentToken != "" {
		return "", nil
	}
	token := make([]byte, 16) // 128 bits
	if _, err := rand.Read(token); err != nil {
		return "", fmt.Errorf("generate wake token: %w", err)
	}
	return hex.EncodeToString(token), nil
}

// shouldHibernate evaluates whether a controller should be hibernated,
// per D5. Returns (true, lastActivityAt) when all gates pass, or
// (false, lastActivityAt) when any gate fails.
//
// Gates (all must pass):
//  1. Hibernation spec is enabled
//  2. Grace period has elapsed since last activity
//  3. No running builds
//  4. No queued items
//  5. Gauges are not stale (received within 5 minutes)
//  6. The controller is not a cell
//
// lastActivityAt is the max of three sources per D5:
// last_http_activity_unix, last_event_unix, and the Ready condition's
// lastTransitionTime for entering Connected.
func shouldHibernate(cr *v1alpha1.Controller, gauges *mitev1.IdleGauges, receivedAt, now time.Time) (bool, time.Time) {
	// Gate 6: a cell never hibernates. It keeps nothing on disk, so a
	// hibernate-then-wake cycle loses every tenant's in-flight state and
	// every rehydratable projection (design D16).
	if isCellController(cr) {
		return false, time.Time{}
	}
	// Gate 1: Hibernation must be enabled.
	if cr.Spec.Hibernation == nil || !cr.Spec.Hibernation.Enabled {
		return false, time.Time{}
	}

	// Gate 5: Gauges must not be stale (within 5 minutes).
	if receivedAt.IsZero() || now.Sub(receivedAt) > 5*time.Minute {
		return false, time.Time{}
	}

	// Compute lastActivityAt per D5: max of three sources.
	var lastActivity time.Time
	if gauges.LastHttpActivityUnix > 0 {
		t := time.Unix(gauges.LastHttpActivityUnix, 0)
		if t.After(lastActivity) {
			lastActivity = t
		}
	}
	if gauges.LastEventUnix > 0 {
		t := time.Unix(gauges.LastEventUnix, 0)
		if t.After(lastActivity) {
			lastActivity = t
		}
	}
	// Connect-time floor: never park a controller before the grace period has
	// elapsed since it *last* entered Connected, even with zero activity gauges
	// (avoids instant-parking a freshly-provisioned or just-woken controller
	// before anyone has touched it). The Ready/JenkinsHealthy condition's
	// LastTransitionTime tracks the most recent Connected transition (setCondition
	// stamps it on transition and it is persisted each reconcile), so a woken
	// controller measures grace from the wake, not its first-ever connect.
	// FirstConnectedAt is a stable fallback if the condition is somehow absent.
	floor := time.Time{}
	for _, c := range cr.Status.Conditions {
		if c.Type == v1alpha1.ConditionReady && c.Status == metav1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			floor = c.LastTransitionTime.Time
			break
		}
	}
	if floor.IsZero() && cr.Status.FirstConnectedAt != nil {
		floor = cr.Status.FirstConnectedAt.Time
	}
	if floor.After(lastActivity) {
		lastActivity = floor
	}

	// Gate 2: Grace period must have elapsed.
	gracePeriod := time.Duration(cr.Spec.Hibernation.GracePeriodMinutes) * time.Minute
	if now.Sub(lastActivity) < gracePeriod {
		return false, lastActivity
	}

	// Gate 3: No running builds.
	if gauges.RunningBuilds > 0 {
		return false, lastActivity
	}

	// Gate 4: No queued items.
	if gauges.QueueLength > 0 {
		return false, lastActivity
	}

	return true, lastActivity
}

// cascConfigMapName returns the name of the per-controller CASC ConfigMap.
func cascConfigMapName(prefix string) string {
	return prefix + "-casc"
}

// ---------------------------------------------------------------------------
// Plugin inventory classification
// ---------------------------------------------------------------------------

// classifyPluginInventory reads the raw plugin inventory from the transport,
// classifies it against the declared set and bootstrap root, projects the
// bounded summary onto cr.Status.PluginInventory, sets the
// PluginInventoryDrift condition, and persists the full result to the read
// model (invc/ KV key).
func (r *Reconciler) classifyPluginInventory(ctx context.Context, cr *v1alpha1.Controller, coreSet []pluginlock.PluginEntry, desiredLines []string) {
	ns, name := cr.Namespace, cr.Name
	key := ns + "/" + name

	// Read raw inventory from transport.
	rawInv := r.miteTransport.PluginInventory(ns, name)

	// Freshness check.
	hbHash, _ := r.miteTransport.InstalledPluginsHash(ns, name)
	fresh := plugininv.HashRecognised(hbHash) && rawInv != nil && !rawInv.CollectionFailed &&
		rawInv.InstalledPluginsHash == hbHash

	// If fresh, classify. Otherwise retain last-known rows.
	var class plugininv.Classification
	var inv *plugininv.Inventory
	var stale bool
	if fresh {
		// Build the plugininv.Inventory from the proto form.
		inv = protoToInventory(rawInv)

		// Build declared plugins from managedPluginLines.
		declared := buildDeclaredPlugins(desiredLines, cr, coreSet)

		// Get bootstrap root.
		boot, bootMatched := pluginlock.Bootstrap(cr.Spec.Version)
		bootRoot := ""
		if len(boot) > 0 {
			bootRoot = boot[0].ArtifactID
		}
		bootMembers := make([]string, 0, len(boot)-1)
		for i := 1; i < len(boot); i++ {
			bootMembers = append(bootMembers, boot[i].ArtifactID)
		}

		class = plugininv.Classify(plugininv.Inputs{
			Inventory:        *inv,
			Declared:         declared,
			BootstrapRoot:    bootRoot,
			BootstrapMembers: bootMembers,
			BootstrapMatched: bootMatched,
		})
		stale = false
	} else {
		stale = true
		// Try to retain last-known classification rows.
		if prior, ok := r.miteTransport.PluginClassification(ns, name); ok && prior != nil {
			class.Plugins = pluginClassifiedToInternal(prior.Plugins)
			class.Total = prior.Envelope.Total
			class.Counts = prior.Envelope.Counts
			class.BootstrapApproximate = prior.Envelope.BootstrapApproximate
			for _, a := range prior.Advisories {
				class.Advisories = append(class.Advisories, plugininv.Advisory{
					Code: a.Code, Plugin: a.Plugin, Dependency: a.Dependency,
					Min: a.Min, Version: a.Version,
				})
			}
		}
	}

	// Determine degraded from source.
	degraded := rawInv != nil && rawInv.Source == "filesystem"

	// Project bounded summary to status.
	now := metav1Now()
	statusInv := &v1alpha1.PluginInventoryStatus{
		Hash:                 hbHash,
		ObservedAt:           &now,
		Source:               "",
		Stale:                stale,
		Degraded:             degraded,
		BootstrapApproximate: class.BootstrapApproximate,
		OptionalEdgesDropped: rawInv != nil && rawInv.OptionalEdgesDropped,
		Truncated:            rawInv != nil && rawInv.Truncated,
		Total:                class.Total,
		Counts:               class.Counts,
	}
	if rawInv != nil {
		statusInv.Source = rawInv.Source
		if rawInv.CollectedAt != "" {
			if t, err := time.Parse(time.RFC3339, rawInv.CollectedAt); err == nil {
				statusInv.CollectedAt = &metav1.Time{Time: t}
			}
		}
	}

	// Build capped drift and version-drift lists.
	// Class 6 before class 5, then by name.
	const maxDrift = 50
	var driftOrder []string
	for _, p := range class.Plugins {
		if p.Class == plugininv.ClassUnmanaged || p.Class == plugininv.ClassOptionalDependency {
			driftOrder = append(driftOrder, p.Name)
		}
	}
	// Sort: class 6 before class 5, then name.
	classOrder := map[string]int{plugininv.ClassUnmanaged: 0, plugininv.ClassOptionalDependency: 1}
	sort.Slice(driftOrder, func(i, j int) bool {
		pi := findPlugin(class.Plugins, driftOrder[i])
		pj := findPlugin(class.Plugins, driftOrder[j])
		if pi == nil || pj == nil {
			return driftOrder[i] < driftOrder[j]
		}
		ci, cj := classOrder[pi.Class], classOrder[pj.Class]
		if ci != cj {
			return ci < cj
		}
		return pi.Name < pj.Name
	})
	for i, pName := range driftOrder {
		if i >= maxDrift {
			statusInv.DriftTruncated = true
			break
		}
		p := findPlugin(class.Plugins, pName)
		if p == nil {
			continue
		}
		statusInv.Drift = append(statusInv.Drift, v1alpha1.PluginInventoryDriftEntry{
			Name:    p.Name,
			Version: p.Version,
			Class:   p.Class,
		})
	}

	// Version drift for class-2 only.
	for _, p := range class.Plugins {
		if p.Class != plugininv.ClassDeclared || p.VersionVerdict == plugininv.VerdictMatch || p.VersionVerdict == "" {
			continue
		}
		if len(statusInv.VersionDrift) >= maxDrift {
			statusInv.DriftTruncated = true
			break
		}
		statusInv.VersionDrift = append(statusInv.VersionDrift, v1alpha1.PluginInventoryDriftEntry{
			Name:    p.Name,
			Version: p.Version,
			Class:   p.Class,
			Verdict: p.VersionVerdict,
		})
	}

	// Carry forward PendingCollect only while the inventory is still stale. A
	// non-stale inventory means the collect landed, so retaining the marker
	// would publish an in-flight command that has already completed.
	//
	// The 60s deadline stays the backstop for a collect that failed or never
	// reported, and it is deliberately NOT cleared on failure: it doubles as
	// the retry backoff. Clearing it the moment a failure came back would
	// reissue COLLECT_PLUGIN_INVENTORY on every reconcile tick against a
	// controller that is already failing to collect.
	if stale && cr.Status.PluginInventory != nil && cr.Status.PluginInventory.PendingCollect != nil {
		pc := cr.Status.PluginInventory.PendingCollect
		if time.Since(pc.IssuedAt.Time) < 60*time.Second {
			statusInv.PendingCollect = pc
		}
	}

	cr.Status.PluginInventory = statusInv

	// Set PluginInventoryDrift condition.
	// Order is load-bearing: any state where the dependency closure cannot be
	// confirmed (degraded, truncated, all-edges-dropped, optional-edges-dropped)
	// must suppress the drift condition BEFORE the unmanaged-count test, or a
	// fresh filesystem inventory with an unmanaged plugin would report as
	// actionable drift when the closure cannot be verified.
	unmanagedCount := class.Counts[plugininv.ClassUnmanaged]
	indeterminate := degraded ||
		(rawInv != nil && rawInv.Truncated) ||
		(rawInv != nil && rawInv.AllEdgesDropped) ||
		(rawInv != nil && rawInv.OptionalEdgesDropped)

	condStatus, condReason, condMsg := pluginDriftCondition(
		stale, indeterminate, unmanagedCount)
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionPluginInventoryDrift,
		Status:  condStatus,
		Reason:  condReason,
		Message: condMsg,
	})

	// Self-healing: issue COLLECT_PLUGIN_INVENTORY when stale but heartbeat
	// carries a recognised hash and no command is already in flight.
	if stale && plugininv.HashRecognised(hbHash) && statusInv.PendingCollect == nil {
		id := fmt.Sprintf("collect-plugin-inventory-%s-%d", cr.Name, time.Now().UnixNano())
		err := r.miteTransport.SendImperative(ctx, ns, name, &mitev1.ImperativeCommand{
			CommandId:   id,
			Type:        mitev1.CommandTypeCollectPluginInventory,
			DeadlineSec: 60,
		})
		if err == nil {
			statusInv.PendingCollect = &v1alpha1.PendingCollect{
				CommandID: id,
				IssuedAt:  *statusInv.ObservedAt,
			}
			cr.Status.PluginInventory = statusInv
		} else {
			r.Logger.Warn("failed to issue COLLECT_PLUGIN_INVENTORY",
				"controller", key, "error", err)
		}
	}

	// Persist full classification to read model (invc/), only when envelope changed.
	if inv != nil && fresh {
		r.persistClassification(ns, name, inv, &class, statusInv)
	} else if stale {
		r.persistStaleClassification(ns, name, statusInv)
	}
}

// persistClassification writes the full classification to the invc/ KV key.
func (r *Reconciler) persistClassification(ns, name string, _ *plugininv.Inventory, class *plugininv.Classification, statusInv *v1alpha1.PluginInventoryStatus) {
	env := transport.ClassifiedEnvelope{
		Hash:                 statusInv.Hash,
		Source:               statusInv.Source,
		Stale:                statusInv.Stale,
		Degraded:             statusInv.Degraded,
		BootstrapApproximate: statusInv.BootstrapApproximate,
		OptionalEdgesDropped: statusInv.OptionalEdgesDropped,
		Truncated:            statusInv.Truncated,
		Total:                statusInv.Total,
		Counts:               statusInv.Counts,
		DriftTruncated:       statusInv.DriftTruncated,
	}
	if statusInv.CollectedAt != nil {
		env.CollectedAt = statusInv.CollectedAt.Time
	}
	if statusInv.ObservedAt != nil {
		env.ObservedAt = statusInv.ObservedAt.Time
	}

	plugins := make([]transport.ClassifiedPlugin, 0, len(class.Plugins))
	for _, p := range class.Plugins {
		plugins = append(plugins, transport.ClassifiedPlugin{
			Name:           p.Name,
			Version:        p.Version,
			Class:          p.Class,
			DeclaredBy:     p.DeclaredBy,
			Contributors:   p.Contributors,
			ImpliedBy:      p.ImpliedBy,
			VersionVerdict: p.VersionVerdict,
			Enabled:        triToLabel(p.Enabled),
			Detached:       triToLabel(p.Detached),
			Bundled:        triToLabel(p.Bundled),
		})
	}
	advisories := make([]transport.Advisory, 0, len(class.Advisories))
	for _, a := range class.Advisories {
		advisories = append(advisories, transport.Advisory{
			Code: a.Code, Plugin: a.Plugin, Dependency: a.Dependency,
			Min: a.Min, Version: a.Version,
		})
	}

	// Compare against last stored; skip write if nothing changed. The envelope
	// alone is NOT sufficient: editing the controller's declared plugin set or
	// its composed bundle reclassifies provenance, contributors, version
	// verdicts and advisories while the installed inventory — and therefore
	// every envelope field, including the hash and counts — stays identical.
	// Comparing only the envelope would leave invc/ serving stale provenance.
	if prior, ok := r.miteTransport.PluginClassification(ns, name); ok && prior != nil {
		if classificationUnchanged(env, plugins, advisories, prior) {
			return
		}
	}

	_ = r.miteTransport.PutPluginClassification(context.Background(), ns, name, &transport.ClassifiedInventory{
		Envelope:   env,
		Plugins:    plugins,
		Advisories: advisories,
	})
}

// persistStaleClassification updates only the envelope of the stored classification
// when the inventory is stale, retaining prior plugin rows verbatim.
func (r *Reconciler) persistStaleClassification(ns, name string, statusInv *v1alpha1.PluginInventoryStatus) {
	prior, ok := r.miteTransport.PluginClassification(ns, name)
	if !ok || prior == nil {
		return // No prior record, nothing to retain.
	}

	env := transport.ClassifiedEnvelope{
		Hash:                 statusInv.Hash,
		Source:               statusInv.Source,
		Stale:                statusInv.Stale,
		Degraded:             statusInv.Degraded,
		BootstrapApproximate: statusInv.BootstrapApproximate,
		OptionalEdgesDropped: statusInv.OptionalEdgesDropped,
		Truncated:            statusInv.Truncated,
		Total:                statusInv.Total,
		Counts:               statusInv.Counts,
		DriftTruncated:       statusInv.DriftTruncated,
	}
	if statusInv.CollectedAt != nil {
		env.CollectedAt = statusInv.CollectedAt.Time
	}
	if statusInv.ObservedAt != nil {
		env.ObservedAt = statusInv.ObservedAt.Time
	}

	if envelopesEqual(env, prior.Envelope) {
		return
	}

	_ = r.miteTransport.PutPluginClassification(context.Background(), ns, name, &transport.ClassifiedInventory{
		Envelope:   env,
		Plugins:    prior.Plugins,
		Advisories: prior.Advisories,
	})
}

// envelopesEqual compares two ClassifiedEnvelope values for equality.
// classificationUnchanged reports whether a freshly built classification is
// identical to the stored one, across the envelope AND the classified rows and
// advisories it summarizes.
func classificationUnchanged(env transport.ClassifiedEnvelope, plugins []transport.ClassifiedPlugin, advisories []transport.Advisory, prior *transport.ClassifiedInventory) bool {
	if !envelopesEqual(env, prior.Envelope) {
		return false
	}
	if len(plugins) != len(prior.Plugins) || len(advisories) != len(prior.Advisories) {
		return false
	}
	for i := range plugins {
		if !classifiedPluginsEqual(plugins[i], prior.Plugins[i]) {
			return false
		}
	}
	for i := range advisories {
		if advisories[i] != prior.Advisories[i] {
			return false
		}
	}
	return true
}

// classifiedPluginsEqual compares two classified rows field by field. Both
// slice fields are order-significant: their producers emit them sorted, so a
// difference in order is a real difference in output.
func classifiedPluginsEqual(a, b transport.ClassifiedPlugin) bool {
	if a.Name != b.Name || a.Version != b.Version || a.Class != b.Class ||
		a.DeclaredBy != b.DeclaredBy || a.VersionVerdict != b.VersionVerdict ||
		a.Enabled != b.Enabled || a.Detached != b.Detached || a.Bundled != b.Bundled {
		return false
	}
	return stringsEqual(a.Contributors, b.Contributors) && stringsEqual(a.ImpliedBy, b.ImpliedBy)
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ObservedAt is deliberately NOT compared: it is restamped to time.Now() on
// every Connected reconcile, so including it made this function always report
// "changed" and the change-triggered write contract degenerate into a write on
// every tick. CollectedAt still participates — that one is the mite's own
// collection timestamp and only moves on a real recollection.
func envelopesEqual(a, b transport.ClassifiedEnvelope) bool {
	if a.Hash != b.Hash || a.Source != b.Source || a.Stale != b.Stale ||
		a.Degraded != b.Degraded || a.BootstrapApproximate != b.BootstrapApproximate ||
		a.OptionalEdgesDropped != b.OptionalEdgesDropped || a.Truncated != b.Truncated ||
		a.Total != b.Total || a.DriftTruncated != b.DriftTruncated ||
		!a.CollectedAt.Equal(b.CollectedAt) {
		return false
	}
	if len(a.Counts) != len(b.Counts) {
		return false
	}
	for k, v := range a.Counts {
		if b.Counts[k] != v {
			return false
		}
	}
	return true
}

// protoToInventory converts a mitev1.PluginInventory to plugininv.Inventory.
func protoToInventory(pi *mitev1.PluginInventory) *plugininv.Inventory {
	inv := &plugininv.Inventory{
		Source:           pi.Source,
		CollectionFailed: pi.CollectionFailed,
		CollectionError:  pi.CollectionError,
	}
	if pi.CollectedAt != "" {
		if t, err := time.Parse(time.RFC3339, pi.CollectedAt); err == nil {
			inv.CollectedAt = t
		}
	}
	for _, ip := range pi.Plugins {
		rec := plugininv.Record{
			Name:     ip.Name,
			Version:  ip.Version,
			Enabled:  stringToTri(ip.Enabled),
			Detached: stringToTri(ip.Detached),
			Bundled:  stringToTri(ip.Bundled),
		}
		for _, d := range ip.Deps {
			rec.Deps = append(rec.Deps, plugininv.Dep{
				Name: d.Name, Min: d.Min, Optional: d.Optional,
			})
		}
		inv.Records = append(inv.Records, rec)
	}
	return inv
}

// buildDeclaredPlugins converts managedPluginLines output to DeclaredPlugin slice.
func buildDeclaredPlugins(lines []string, cr *v1alpha1.Controller, coreSet []pluginlock.PluginEntry) []plugininv.DeclaredPlugin {
	coreIDs := make(map[string]bool, len(coreSet))
	for _, e := range coreSet {
		coreIDs[e.ArtifactID] = true
	}

	hasPluginSpec := cr.Spec.PluginSpec != nil && len(cr.Spec.PluginSpec.Entries) > 0

	out := make([]plugininv.DeclaredPlugin, 0, len(lines))
	for _, line := range lines {
		parts := strings.SplitN(line, ":", 2)
		name := parts[0]
		version := ""
		if len(parts) > 1 {
			version = parts[1]
		}

		tier := plugininv.DeclaredByBundle
		if coreIDs[name] {
			tier = plugininv.DeclaredByCore
		} else if hasPluginSpec {
			tier = plugininv.DeclaredByControllerSpec
		}

		out = append(out, plugininv.DeclaredPlugin{
			Name:    name,
			Version: version,
			Tier:    tier,
		})
	}
	return out
}

// findPlugin finds a ClassifiedPlugin by name.
func findPlugin(plugins []plugininv.ClassifiedPlugin, name string) *plugininv.ClassifiedPlugin {
	for i := range plugins {
		if plugins[i].Name == name {
			return &plugins[i]
		}
	}
	return nil
}

// pluginClassifiedToInternal converts transport.ClassifiedPlugin to plugininv.ClassifiedPlugin.
func pluginClassifiedToInternal(plugins []transport.ClassifiedPlugin) []plugininv.ClassifiedPlugin {
	out := make([]plugininv.ClassifiedPlugin, len(plugins))
	for i, p := range plugins {
		out[i] = plugininv.ClassifiedPlugin{
			Name:           p.Name,
			Version:        p.Version,
			Class:          p.Class,
			DeclaredBy:     p.DeclaredBy,
			Contributors:   p.Contributors,
			ImpliedBy:      p.ImpliedBy,
			VersionVerdict: p.VersionVerdict,
			Enabled:        labelToTri(p.Enabled),
			Detached:       labelToTri(p.Detached),
			Bundled:        labelToTri(p.Bundled),
		}
	}
	return out
}

// triToLabel converts a plugininv.Tri to a string label.
func triToLabel(t plugininv.Tri) string {
	switch t {
	case plugininv.TriTrue:
		return "true"
	case plugininv.TriFalse:
		return "false"
	default:
		return ""
	}
}

// stringToTri converts a proto string flag to plugininv.Tri.
func stringToTri(s string) plugininv.Tri {
	switch s {
	case "true":
		return plugininv.TriTrue
	case "false":
		return plugininv.TriFalse
	default:
		return plugininv.TriUnknown
	}
}

// labelToTri converts a transport label to plugininv.Tri.
func labelToTri(s string) plugininv.Tri {
	switch s {
	case "true":
		return plugininv.TriTrue
	case "false":
		return plugininv.TriFalse
	default:
		return plugininv.TriUnknown
	}
}

// pluginDriftCondition returns the status, reason, and message for the
// PluginInventoryDrift condition, given the stale/indeterminate flags
// and the unmanaged plugin count. Extracted as a pure function for table testing.
func pluginDriftCondition(stale, indeterminate bool, unmanagedCount int) (metav1.ConditionStatus, string, string) {
	switch {
	case stale:
		return metav1.ConditionFalse,
			v1alpha1.ReasonStale,
			"inventory is stale; mite disconnected, collection failed, or read model lost"
	case indeterminate:
		return metav1.ConditionFalse,
			v1alpha1.ReasonIndeterminate,
			"inventory is indeterminate (degraded source, truncated, or edges dropped); drift cannot be confirmed"
	case unmanagedCount > 0:
		return metav1.ConditionTrue,
			"UnmanagedPlugins",
			fmt.Sprintf("%d unmanaged plugin(s) installed", unmanagedCount)
	default:
		return metav1.ConditionFalse,
			v1alpha1.ReasonNoDrift,
			"no unmanaged plugins detected"
	}
}

// clearMiteConnection marks the mite as disconnected on a controller that is
// being powered off. Stopped/Hibernated scale the StatefulSet to 0, so the mite
// stream drops without ever reaching the Connected-phase status writer that
// owns these fields — leaving the last observed values pinned as live. Only the
// two liveness fields are reset; every other MiteStatus field (version, image,
// timestamps, cert expiry) is a historical observation and is preserved.
//
// JenkinsHealth is set to "unreachable" rather than cleared: it is an
// omitempty field, so an empty string is dropped from the status merge patch
// and the stale value would survive on the server.
func clearMiteConnection(cr *v1alpha1.Controller) {
	// MiteStreamDegraded describes a live connection being starved, so it stops
	// being meaningful the moment the mite is gone. Only handleConnected
	// reconciles it, and Stopped/Hibernated controllers never reach that path —
	// a stale True would otherwise persist for as long as they stay powered off.
	cr.Status.Conditions = removeConditionByType(cr.Status.Conditions,
		v1alpha1.ConditionMiteStreamDegraded)
	if cr.Status.MiteStatus == nil {
		return
	}
	cr.Status.MiteStatus.Connected = false
	cr.Status.MiteStatus.JenkinsHealth = "unreachable"
}
