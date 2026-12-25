package api

import (
	"context"
	"log/slog"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/ldap"
	"github.com/varroaci/varroa-jenkins/internal/auth/local"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitesrv "github.com/varroaci/varroa-jenkins/internal/mite"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// Dependencies holds the shared dependencies for API handlers.
type Dependencies struct {
	Client controller.ResourceClient
	Store  crdstore.Backend // generic CRD store
	// Controllers serves local Controller lists from the BFF informer cache.
	// Nil lists through Store. Use LocalControllers, not this field, to read.
	Controllers  ControllerLister
	CRClient     client.Client // controller-runtime client for read-only CRD operations
	Authorizer   *Authorizer
	MiteRegistry transport.Transport
	Auth         auth.Provider

	// JenkinsTokenSigner mints per-caller and operator Jenkins tokens. The BFF exits at start without it, so a nil value occurs only in a test Deps.
	JenkinsTokenSigner *mitesrv.MiteTokenSigner

	// Local is set in local auth mode and when local accounts run beside
	// OIDC; nil otherwise.
	Local *local.Provider
	// LDAP is set in ldap auth mode; nil otherwise.
	LDAP         *ldap.Provider
	KeyVerifier  *apikey.Verifier
	TicketIssuer *auth.TicketIssuer
	Broadcaster  sse.EventSource
	// RunFanout carries live run notifications to the tenant run stream. It is
	// nil in tests that do not exercise that stream.
	RunFanout         sse.RunEventSource
	LogBuffer         *logbuffer.LogBuffer
	Logger            *slog.Logger
	OperatorNamespace string
	ManagedNamespaces string // raw MANAGED_NAMESPACES value; "" ⇒ cluster-wide mode
	ActivityPublisher activity.EventSink
	Backfill          activity.Backfill
	Reconciler        controller.ReconcilerAPI
	IdentityConfig    IdentityConfig
	ObsNormalizer     *ObservatoryNormalizer // observability normalizer (may be nil)
	ObsBackends       BackendIntegrationProvider
	// DashboardHost is the hostname serving the dashboard; empty disables the path-mode host-equality check.
	DashboardHost string

	// DashboardURL is the externally-reachable dashboard origin, used for
	// post_logout_redirect_uri and the mite banner back-link.
	DashboardURL string

	// OIDCStateSecret is the HMAC-SHA256 signing key for the oidc_state cookie.
	// Must be at least 32 bytes in OIDC mode. Empty in non-OIDC modes.
	OIDCStateSecret []byte

	// SecureCookies controls whether cookies set Secure flag. False only for
	// explicitly validated HTTP local-development dashboard URLs.
	SecureCookies bool

	// Brood is the multi-cluster controller CRUD router (§4).
	// May be nil in tests that don't need multi-cluster operations.
	Brood Brood

	// BusConn is the NATS bus connection, used by the hibernation handler
	// to publish webhook payloads and wake commands.
	BusConn *bus.Conn

	// BroodOps is the cross-cluster brood operation fan-out component (§6).
	// May be nil in tests that don't need brood operation fan-out.
	BroodOps BroodOps

	// BroodSchedules is the per-cluster brood schedule CRUD component.
	// May be nil in tests that don't need brood schedule operations.
	BroodSchedules BroodSchedules

	// ConfigBrood is the multi-cluster config CRUD router (add-remote-config-authoring).
	// May be nil in tests that don't need config operations.
	ConfigBrood ConfigBrood

	// FleetPluginInventory reads the classified per-controller plugin inventory
	// from T2.1's invc/ read model. May be nil in tests or when the transport
	// does not yet carry the classified accessor.
	FleetPluginInventory FleetPluginInventory

	// UpdateCenterInventory provides access to the update center's plugin
	// inventory; may be nil in tests or when VARROA_UPDATE_CENTER_URL is unset.
	UpdateCenterInventory UpdateCenterInventory

	// UpdateCenterUploader relays an authenticated plugin upload to the update
	// center; may be nil in tests or when VARROA_UPDATE_CENTER_URL or
	// VARROA_UPDATE_CENTER_IMPORT_TOKEN is unset.
	UpdateCenterUploader UpdateCenterUploader

	// VersionProfileReconciler re-materializes a JenkinsVersionProfile's
	// derived plugin-set ConfigMap synchronously, in-request, during
	// candidate promotion. May be nil in tests that don't exercise
	// promotion.
	VersionProfileReconciler *controller.JenkinsVersionProfileReconciler

	// FleetLockReleaser asks the recorder to force-release a releasing
	// fleet lock. Nil when the record store is off, so the release route
	// answers 503.
	FleetLockReleaser FleetLockReleaser

	// RunNotePoster asks the recorder to write a run or job note. Nil when
	// the record store or the bus is off, so the note write answers 503.
	RunNotePoster RunNotePoster

	// RunDismisser asks the recorder to dismiss or restore a failed run.
	// Nil when the record store or the bus is off, so the dismiss answers
	// 503.
	RunDismisser RunDismisser

	// RunNoteDismisser asks the recorder to hide or restore one run note.
	// Nil when the record store or the bus is off, so the dismiss answers
	// 503.
	RunNoteDismisser RunNoteDismisser

	// TenantAgents is the cached view of the TenantAgent, Tenant, and CatalogSource
	// objects. Nil turns the Tenant agent tools off.
	TenantAgents TenantAgentSource
	// ForgeRelay sends forge checks, reads, pull requests, and issues to the
	// operator of a cluster. Nil turns the forge-backed routes and tools off.
	ForgeRelay ForgeRelay
	// ForgePermission reads the repository permission of a forge user for
	// the tenant door's comment check. Nil refuses every comment trigger.
	ForgePermission ForgePermissionChecker
	// WebhookEnqueuer queues a signed tenant webhook through the recorder.
	WebhookEnqueuer WebhookEnqueuer
	// CoreCluster names the core cluster. It answers every forge request of a
	// Tenant agent. The tenant door asks the cluster that holds the Tenant.
	CoreCluster string

	// RecordStore reads build records the recorder wrote. Nil when
	// VARROA_RECORDSTORE_DSN is unset, so a handler on this surface must
	// check for nil before use.
	RecordStore recordstore.Reader

	// Assistant is the assistant runtime. Nil turns every assistant route off.
	Assistant *AssistantRuntime

	// AgentTasks is the feature signal of agent tasks, from
	// VARROA_AGENT_TASKS. Each route of the feature registers only when it is
	// true. GET /features answers it in both states.
	AgentTasks bool
	// SecretsEngine is the feature signal of the secrets engine, from
	// VARROA_SECRETS_ENGINE. Each route of the feature registers only when it
	// is true. GET /features answers it in both states.
	SecretsEngine bool
	// SecretsEngines returns the cached SecretsEngine objects. The two identity
	// routes need no session, so they never call the API server. Nil, or a cache
	// with no object, gives 503 on both.
	SecretsEngines func() []*v1alpha1.SecretsEngine
	// AgentTaskSource is the cached view of the AgentTask and Tenant objects.
	// A route of the feature answers 503 when it is nil or has not synced.
	AgentTaskSource AgentTaskSource
	// AgentTaskRelay sends the task writes to the operator. A write route
	// answers 503 when it is nil.
	AgentTaskRelay AgentTaskRelay
	// AgentTaskStart publishes a start request on the start stream. The run route
	// and the webhook door answer 503 when it is nil.
	AgentTaskStart func(ctx context.Context, r startreq.StartRequest) error
	// AgentTaskConflict publishes a conflict check on the start stream.
	AgentTaskConflict func(ctx context.Context, c startreq.ConflictCheck) error
	// TaskRun reads the session row and the snapshot of an agent task run. The
	// task gate of the MCP server refuses each call of a task session when it is
	// nil or fails.
	TaskRun func(ctx context.Context, sessionID string) (agent.Session, snapshot.Snapshot, error)
	// AgentTaskOptions holds the limits and the host rules of a task spec, from
	// validate.OptionsFromEnv. The zero value refuses each explicit limit.
	AgentTaskOptions validate.Options
	// AgentTaskProbeCanaryHost is the host that a probe run must not reach, from
	// VARROA_AGENT_TASKS_PROBE_CANARY_HOST. Empty turns that check off.
	AgentTaskProbeCanaryHost string
	// AgentTaskBundles keeps the git bundles of the runs. The bundle route answers
	// 503 without it.
	AgentTaskBundles AgentTaskBundles
	// AgentTaskMaxBundleBytes is the maximum size of one bundle.
	AgentTaskMaxBundleBytes int64

	// RecordStoreRunRetention is the store-wide runs window, from
	// VARROA_RETENTION_RUNS. It caps every tenant and job window. Zero
	// means the 365d default.
	RecordStoreRunRetention time.Duration

	// BlobStore reads a run's console log and artifact bytes. Nil when
	// VARROA_BLOBSTORE_URL is unset, so a handler on the log or artifact
	// path must check for nil before use.
	BlobStore blob.Store

	// TenantResolver maps a pipelines {tenant} URL segment onto record-store
	// tenants. Nil in tests that do not exercise the pipelines surface.
	TenantResolver TenantResolver

	// RunnerTokenIndex resolves a runner door token to its Runner name
	// (design D7). Rebuilt from the BFF's own Runner watch. Nil in tests
	// that do not exercise the agent WebSocket door; the door answers 401
	// for every token when it is nil.
	RunnerTokenIndex *RunnerTokenIndex

	// CellMaxTenants is the chart's cells.maxTenantsPerCell value, from
	// VARROA_CELLS_MAX_TENANTS. It is the second tier of the effective
	// tenant cap the cell usage reads report. Zero when the variable is
	// missing or is not a whole number.
	CellMaxTenants int

	// JenkinsUpstream is the state of the Jenkins upstream metadata host,
	// from VARROA_JENKINS_UPSTREAM_URL. The zero value means the built-in
	// host, the same rule as an absent env var.
	JenkinsUpstream controller.JenkinsUpstreamState

	// MCPOAuth is the effective OAuth state of the MCP endpoint. GET
	// /api/v1/auth-config answers it as mcpOAuth.
	MCPOAuth bool

	// OAuthAdmin reads and decides the consent requests of MCP OAuth. It is
	// nil while OAuth is off, and each OAuth route of this router then
	// answers 404 before any other step.
	OAuthAdmin OAuthAdmin
}

// OAuthAdmin is the part of the OAuth server that the consent and
// management routes call. Each write is at the revision of a read.
type OAuthAdmin interface {
	// GetRequest reads a consent request from the stream leader and gives its
	// revision. A missing request, or an ID of another form, gives
	// store.ErrNotFound. A request that the library completed has the state
	// "used".
	GetRequest(ctx context.Context, id string) (store.RequestView, uint64, error)
	// BindRequest binds the request to owner at revision rev and gives the
	// new revision. A lost write gives store.ErrConflict.
	BindRequest(ctx context.Context, id, owner string, rev uint64) (uint64, error)
	// Decide writes the decision at revision rev. A lost write gives
	// store.ErrConflict.
	Decide(ctx context.Context, id string, d store.Decision, rev uint64) error
	// ListGrantsByOwner gives each grant under the owner hash of owner,
	// revoked and expired grants included. Each caller filters, also on the
	// stored owner: another owner can have the same owner hash.
	ListGrantsByOwner(ctx context.Context, owner string) ([]store.GrantRecord, error)
	// RevokeGrant revokes the grant with the key key. A missing grant gives
	// store.ErrNotFound. A fifth lost write gives store.ErrRevokeConflict and
	// leaves the grant unchanged.
	RevokeGrant(ctx context.Context, key, reason, actor string) error
	OAuthUserRevoker
	// ListClients gives the pending and the active dynamic clients, the
	// static clients, and the metadata document clients that live grants
	// name.
	ListClients(ctx context.Context) ([]OAuthClientView, error)
	// DeleteClient deletes the client whose key is key and revokes each of
	// its grants. It gives store.ErrNotFound, store.ErrStaticClient, or
	// store.ErrRevokeConflict.
	DeleteClient(ctx context.Context, key, actor string) error
}

// OAuthUserRevoker revokes the OAuth grants of a User object. DeleteUser
// takes it, and it may be nil while OAuth is off.
type OAuthUserRevoker interface {
	// RevokeUser revokes each live grant whose User UID is the UID of user,
	// under each owner key that user names. An ldap grant stays. The first
	// error stops it, and a repeat revokes the rest.
	RevokeUser(ctx context.Context, user *v1alpha1.User, reason, actor string) error
}

// OAuthClientView is one OAuth client of the client list. Key is the first
// 32 hex characters of the SHA-256 of the client ID. Kind is dynamic,
// static, or metadataDocument. State is pending, active, or static.
// GrantCount counts the live grants of the client.
type OAuthClientView struct {
	Key        string
	ID         string
	Name       string
	Kind       string
	State      string
	CreatedAt  time.Time
	LastUsedAt time.Time
	GrantCount int
}

// IdentityConfig holds the identity/OIDC configuration surfaced to the admin
// identity-settings endpoint. The client secret is never included.
type IdentityConfig struct {
	Mode         string   // "oidc", "local", or "ldap"
	Issuer       string   // OIDC issuer URL
	ClientID     string   // OIDC client ID
	Scopes       []string // OIDC scopes
	CookieDomain string   // cookie domain for varroa_token
	DefaultRead  bool     // global default-read flag
	// LocalAccounts is true when declared local accounts sign in beside a
	// primary OIDC provider.
	LocalAccounts bool
}

// LocalAccountsOn reports whether local accounts exist on this release:
// local mode, or local accounts beside OIDC.
func (c IdentityConfig) LocalAccountsOn() bool {
	return c.Mode == string(auth.AuthModeLocal) || c.LocalAccounts
}
