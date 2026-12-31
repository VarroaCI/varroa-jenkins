// Mite is the Varroa sidecar agent that runs alongside Jenkins.
// It connects to the Varroa server via gRPC, sends heartbeats and
// state snapshots, and executes desired-state commands (JCasC config,
// plugin installation, RBAC updates).
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/ca"
	"github.com/varroaci/varroa-jenkins/internal/hibernation"
	"github.com/varroaci/varroa-jenkins/internal/jenkins"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/plugininv"
	"github.com/varroaci/varroa-jenkins/internal/secretredact"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
	"github.com/varroaci/varroa-jenkins/internal/triggerwait"
)

const (
	jenkinsHome   = "/var/jenkins_home"
	varroaMiteDir = "/var/jenkins_home/varroa-mite"
	bootstrapDir  = "/var/run/varroa/bootstrap"

	bootstrapTokenFile = "token"

	// lastAppliedHashName is the marker file recording the last successfully
	// applied desired-state hash. The mite gates subsequent pushes on this
	// value to avoid re-applying unchanged desired state (convergence gate).
	lastAppliedHashName = "last-applied-hash"

	// managedItemsName is the items engine's managed-items cache, kept under miteDir.
	managedItemsName = "managed-items.json"

	// defaultDrainMarkerPath is the default path for the drain-done marker
	// shared between the mite and jenkins containers via the varroa-run emptyDir.
	defaultDrainMarkerPath = "/var/run/varroa/run/drain.done"
)

// Config holds the configuration for a mite agent.
type Config struct {
	VarroaEndpoint string
	BootstrapFile  string
	JenkinsURL     string
	ControllerName string
	Namespace      string
	CAPEM          string

	// CellInstance is the pod UID (VARROA_POD_UID). It rides RegisterRequest
	// and every ClaimRequest, so the gateway's registration state and the
	// mite's own claims name the same instance.
	CellInstance string
}

// Agent is the mite sidecar agent that runs alongside a Jenkins instance.
// It connects to the Varroa server, streams state, and applies desired-state
// commands.
type Agent struct {
	cfg     Config
	metrics miteMetrics
	// conn and client belong to the run loop. Only the run loop reads or
	// writes them; every other goroutine reaches the gateway through sess.
	conn   *grpc.ClientConn
	client mitev1.MiteClient
	// sess is the live command-stream session, or nil between sessions.
	// sendMu guards it. Only the run loop replaces it.
	sess   *miteSession
	sendMu sync.Mutex
	cert   *tls.Certificate
	certMu sync.Mutex // guards cert (renewal loop vs. connect())
	// managedItemsMu serializes every read-modify-write of managed-items.json.
	// A reconnect can start a new command worker while the old one still
	// saves an apply, so the worker mailbox alone does not order these writes.
	managedItemsMu    sync.Mutex
	keypair           ed25519.PrivateKey
	version           string
	heartbeatInterval time.Duration
	Logger            *slog.Logger

	// miteDir is the base directory for mite state (identity, convergence markers,
	// managed-items cache). Defaults to varroaMiteDir; overridable in tests.
	miteDir string

	// jenkinsHomeDir is the root the rehydration section writes under.
	// Defaults to jenkinsHome; overridable in tests.
	jenkinsHomeDir string

	// Cached Jenkins health, updated by the health-probe goroutine and read
	// by the heartbeat goroutine. Guarded by healthMu because the probe and
	// heartbeat run concurrently.
	healthMu      sync.Mutex
	lastHealth    string
	lastHealthVer string

	// Mite Jenkins token (in-memory, refreshed by operator via desired state).
	jenkinsTokenMu  sync.Mutex
	jenkinsToken    string
	jenkinsTokenExp int64

	// Long-lived Jenkins client — created once and reused across all
	// operations so the session cookie and CSRF crumb persist.
	jenkinsClient   *jenkins.Client
	jenkinsClientMu sync.Mutex

	// tokenWaiters holds refresh callers waiting for a qualifying TokenGrant.
	// Each waiter records the baseline expiry it observed so stale grants
	// do not incorrectly unblock a caller that needs a fresher token.
	tokenWaitersMu sync.Mutex
	tokenWaiters   []*tokenWaiter

	// Idle-defer state and drain-timeout cache. Written by processCommands
	// (on desired-state arrival) and the commandWorker (during idle defer),
	// read by sendHeartbeats (snapshot). Guarded by deferMu.
	deferMu                sync.Mutex
	applyDeferred          bool
	deferReason            string
	deferDeadline          time.Time
	deferHash              string
	appliedDrainTimeoutSec int64

	// stopping is set when the termination drain starts. A cell refuses a
	// fresh webhook replay while it stops, because a build that Jenkins
	// queues during the drain dies with the pod before it claims its number.
	stopping atomic.Bool

	// drainMarkerPath is the path to the drain-done marker file written by
	// drainForTermination and polled by the jenkins preStop. Overridable in
	// tests via t.TempDir().
	drainMarkerPath string

	// Live-drift fingerprint state. Written by processCommands (on command
	// arrival) and the fingerprint ticker; read by sendHeartbeats (snapshot).
	// Guarded by deferMu (same mutex as idle-defer — snapshot reads both).
	liveFingerprintIntervalSec int64
	latestDesiredStateHash     string
	liveConfigHash             string
	liveDrift                  bool

	// idleGauges holds the IdleGauges of the last successful activity poll
	// until one heartbeat takes them. startActivityPoller sets it, and
	// sendHeartbeats takes it. The gateway stamps gauges with the arrival
	// time of their heartbeat, and the operator rejects old gauges by that
	// stamp. A second send would therefore make an old count look new. Nil
	// means no new poll result: the heartbeat then omits the idle field and
	// never sends zeroed gauges.
	idleGauges atomic.Pointer[mitev1.IdleGauges]

	// pluginInventory caches the last successfully-collected plugin inventory.
	// Set by the collection goroutine; read by sendHeartbeats (hash) and the
	// push path. Nil before the first successful collection.
	pluginInventory atomic.Pointer[plugininv.Inventory]

	// pluginInventoryMu guards the last-pushed marker so hash comparisons
	// and push decisions do not race between the collector and the heartbeat.
	pluginInventoryMu sync.Mutex
	// lastPushedHash is the hash of the last inventory successfully pushed.
	lastPushedHash string
	// lastPushedSource is the source of the last inventory successfully pushed.
	lastPushedSource string
	// lastPushedFailed is the collection-failed state of the last pushed inventory.
	lastPushedFailed bool
	// lastPushTime is when the last inventory push completed successfully.
	lastPushTime time.Time
	// pushOnCollect is set by the COLLECT_PLUGIN_INVENTORY command to force an
	// unconditional push after the next collection.
	pushOnCollect bool

	// Job-schedule poll/send state (D8). jobScheduleSet is the last
	// successfully polled set; a failed poll leaves it unchanged.
	// jobScheduleSetSeq counts successful polls, and
	// jobScheduleSetEarliest is the earliest cron occurrence of the
	// cached set. jobScheduleLastSentHash, jobScheduleLastSendTime,
	// jobScheduleLastSentSeq, and jobScheduleLastSentEarliest track what
	// was last attached to an outgoing StateSnapshot.
	// jobScheduleForceSend is set on every stream (re)connect and cleared
	// by the next attach, so the first snapshot after a reconnect carries
	// the set even when its hash is unchanged. jobScheduleInterval,
	// jobScheduleMinInterval, jobScheduleRetryBase, and
	// jobScheduleResendAfter are the poll cadence bounds, the retry
	// backoff start, and the send-timer, overridable in tests. Guarded by
	// jobScheduleMu because the poller and the snapshot goroutines run
	// concurrently.
	jobScheduleMu               sync.Mutex
	jobScheduleSet              *mitev1.JobScheduleSet
	jobScheduleSetSeq           uint64
	jobScheduleSetEarliest      time.Time
	jobScheduleLastSentHash     string
	jobScheduleLastSendTime     time.Time
	jobScheduleLastSentSeq      uint64
	jobScheduleLastSentEarliest time.Time
	jobScheduleForceSend        bool
	jobScheduleInterval         time.Duration
	jobScheduleMinInterval      time.Duration
	jobScheduleRetryBase        time.Duration
	jobScheduleResendAfter      time.Duration

	// scriptApprovalSet is the newest pending script-signature set the
	// plugin answered, carried on every snapshot of a cell. It is nil
	// before the first successful poll. scriptApprovalInterval is the poll
	// cadence, overridable in tests. Guarded by scriptApprovalMu.
	scriptApprovalMu       sync.Mutex
	scriptApprovalSet      *mitev1.PendingSignatureSet
	scriptApprovalInterval time.Duration

	// jobScheduleExportOpen is the export gate. It opens after an apply
	// in this process succeeds for the items section. A convergence
	// marker on disk also opens it. It never closes again.
	// jobSchedulePollNow wakes the poller at once when the gate opens.
	jobScheduleExportOpen atomic.Bool
	jobSchedulePollNow    chan struct{}

	// Job-branch inventory state. It shares jobScheduleMu and the
	// export gate. jobBranchSet is the last polled set. The last-sent hash,
	// the last send time, and the force flag track the send gate.
	jobBranchSet          *mitev1.JobBranchSet
	jobBranchLastSentHash string
	jobBranchLastSendTime time.Time
	jobBranchForceSend    bool
	// branchScanFastUntil ends the window in which the poller uses its
	// minimum interval, so a requested scan reaches the export sooner.
	branchScanFastUntil time.Time
	// jobBranchPolledAt is the start of the last branch-inventory poll.
	// jobBranchWakePending is true while a wake of noteStartedJob waits for
	// the next poll.
	jobBranchPolledAt    time.Time
	jobBranchWakePending bool

	// tenantHomes caches the tenant_homes field of the newest applied
	// desired state. The loopback route GET /v1/homes serves it. The mite
	// computes no home: the recorder is the only writer of the map and
	// the operator is the only carrier. Nil before the first apply that
	// carries the field, which the route answers as an empty list.
	tenantHomes atomic.Pointer[[]*mitev1.TenantHomes]

	// --- Loopback listener state (D7/D8): the co-located Jenkins plugin
	// talks to the mite over 127.0.0.1 for build events and run claims.

	// loopbackTokenDir is the directory that holds the loopback bearer
	// token file. Defaults to loopbackTokenDirDefault; overridable in tests.
	loopbackTokenDir string
	// loopbackPort is the explicit listener port. A negative value (the
	// NewAgent default) means "read MITE_LOOPBACK_PORT, else 9095"; zero
	// asks the OS for a free port, which tests use to avoid collisions.
	loopbackPort int
	// loopbackToken is the random bearer token generated at start.
	loopbackToken    string
	loopbackServer   *http.Server
	loopbackListener net.Listener

	// claimTimeout is the mite's wait budget for a ClaimResponse. Read from
	// MITE_CLAIM_TIMEOUT_MS at Run() time; overridable directly in tests.
	claimTimeout time.Duration

	// claimWaiters correlates an in-flight /v1/claim call with the
	// ClaimResponse that arrives on the command stream.
	claimWaiters *claimWaiterMap

	// eventRetention holds every forwarded, unacknowledged build event so a
	// reconnect can replay it. Bounded by VARROA_EVENT_RETAIN_BYTES.
	eventRetention *eventRetentionStore
	// replays remembers the webhook replays that Jenkins accepted, so a
	// resend of the same delivery posts nothing. See replay_ledger.go.
	replays *replayLedger

	// eventAcks buffers EventAck values read from the stream since the last
	// /v1/events response, so the plugin can release its spool.
	eventAcks *ackBuffer

	// logRetention holds every forwarded, unacknowledged console-log chunk
	// so a reconnect can replay it. Bounded by VARROA_MITE_LOG_RETAIN_BYTES.
	logRetention *logRetentionStore

	// crossTenantTimeout is the mite's wait budget for a
	// CrossTenantResponse (VARROA_CROSSTENANT_MITE_TIMEOUT_MS). NewAgent
	// sets the bare default; startLoopback re-resolves it from the
	// environment once a.Logger is set, so a malformed value or a clamp
	// reaches the real logger.
	crossTenantTimeout time.Duration

	// triggerReadyWait bounds the Jenkins readiness wait a TRIGGER_BUILD
	// command runs before its trigger call. A reconnecting cell receives
	// its queued triggers within one second, before its Jenkins accepts a
	// call. NewAgent sets triggerReadyWaitDefault.
	triggerReadyWait time.Duration

	// triggerNotFoundWait bounds the retry of a TRIGGER_BUILD call that
	// Jenkins answers with 404. The retry lasts while the cell applies the
	// desired state that creates the job. NewAgent sets
	// triggerNotFoundWaitDefault.
	triggerNotFoundWait time.Duration

	// triggerNotFoundRecheck is the interval between two trigger calls
	// that answer 404 while no desired state is pending. NewAgent sets
	// triggerNotFoundRecheckDefault.
	triggerNotFoundRecheck time.Duration

	// itemsAppliedC is the items gate. It closes once, which opens the
	// gate, when an items apply completed in this Jenkins boot. A trigger
	// waits for it, because a cell's emptyDir home holds no jobs until
	// the items apply. The gate never closes again in one process: a
	// Jenkins container restart keeps the pod's home and its jobs.
	itemsAppliedInit sync.Once
	itemsAppliedOnce sync.Once
	itemsAppliedC    chan struct{}

	// The tenant gate holds the tenants of the newest desired state that
	// reached the items step or returned converged. A new cell tenant has
	// no folder until the operator pushes a desired state that holds it,
	// but the recorder routes its triggers to the cell at once. A trigger
	// on a cell therefore also waits until its tenant is in this set.
	// Each apply replaces the set. tenantGateCell is the cell flag of
	// that desired state; with it false, the tenant gate does not apply.
	// tenantGateC closes, and is replaced, on each update.
	tenantGateMu    sync.Mutex
	tenantGateCell  bool
	tenantGateNames map[string]bool
	tenantGateC     chan struct{}

	// crossTenantSeq allocates each cross-tenant request its own numeric
	// id. The waiter map only needs uniqueness among currently open
	// requests, never across a restart, so a process-local counter is
	// enough.
	crossTenantSeq atomic.Uint64

	// crossTenantWaiters correlates an in-flight cross-tenant loopback
	// call with the CrossTenantResponse that arrives on the command
	// stream.
	crossTenantWaiters *crossTenantWaiterMap

	// runStateAcks holds the gateway's last answer for each run, so the
	// run-state route can name a refusal reason on that run's next post.
	runStateAcks *runStateAckStore

	// runStateSeq allocates each run-state fetch its own numeric id. The
	// waiter map only needs uniqueness among currently open fetches.
	runStateSeq atomic.Uint64

	// runStateWaiters correlates an in-flight fetch with the
	// run_state_response messages that arrive on the command stream.
	runStateWaiters *runStateWaiterMap

	// runStateAckWaiters correlates a chunk's post with its RunStateAck. A
	// restart-copy chunk and the final chunk of a mesh file wait on it.
	runStateAckWaiters *runStateAckWaiterMap

	// runStateAckWaitOverride replaces the derived run-state ack wait
	// in tests. Zero means the wait derives from claimTimeout.
	runStateAckWaitOverride time.Duration

	// secrets holds what the operator said about the secrets engine, and
	// openEngine makes the provider of its settings. A test replaces openEngine.
	secrets    secretsHolder
	openEngine func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error)
	// secretsNow is the clock of the kept values. A test replaces it.
	secretsNow func() time.Time
	// agentTasks holds an agentTasksState. The receive loop writes it, and the
	// task routes read it.
	agentTasks atomic.Int32
	// plugin holds what the plugin of the pod told this process, and
	// pluginWait is pluginRefreshWait. A test replaces the second.
	plugin     pluginNote
	pluginWait time.Duration
	// readSlots divides the reads of the engine between the tenants.
	readSlots *readSlots
	slotNote  slotNote
	// secretEvents says which activity events of the reads went out.
	secretEvents secretEventLog
	// slotWait and loopbackWrite are miteSlotWait and loopbackWriteTimeout,
	// overridable in tests.
	slotWait      time.Duration
	loopbackWrite time.Duration
	// identitySeq numbers the identity requests, and identityWaiters gives each
	// reply of the stream to its request.
	identitySeq     atomic.Uint64
	identityWaiters *identityWaiterMap

	// localJenkinsURL replaces localJenkinsURLDefault in tests. A test sets
	// the URL of its own stub server, which listens on a free port.
	localJenkinsURL string
}

// runStateAckWaitOrDefault returns how long an acked run-state chunk waits
// for its ack.
func (a *Agent) runStateAckWaitOrDefault() time.Duration {
	if a.runStateAckWaitOverride > 0 {
		return a.runStateAckWaitOverride
	}
	return runStateAckWaitFor(a.claimTimeout)
}

// localJenkinsURLDefault is the base URL of the Jenkins process in the
// mite's own pod.
const localJenkinsURLDefault = "http://localhost:8080"

// localJenkinsBase returns the base URL of the Jenkins process in this pod.
// The webhook replay, the tail control, the load-build call, and the
// adopt-node call post to it. An empty localJenkinsURL means
// localJenkinsURLDefault.
func (a *Agent) localJenkinsBase() string {
	if a.localJenkinsURL != "" {
		return a.localJenkinsURL
	}
	return localJenkinsURLDefault
}

// identityState represents the agent's identity state during the bootstrap
// or reconnection flow.
type identityState struct {
	pubkey         ed25519.PublicKey
	bootstrapToken string
	isBootstrap    bool
}

// NewAgent creates a new mite agent with the given configuration. It
// creates the mite instruments on the "varroa-mite" meter of mp and returns
// an error when an instrument cannot be created.
func NewAgent(mp metric.MeterProvider, cfg Config) (*Agent, error) {
	metrics, err := newMiteMetrics(mp)
	if err != nil {
		return nil, err
	}
	return &Agent{
		cfg:                    cfg,
		metrics:                metrics,
		version:                version,
		heartbeatInterval:      15 * time.Second,
		jobScheduleInterval:    jobSchedulePollInterval,
		scriptApprovalInterval: scriptApprovalPollInterval,
		jobScheduleMinInterval: jobScheduleMinPollInterval,
		jobScheduleRetryBase:   jobScheduleRetryBackoff,
		jobScheduleResendAfter: jobScheduleResendInterval,
		jobSchedulePollNow:     make(chan struct{}, 1),
		miteDir:                varroaMiteDir,
		jenkinsHomeDir:         jenkinsHome,
		drainMarkerPath:        defaultDrainMarkerPath,
		loopbackTokenDir:       loopbackTokenDirDefault,
		loopbackPort:           -1, // sentinel: resolve from MITE_LOOPBACK_PORT/default at start
		claimTimeout:           claimTimeoutFromEnv(),
		claimWaiters:           newClaimWaiterMap(),
		eventRetention:         newEventRetentionStore(eventRetainBytesFromEnv()),
		replays:                newReplayLedger(time.Now),
		eventAcks:              newAckBuffer(),
		logRetention:           newLogRetentionStore(logRetainBytesFromEnv()),
		crossTenantTimeout:     defaultCrossTenantMiteTimeoutMS * time.Millisecond,
		triggerReadyWait:       triggerReadyWaitDefault,
		triggerNotFoundWait:    triggerNotFoundWaitDefault,
		triggerNotFoundRecheck: triggerNotFoundRecheckDefault,
		crossTenantWaiters:     newCrossTenantWaiterMap(),
		runStateAcks:           newRunStateAckStore(),
		runStateWaiters:        newRunStateWaiterMap(),
		runStateAckWaiters:     newRunStateAckWaiterMap(),
		openEngine:             providers.Open,
		secretsNow:             time.Now,
		slotWait:               miteSlotWait,
		pluginWait:             pluginRefreshWait,
		loopbackWrite:          loopbackWriteTimeout,
		readSlots:              newReadSlots(miteReadSlots, miteTenantReadSlots, miteResumeSlots, miteTenantResumeSlots),
		identityWaiters:        newIdentityWaiterMap(),
	}, nil
}

// lastAppliedHashPath returns the convergence-marker path rooted at miteDir.
func (a *Agent) lastAppliedHashPath() string {
	return filepath.Join(a.miteDir, lastAppliedHashName)
}

// managedItemsPath returns the items engine's managed-items cache path rooted at miteDir.
func (a *Agent) managedItemsPath() string { return filepath.Join(a.miteDir, managedItemsName) }

// writeDrainMarker creates/overwrites the drain-done marker file so the
// jenkins preStop can observe it and proceed. Best-effort: a warning is
// logged on failure but the error is not returned (the preStop will time
// out instead, which is bounded).
func (a *Agent) writeDrainMarker() {
	if err := os.WriteFile(a.drainMarkerPath, []byte("done\n"), 0644); err != nil {
		a.Logger.Warn("failed to write drain marker", "path", a.drainMarkerPath, "error", err)
	}
}

// removeDrainMarker removes a pre-existing drain-done marker, ignoring
// ENOENT. Called at mite startup so a stale marker from a prior crash
// does not short-circuit a real drain.
func (a *Agent) removeDrainMarker() {
	if err := os.Remove(a.drainMarkerPath); err != nil && !os.IsNotExist(err) {
		a.Logger.Warn("failed to remove stale drain marker", "path", a.drainMarkerPath, "error", err)
	}
}

// drainForTermination is the SIGTERM/SIGINT handler entry point. It
// authenticates with the cached JWT, quiet-downs Jenkins, waits for the
// builds that a restart breaks (up to the drain timeout), then writes the
// done-marker so the jenkins preStop can proceed. On any early-return
// path (no token, zero timeout, error) the deferred writeDrainMarker
// still fires so preStop is always released (design D2/D5).
func (a *Agent) drainForTermination() {
	defer a.writeDrainMarker() // D2: deferred at TOP, before any early return
	a.stopping.Store(true)

	token := a.currentJenkinsToken()
	timeoutSec := a.getAppliedDrainTimeoutSec()
	if token == "" || timeoutSec <= 0 {
		a.Logger.Info("termination drain skipped", "reason", "no token or zero timeout")
		return
	}

	// D6: fresh Background ctx (NOT root ctx), int64 secs -> Duration
	dctx, dcancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer dcancel()
	builds, err := a.drainBuilds(dctx, a.getJenkinsClient(), defaultDrainTiming)
	// D5/termination: do NOT CancelQuietDown, do NOT defer, regardless of the outcome
	if err != nil {
		a.Logger.Warn("termination drain ended before the builds did",
			"restart_blocking", builds.RestartBlocking, "running", builds.Running, "error", err)
		return // defer still writes marker
	}
	a.Logger.Info("termination drain complete", "running", builds.Running)
}

// Run executes the main agent loop: load/create identity once, then
// continuously connect to Varroa, stream commands, and reconnect on any
// failure. Returns only when ctx is cancelled or identity cannot be loaded.
func (a *Agent) Run(ctx context.Context) error {
	id, err := a.loadOrCreateIdentity(ctx)
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}

	a.writeOperatorStatus(false)
	a.removeDrainMarker()

	// A failed loopback start (port in use, an unwritable token directory)
	// does not stop the agent: the gRPC command stream is the mite's primary
	// duty, and it keeps retrying below regardless.
	if err := a.startLoopback(ctx); err != nil {
		a.Logger.Error("loopback listener failed to start; build events and claims are unavailable", "error", err)
	}

	needsBootstrap := id.isBootstrap
	backoff := 5 * time.Second
	const maxBackoff = 2 * time.Minute

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := a.connect(ctx); err != nil {
			a.Logger.Warn("connect failed, retrying", "error", err, "retry", backoff)
			if !sleepContext(ctx, backoff) {
				return ctx.Err()
			}
			backoff = minDuration(backoff*2, maxBackoff)
			continue
		}

		if needsBootstrap {
			if err := a.register(ctx, id); err != nil {
				retry := backoff
				code := status.Code(err)
				unauthenticated := code == codes.Unauthenticated || code == codes.PermissionDenied
				if unauthenticated {
					// An invalid, expired, or already-consumed bootstrap
					// token is remedied server-side: the operator remints the
					// Secret on every not-yet-connected reconcile tick, and
					// for a replaced pod, and kubelet refreshes the mounted
					// file within about a minute. Poll on a short fixed
					// cadence instead of escalating to the network backoff,
					// and re-read the file so the retry presents the reminted
					// token rather than replaying the stale one read at
					// startup.
					retry = 30 * time.Second
				}
				a.Logger.Warn("register failed, retrying", "error", err, "retry", retry)
				_ = a.conn.Close()
				if !sleepContext(ctx, retry) {
					return ctx.Err()
				}
				if unauthenticated {
					if token, terr := a.readBootstrapToken(); terr == nil && token != "" {
						id.bootstrapToken = token
					}
				} else {
					backoff = minDuration(backoff*2, maxBackoff)
				}
				continue
			}
			_ = a.conn.Close()
			needsBootstrap = false
			if err := a.connect(ctx); err != nil {
				a.Logger.Warn("reconnect after bootstrap failed, retrying", "error", err, "retry", backoff)
				if !sleepContext(ctx, backoff) {
					return ctx.Err()
				}
				continue
			}
		}

		if err := a.openStream(ctx); err != nil {
			a.Logger.Warn("open stream failed, retrying", "error", err, "retry", backoff)
			_ = a.conn.Close()
			if !sleepContext(ctx, backoff) {
				return ctx.Err()
			}
			backoff = minDuration(backoff*2, maxBackoff)
			continue
		}

		// Connected — reset backoff and run the command loop.
		backoff = 5 * time.Second
		a.Logger.Info("stream connected")
		a.writeOperatorStatus(true)

		a.runSession(ctx)

		a.teardownSession()
		a.writeOperatorStatus(false)

		// Clear health state so the next heartbeat does not report
		// stale data from this session before the first probe completes.
		a.setHealth("", "")
		a.Logger.Warn("stream disconnected, reconnecting", "delay", backoff)
		if !sleepContext(ctx, backoff) {
			return ctx.Err()
		}
	}
}

// runSession runs the session that openStream installed, until its stream
// ends or ctx ends. Call it only from the run loop.
//
// The receive loop starts before the first send. The gateway answers each
// replayed event and log chunk with an ack. With no receive loop, those
// acks fill the flow-control window of the stream, the gateway then stops
// reading, and the replay send, which holds sendMu, waits with no bound.
func (a *Agent) runSession(ctx context.Context) {
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	// Wire the reactive refresh path: on session loss + token expiry,
	// the client triggers a refresh before re-establishing.
	a.getJenkinsClient().OnTokenExpired = func() {
		a.requestTokenRefresh(ctx)
	}

	// The run loop is the only writer of a.sess, so it reads it here
	// without sendMu.
	sess := a.sess

	// The end of the receive loop ends the session at once, as
	// teardownSession does: a startup send below can hold sendMu while
	// flow control stalls it, and only the connection close releases it.
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		a.processCommands(streamCtx)
		streamCancel()
		sess.closeConn()
	}()

	// Replay every retained build event and log chunk before anything
	// else uses the new stream, so a reconnect never lets a fresh
	// forward overtake one from before the disconnect.
	a.replayRetainedEvents()
	a.replayRetainedLogChunks()

	// The stream just (re)connected: the next job-schedule attach must
	// carry the last known set even if its hash is unchanged.
	a.markStreamReconnected()
	a.sendStateSnapshot(streamCtx)
	a.resendInventoryIfStale(streamCtx)

	go a.sendHeartbeats(streamCtx)
	go a.startTokenRefreshLoop(streamCtx)
	go a.startHealthProbe(streamCtx)
	go a.startObservabilityProbe(streamCtx)
	go a.startFingerprintTicker(streamCtx)
	go a.startActivityPoller(streamCtx)
	go a.startJobSchedulePoller(streamCtx)
	go a.startScriptApprovalPoller(streamCtx)
	go a.startPluginInventoryCollector(streamCtx)
	go a.startCertRenewalLoop(streamCtx, sess.client)

	<-recvDone
}

// sleepContext waits for d or until ctx is cancelled. Returns false if ctx
// was cancelled before the duration elapsed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// loadOrCreateIdentity loads an existing mTLS identity from disk, or creates
// a new one using a bootstrap token.
func (a *Agent) loadOrCreateIdentity(ctx context.Context) (*identityState, error) {
	// Try loading an existing identity from the persistent volume.
	if cert, key, ok := a.loadIdentity(); ok {
		a.cert = cert
		a.keypair = key

		// CA-trust gate: after a hive cluster's control plane is reinstalled,
		// the internal CA is regenerated, so an identity minted under the OLD CA
		// can never authenticate again — the gateway rejects the mTLS handshake
		// with "x509: certificate signed by unknown authority" and the mite loops
		// forever. Gate reuse on the saved leaf still chaining to the CURRENT CA
		// (VARROA_CA_PEM), not on expiry alone. When the CA PEM is unset
		// (defensive/legacy) fall back to the historical expiry-only behavior.
		if a.cfg.CAPEM != "" && !a.certTrustedByCurrentCA() {
			a.Logger.Warn("saved mite identity no longer trusted by current CA; discarding and re-bootstrapping")
			a.discardSavedIdentity()
		} else {
			// The leaf names the pod instance the gateway stamps on every
			// build event. A new pod is a new instance, so a leaf from the
			// previous pod would mark every completion foreign to the claim:
			// renew it with the existing keypair, which carries the current
			// instance, the same way an expired leaf renews.
			staleInstance := a.cfg.CellInstance != "" && a.cert.Leaf != nil &&
				ca.CellInstanceFromCert(a.cert.Leaf) != a.cfg.CellInstance
			if a.cert.Leaf != nil && time.Now().Before(a.cert.Leaf.NotAfter) && !staleInstance {
				return &identityState{isBootstrap: false}, nil
			}
			if staleInstance {
				a.Logger.Warn("saved mite identity names another pod instance; renewing with the existing keypair")
			}
			// Certificate expired or stale: attempt renewal with the existing keypair.
			if err := a.connect(ctx); err == nil {
				if err := a.renewWithExistingKeypair(ctx, a.client); err == nil {
					a.saveIdentity()
					return &identityState{isBootstrap: false}, nil
				}
			}
		}
	}

	// Bootstrap: generate a fresh keypair and read the bootstrap token.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	a.keypair = priv

	token, err := a.readBootstrapToken()
	if err != nil {
		return nil, err
	}

	return &identityState{
		pubkey:         pub,
		bootstrapToken: token,
		isBootstrap:    true,
	}, nil
}

// readBootstrapToken reads the mounted bootstrap token, preferring the
// canonical mount and falling back to the configured file path. It is called
// again before register retries, not just at startup: the operator remints the
// Secret when the token expires while the pod is still initializing, and a
// mite that keeps replaying the value it read at startup can never pick the
// reminted token up.
func (a *Agent) readBootstrapToken() (string, error) {
	tokenBytes, err := os.ReadFile(filepath.Join(bootstrapDir, bootstrapTokenFile))
	if err != nil {
		tokenBytes, err = os.ReadFile(a.cfg.BootstrapFile)
		if err != nil {
			return "", fmt.Errorf("read bootstrap token: %w", err)
		}
	}
	return strings.TrimSpace(string(tokenBytes)), nil
}

// loadIdentity reads the saved mTLS certificate and key from disk.
func (a *Agent) loadIdentity() (*tls.Certificate, ed25519.PrivateKey, bool) {
	certPEM, err := os.ReadFile(filepath.Join(a.miteDir, "cert.pem"))
	if err != nil {
		return nil, nil, false
	}
	keyPEM, err := os.ReadFile(filepath.Join(a.miteDir, "key.pem"))
	if err != nil {
		return nil, nil, false
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, false
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, nil, false
		}
		cert.Leaf = leaf
	}

	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, nil, false
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, false
	}
	key, ok := parsedKey.(ed25519.PrivateKey)
	if !ok {
		return nil, nil, false
	}
	return &cert, key, true
}

// certTrustedByCurrentCA reports whether the loaded leaf certificate chains to
// the current CA supplied via VARROA_CA_PEM (a.cfg.CAPEM). It reuses the same
// pool construction as bootstrapTLSConfig. Chain-of-trust is checked with
// ExtKeyUsageAny — the concern here is solely "does this leaf descend from the
// current CA root", independent of the leaf's client-auth EKU (a default
// VerifyOptions would require ServerAuth and reject the client cert).
func (a *Agent) certTrustedByCurrentCA() bool {
	a.certMu.Lock()
	cert := a.cert
	a.certMu.Unlock()
	if cert == nil || cert.Leaf == nil {
		return false
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(a.cfg.CAPEM)) {
		return false
	}
	_, err := cert.Leaf.Verify(x509.VerifyOptions{
		Roots:     pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	return err == nil
}

// discardSavedIdentity removes the persisted mTLS identity (cert/key/ca) from
// the mite state directory and clears the in-memory cert/keypair, so the caller
// falls through to a fresh bootstrap. Used when the saved identity no longer
// chains to the current CA (e.g. after a control-plane reinstall regenerated it).
func (a *Agent) discardSavedIdentity() {
	for _, f := range []string{"cert.pem", "key.pem", "ca.pem"} {
		if err := os.Remove(filepath.Join(a.miteDir, f)); err != nil && !os.IsNotExist(err) {
			a.Logger.Warn("failed to remove stale mite identity file", "file", f, "error", err)
		}
	}
	a.certMu.Lock()
	a.cert = nil
	a.certMu.Unlock()
	a.keypair = nil
}

// saveIdentity persists the mTLS certificate and key to the persistent volume.
func (a *Agent) saveIdentity() {
	if err := os.MkdirAll(a.miteDir, 0755); err != nil {
		a.Logger.Error("save identity: mkdir failed", "error", err)
		return
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Certificate[0]})

	keyBytes, err := x509.MarshalPKCS8PrivateKey(a.keypair)
	if err != nil {
		a.Logger.Error("save identity: marshal key failed", "error", err)
		return
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})

	if err := os.WriteFile(filepath.Join(a.miteDir, "cert.pem"), certPEM, 0600); err != nil {
		a.Logger.Error("save identity: write cert failed", "error", err)
	}
	if err := os.WriteFile(filepath.Join(a.miteDir, "key.pem"), keyPEM, 0600); err != nil {
		a.Logger.Error("save identity: write key failed", "error", err)
	}
}

// renewWithExistingKeypair attempts certificate renewal using an already
// authenticated connection.
func (a *Agent) renewWithExistingKeypair(ctx context.Context, client mitev1.MiteClient) error {
	pub := a.keypair.Public().(ed25519.PublicKey)
	req := &mitev1.RegisterRequest{
		ControllerName: a.cfg.ControllerName,
		Namespace:      a.cfg.Namespace,
		PublicKey:      []byte(pub),
		CellInstance:   a.cfg.CellInstance,
	}
	resp, err := client.Register(ctx, req)
	if err != nil {
		return err
	}
	return a.storeCertFromResponse(resp)
}

// register performs first-time registration with the Varroa server using
// a bootstrap token.
func (a *Agent) register(ctx context.Context, id *identityState) error {
	req := &mitev1.RegisterRequest{
		ControllerName: a.cfg.ControllerName,
		Namespace:      a.cfg.Namespace,
		BootstrapToken: id.bootstrapToken,
		PublicKey:      []byte(id.pubkey),
		CellInstance:   a.cfg.CellInstance,
	}
	resp, err := a.client.Register(ctx, req)
	if err != nil {
		return err
	}
	return a.storeCertFromResponse(resp)
}

// storeCertFromResponse parses the certificate and key from a registration
// response and persists them to disk.
func (a *Agent) storeCertFromResponse(resp *mitev1.RegisterResponse) error {
	// Marshal the ed25519 private key to PKCS8 PEM format.
	keyBytes, err := x509.MarshalPKCS8PrivateKey(a.keypair)
	if err != nil {
		return fmt.Errorf("marshal key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})

	cert, err := tls.X509KeyPair([]byte(resp.CertificatePem), keyPEM)
	if err != nil {
		return fmt.Errorf("load certificate: %w", err)
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse certificate: %w", err)
	}
	cert.Leaf = leaf
	a.certMu.Lock()
	a.cert = &cert
	a.certMu.Unlock()

	// Save the CA certificate to disk for future connections.
	if err := os.MkdirAll(a.miteDir, 0755); err != nil {
		a.Logger.Error("store cert: mkdir failed", "error", err)
	}
	if err := os.WriteFile(filepath.Join(a.miteDir, "ca.pem"), []byte(resp.CaPem), 0600); err != nil {
		a.Logger.Error("store cert: write ca.pem failed", "error", err)
	}

	a.saveIdentity()
	return nil
}

// connect establishes a gRPC connection to the Varroa server. If a client
// certificate is available, it uses mTLS; otherwise it uses the bootstrap
// TLS config (CA-verified if VARROA_CA_PEM is set, skip-verify fallback).
func (a *Agent) connect(_ context.Context) error {
	var dialOpts []grpc.DialOption

	a.certMu.Lock()
	cert := a.cert
	a.certMu.Unlock()

	if cert != nil {
		pool := x509.NewCertPool()
		caPEM, err := os.ReadFile(filepath.Join(a.miteDir, "ca.pem"))
		if err != nil {
			return fmt.Errorf("read CA: %w", err)
		}
		if !pool.AppendCertsFromPEM(caPEM) {
			return fmt.Errorf("failed to parse CA certificate")
		}
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{*cert},
			RootCAs:      pool,
			MinVersion:   tls.VersionTLS13,
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	} else {
		tlsCfg, err := a.bootstrapTLSConfig()
		if err != nil {
			return err
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	}

	if !telemetry.Disabled() {
		dialOpts = append(dialOpts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	}
	dialOpts = append(dialOpts,
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
	)

	conn, err := grpc.NewClient(a.cfg.VarroaEndpoint, dialOpts...)
	if err != nil {
		return err
	}
	a.conn = conn
	a.client = mitev1.NewMiteClient(conn)
	return nil
}

// bootstrapTLSConfig builds the TLS configuration for the bootstrap (no client
// cert) phase. It requires the gateway CA PEM (VARROA_CA_PEM) and verifies the
// gateway server certificate against it. It is fail-closed: with no CA PEM it
// returns an error rather than connecting insecurely, so a misconfigured pod stalls
// in the connect retry loop instead of trusting an unauthenticated gateway.
func (a *Agent) bootstrapTLSConfig() (*tls.Config, error) {
	if a.cfg.CAPEM == "" {
		return nil, fmt.Errorf("refusing insecure bootstrap: VARROA_CA_PEM is unset (set it to the gateway CA PEM)")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(a.cfg.CAPEM)) {
		return nil, fmt.Errorf("failed to parse bootstrap CA certificate from VARROA_CA_PEM")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}, nil
}

// openStream opens the bidirectional command stream and sends the initial
// hello message.
func (a *Agent) openStream(ctx context.Context) error {
	stream, err := a.client.CommandStream(ctx)
	if err != nil {
		return err
	}

	hello := &mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_Hello{
			Hello: &mitev1.Hello{
				ControllerName: a.cfg.ControllerName,
				Namespace:      a.cfg.Namespace,
				Version:        a.version,
			},
		},
	}
	if err := stream.Send(hello); err != nil {
		return err
	}
	a.installSession(&miteSession{stream: stream, conn: a.conn, client: a.client})
	return nil
}

// miteSession pairs one command stream with the connection and the client
// that carry it. A send error on the stream closes this session's own
// connection, never the connection of a later session.
type miteSession struct {
	stream mitev1.Mite_CommandStreamClient
	conn   *grpc.ClientConn
	client mitev1.MiteClient
}

// closeConn closes the session's connection. A nil connection is a no-op.
func (s *miteSession) closeConn() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

// installSession makes s the live session under sendMu.
func (a *Agent) installSession(s *miteSession) {
	a.sendMu.Lock()
	a.sess = s
	a.sendMu.Unlock()
}

// teardownSession ends the session at the end of a run-loop pass. It
// closes the connection before endSession takes sendMu: a send that flow
// control stalls holds sendMu, and only the close unblocks it. It clears
// the session before the next connect, so a late sender gets
// errStreamNotConnected and never closes a later connection. Call it only
// from the run loop.
func (a *Agent) teardownSession() {
	_ = a.conn.Close()
	a.endSession()
}

// endSession clears the live session under sendMu. A send after it returns
// errStreamNotConnected.
func (a *Agent) endSession() {
	a.sendMu.Lock()
	a.sess = nil
	a.sendMu.Unlock()
}

// send sends msg on the live session under sendMu.
func (a *Agent) send(msg *mitev1.MiteMessage) error {
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	return a.sendLocked(msg)
}

// sendLocked sends msg on the live session. The caller must hold sendMu.
// With no live session it returns errStreamNotConnected. On a send error it
// closes the connection of the session that owns the stream, which
// unblocks that session's receive loop. It never closes a connection that
// a later connect installed.
func (a *Agent) sendLocked(msg *mitev1.MiteMessage) error {
	s := a.sess
	if s == nil || s.stream == nil {
		return errStreamNotConnected
	}
	if err := s.stream.Send(msg); err != nil {
		s.closeConn()
		return err
	}
	return nil
}

// sendStateSnapshot computes and sends the current Jenkins state snapshot
// to the Varroa server.
func (a *Agent) sendStateSnapshot(ctx context.Context) {
	jenkinsClient := a.getJenkinsClient()
	snap := &mitev1.StateSnapshot{Status: "unknown", EngineCredentials: a.engineCredentials()}

	// Probe Jenkins health and version.
	a.probeJenkinsHealth(ctx, jenkinsClient, snap)

	// Compute hashes of cached state files.
	configHash := a.fileHash(filepath.Join(a.miteDir, "last-jcasc.yaml"))
	pluginsHash := a.fileHash(filepath.Join(a.miteDir, "last-plugins.txt"))
	rbacHash := a.fileHash(filepath.Join(a.miteDir, "last-rbac.yaml"))
	itemsHash := a.fileHash(filepath.Join(a.miteDir, "last-items.yaml"))

	snap.ConfigHash = configHash
	snap.PluginsHash = pluginsHash
	snap.RbacHash = rbacHash
	snap.ItemsHash = itemsHash
	snap.ActualStateHash = computeStateHash(configHash, pluginsHash, rbacHash, itemsHash)
	snap.Status = snap.JenkinsHealth
	a.maybeAttachJobSchedules(snap)
	a.maybeAttachJobBranches(snap)
	a.attachPendingSignatures(snap)

	msg := &mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_StateSnapshot{StateSnapshot: snap},
	}
	if err := a.send(msg); err != nil {
		a.Logger.Warn("snapshot send failed", "error", err)
	}
}

// setHealth caches the latest Jenkins health and version under healthMu.
func (a *Agent) setHealth(health, version string) {
	a.healthMu.Lock()
	a.lastHealth = health
	if version != "" {
		a.lastHealthVer = version
	}
	a.healthMu.Unlock()
}

// getHealth returns the cached Jenkins health and version under healthMu.
func (a *Agent) getHealth() (health, version string) {
	a.healthMu.Lock()
	defer a.healthMu.Unlock()
	return a.lastHealth, a.lastHealthVer
}

// probeJenkinsHealth checks Jenkins health via /api/json and populates the
// snapshot's JenkinsHealth and JenkinsVersion fields.
func (a *Agent) probeJenkinsHealth(ctx context.Context, client *jenkins.Client, snap *mitev1.StateSnapshot) {
	info, err := client.GetInfo(ctx)
	if err != nil {
		snap.JenkinsHealth = "unreachable"
		a.setHealth("unreachable", "")
		return
	}
	snap.JenkinsVersion = info.Version
	if info.QuietingDown {
		snap.JenkinsHealth = "unhealthy"
	} else {
		snap.JenkinsHealth = "healthy"
	}
	a.setHealth(snap.JenkinsHealth, snap.JenkinsVersion)
}

// sendHeartbeats periodically sends heartbeat and state snapshot messages
// to the Varroa server. The gRPC heartbeat does NOT probe Jenkins — it
// reports the last cached health value. Jenkins health probing happens
// on a separate, slower cadence (see startHealthProbe).
func (a *Agent) sendHeartbeats(ctx context.Context) {
	ticker := time.NewTicker(a.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := a.currentSnapshot()
			snap.JenkinsHealth, snap.JenkinsVersion = a.getHealth()
			snap.Status = snap.JenkinsHealth

			// Surface idle-defer state on every snapshot.
			deferred, deferReason := a.loadDeferState()
			snap.ApplyDeferred = deferred
			snap.DeferReason = deferReason

			// Surface live-drift fingerprint on every snapshot.
			a.deferMu.Lock()
			snap.LiveConfigHash = a.liveConfigHash
			snap.LiveDrift = a.liveDrift
			a.deferMu.Unlock()

			// Fill the job-schedule set only when the send gate opens.
			a.maybeAttachJobSchedules(snap)
			a.maybeAttachJobBranches(snap)
			a.attachPendingSignatures(snap)

			// Send state snapshot (carries health, version, hashes).
			snapMsg := &mitev1.MiteMessage{
				Message: &mitev1.MiteMessage_StateSnapshot{StateSnapshot: snap},
			}
			if err := a.send(snapMsg); err != nil {
				a.Logger.Warn("snapshot send failed", "error", err)
				return
			}

			// Send heartbeat (carries version + hash for liveness).
			hb := &mitev1.Heartbeat{
				Version:         a.version,
				ActualStateHash: snap.ActualStateHash,
			}
			// Take the idle gauges of the last poll. Nil when no poll
			// succeeded since the last heartbeat.
			hb.Idle = a.idleGauges.Swap(nil)
			// Attach the installed plugins hash when available.
			if inv := a.pluginInventory.Load(); inv != nil {
				hb.InstalledPluginsHash = inv.Hash()
			}
			hbMsg := &mitev1.MiteMessage{
				Message: &mitev1.MiteMessage_Heartbeat{
					Heartbeat: hb,
				},
			}
			if err := a.send(hbMsg); err != nil {
				a.Logger.Warn("heartbeat send failed", "error", err)
				return
			}
		}
	}
}

// currentSnapshot computes state hashes from cached files. Health is filled
// by the caller via probeJenkinsHealth.
func (a *Agent) currentSnapshot() *mitev1.StateSnapshot {
	configHash := a.fileHash(filepath.Join(a.miteDir, "last-jcasc.yaml"))
	pluginsHash := a.fileHash(filepath.Join(a.miteDir, "last-plugins.txt"))
	rbacHash := a.fileHash(filepath.Join(a.miteDir, "last-rbac.yaml"))
	itemsHash := a.fileHash(filepath.Join(a.miteDir, "last-items.yaml"))
	return &mitev1.StateSnapshot{
		ConfigHash:      configHash,
		PluginsHash:     pluginsHash,
		RbacHash:        rbacHash,
		ItemsHash:       itemsHash,
		ActualStateHash: computeStateHash(configHash, pluginsHash, rbacHash, itemsHash),

		EngineCredentials: a.engineCredentials(),
	}
}

type recvResult struct {
	msg *mitev1.OperatorMessage
	err error
}

// tokenWaiter is a refresh caller blocked waiting for a TokenGrant whose
// expiry exceeds the caller's baseline.
type tokenWaiter struct {
	ch       chan struct{}
	baseline int64
}

// commandWork carries a single command for the serialized worker goroutine.
type commandWork struct {
	desiredStateCmd *mitev1.DesiredStateCommand
	imperativeCmd   *mitev1.ImperativeCommand
	ctx             context.Context
	span            trace.Span
	// mailbox is the mailbox that queued the command. A waiting trigger
	// takes a pending desired-state command from it. Nil for a command
	// that no mailbox queued.
	mailbox *commandMailbox
}

// The gateway sends at most 8 imperatives that have no result. The cap must
// stay at or above that limit. A full queue ends the stream session.
const imperativeQueueCap = 16

// desiredSkipLimit is the most imperative commands that take answers while
// a desired-state command waits in the slot. The next take answers the
// desired state. A burst of up to this many imperatives still runs first.
// A queue that the gateway refills cannot hold the desired state back
// for longer than this many imperatives.
const desiredSkipLimit = 8
const defaultCommandDeadline = 20 * time.Minute

// triggerReadyWaitDefault is the readiness wait of one TRIGGER_BUILD
// command. It stays below defaultCommandDeadline, so the trigger call
// still has time after a full wait. triggerNotFoundWaitDefault bounds the
// retry of a trigger that the plugin refuses with 404: the cell can hold
// a stale items set for one operator tick plus one apply after the bundle
// declares the job. internal/triggerwait holds both values, because
// varroactl derives its wait for a new run record from them.
const (
	triggerReadyWaitDefault    = triggerwait.ReadyWait
	triggerNotFoundWaitDefault = triggerwait.NotFoundWait
)

// triggerNotFoundRecheckDefault is the interval between two trigger calls
// while no desired state is pending.
const triggerNotFoundRecheckDefault = 5 * time.Second

// commandMailbox is a mutex-guarded queue with a single-slot replace-on-arrival
// desired-state entry (newest-wins) and a bounded FIFO imperative queue.
// Desired-state commands coalesce instead of queueing; imperatives preserve
// arrival order and cannot be silently dropped. take answers imperatives
// first, but a waiting desired state goes next after desiredSkipLimit
// imperatives.
type commandMailbox struct {
	mu         sync.Mutex
	desired    *commandWork  // replace-on-arrival slot (newest-wins)
	imperative []commandWork // bounded FIFO
	signal     chan struct{} // cap 1, non-blocking notify
	// active holds the identifier of every imperative command that is
	// queued or running. The stream can deliver a command again while
	// it still runs, for example after a gateway restart. A redelivery
	// of an active command is therefore dropped, so it cannot fill the
	// queue.
	active map[string]bool
	// desiredFirst, when set and true, makes take answer the desired slot
	// before the imperative queue. A trigger that runs before the items
	// apply finds no job, so the apply goes first while the items gate
	// is closed.
	desiredFirst func() bool
	// skipped counts the imperatives that take answered while the desired
	// slot held a command. A served take of the desired slot sets it to zero,
	// and so does clearSkipped after an inline apply. An inline take that
	// restores the command, and a newer push, keep the count, so neither
	// can restart the wait.
	skipped int
}

func newCommandMailbox() *commandMailbox {
	return &commandMailbox{
		signal: make(chan struct{}, 1),
		active: map[string]bool{},
	}
}

func (mb *commandMailbox) putDesired(w commandWork) {
	mb.mu.Lock()
	if mb.desired != nil && mb.desired.span != nil {
		mb.desired.span.End()
		mb.desired.span = nil
	}
	mb.desired = &w
	mb.mu.Unlock()
	mb.notify()
}

// putImperative queues w. It answers duplicate true, and queues nothing,
// for a command whose identifier is already queued or running. It answers
// ok false when the queue is full.
func (mb *commandMailbox) putImperative(w commandWork) (ok, duplicate bool) {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	var id string
	if w.imperativeCmd != nil {
		id = w.imperativeCmd.CommandId
	}
	if id != "" && mb.active[id] {
		return true, true
	}
	if len(mb.imperative) >= imperativeQueueCap {
		return false, false
	}
	if id != "" {
		mb.active[id] = true
	}
	mb.imperative = append(mb.imperative, w)
	mb.notify()
	return true, false
}

// finish releases the identifier of an imperative command that ran, so a
// later delivery of it runs again.
func (mb *commandMailbox) finish(w commandWork) {
	if w.imperativeCmd == nil {
		return
	}
	mb.mu.Lock()
	delete(mb.active, w.imperativeCmd.CommandId)
	mb.mu.Unlock()
}

func (mb *commandMailbox) take() (commandWork, bool) {
	if mb.desiredFirst != nil && mb.desiredFirst() {
		if w, ok := mb.serveDesired(); ok {
			return w, true
		}
	}
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.desired != nil && (len(mb.imperative) == 0 || mb.skipped >= desiredSkipLimit) {
		return mb.serveDesiredLocked(), true
	}
	if len(mb.imperative) > 0 {
		w := mb.imperative[0]
		mb.imperative = mb.imperative[1:]
		if mb.desired != nil {
			mb.skipped++
		}
		return w, true
	}
	return commandWork{}, false
}

// takeDesired empties the desired slot and answers its command. It leaves
// skipped unchanged, because an inline caller may restore the command
// unserved, and that restore must keep the wait. It answers false when the
// slot is empty.
func (mb *commandMailbox) takeDesired() (commandWork, bool) {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.desired == nil {
		return commandWork{}, false
	}
	return mb.takeDesiredLocked(), true
}

// serveDesired answers the desired command for a worker run. It sets skipped
// to zero, so the next wait starts at once. It answers false when the slot
// is empty.
func (mb *commandMailbox) serveDesired() (commandWork, bool) {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.desired == nil {
		return commandWork{}, false
	}
	return mb.serveDesiredLocked(), true
}

// clearSkipped starts a new wait. An inline caller calls it when it serves
// the desired command it took, so the slot and the count stay consistent.
func (mb *commandMailbox) clearSkipped() {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	mb.skipped = 0
}

// serveDesiredLocked is serveDesired for a caller that holds mu.
func (mb *commandMailbox) serveDesiredLocked() commandWork {
	mb.skipped = 0
	return mb.takeDesiredLocked()
}

// takeDesiredLocked empties the desired slot and answers the command. The
// caller holds mu and the slot holds a command.
func (mb *commandMailbox) takeDesiredLocked() commandWork {
	w := *mb.desired
	mb.desired = nil
	return w
}

// restoreDesired puts w back into an empty desired slot and sends no
// notify. A newer command in the slot wins, and w is dropped.
func (mb *commandMailbox) restoreDesired(w commandWork) {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	if mb.desired != nil {
		if w.span != nil {
			w.span.End()
		}
		return
	}
	mb.desired = &w
}

// hasImperative reports whether the imperative queue holds a command.
func (mb *commandMailbox) hasImperative() bool {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	return len(mb.imperative) > 0
}

func (mb *commandMailbox) notify() {
	select {
	case mb.signal <- struct{}{}:
	default:
	}
}

// processCommands receives operator messages from the gRPC stream and
// dispatches them. TokenGrant is handled inline in the receive loop so it
// never waits for command execution. DesiredState and Imperative commands
// are dispatched through a commandMailbox for a single serialized worker goroutine.
func (a *Agent) processCommands(ctx context.Context) {
	mb := newCommandMailbox()
	mb.desiredFirst = func() bool { return !a.itemsApplied() }

	// Stream teardown (context cancellation or a Recv error, both handled by
	// every return below) releases every open claim waiter, so an HTTP
	// handler blocked on /v1/claim never leaks a goroutine.
	defer a.claimWaiters.releaseAll()
	// The same rule applies to every open cross-tenant waiter (design.md
	// D2): stream teardown must never leave an HTTP handler blocked on
	// POST /v1/cross-tenant/*.
	defer a.crossTenantWaiters.releaseAll()
	// A run-state post waiting for its ack answers ack-timeout at once.
	defer a.runStateAckWaiters.releaseAll()
	// A read of the secrets engine asks again on the next stream.
	defer a.identityWaiters.releaseAll()

	// The receive goroutines use the session captured here. They never
	// read a.sess, which the run loop clears when this function returns.
	// The run loop writes a.sess only before it starts this function and
	// after this function returns, so this function reads a.sess without
	// sendMu. It must never take sendMu: a send that flow control stalls
	// holds it, and only this loop reads the acks that free the window.
	sess := a.sess
	if sess == nil {
		return
	}

	go a.commandWorker(ctx, mb)

	for {
		ch := make(chan recvResult, 1)
		go func() {
			msg, err := sess.stream.Recv()
			ch <- recvResult{msg, err}
		}()

		var r recvResult
		select {
		case <-ctx.Done():
			return
		case r = <-ch:
		}

		if r.err != nil {
			if r.err != io.EOF {
				a.Logger.Error("stream receive failed", "error", r.err)
			}
			return
		}

		msg := r.msg
		a.Logger.Debug("mite recv", "type", fmt.Sprintf("%T", msg.Message))
		switch m := msg.Message.(type) {
		case *mitev1.OperatorMessage_DesiredState:
			tracer := otel.Tracer("varroa-mite")
			cmdCtx, span := tracer.Start(ctx, "mite.receiveCommand",
				trace.WithAttributes(
					attribute.String("controller", a.cfg.ControllerName),
					attribute.String("namespace", a.cfg.Namespace),
					attribute.String("command_id", m.DesiredState.CommandId),
				),
			)
			// Read here, because a desired state can wait in the mailbox for the
			// end of a build.
			a.noteDesiredSecretsEngine(m.DesiredState.SecretsEngine)
			w := commandWork{desiredStateCmd: m.DesiredState, ctx: cmdCtx, span: span, mailbox: mb}
			mb.putDesired(w) // never ends session; coalescing is the back-pressure

			// Cache the drain timeout for the termination drain.
			// Newest-wins: a newer desired command always wins.
			a.cacheDrainTimeout(m.DesiredState.DrainTimeoutSec)
			// Cache fingerprint interval + latest desired-state hash.
			a.deferMu.Lock()
			a.liveFingerprintIntervalSec = m.DesiredState.LiveFingerprintIntervalSec
			if m.DesiredState.DesiredStateHash != "" {
				a.latestDesiredStateHash = m.DesiredState.DesiredStateHash
			}
			a.deferMu.Unlock()
		case *mitev1.OperatorMessage_Imperative:
			w := commandWork{imperativeCmd: m.Imperative, ctx: ctx, mailbox: mb}
			ok, duplicate := mb.putImperative(w)
			if !ok {
				a.Logger.Error("imperative queue full, ending stream session",
					"cap", imperativeQueueCap, "command_id", m.Imperative.CommandId)
				return
			}
			if duplicate {
				a.Logger.Debug("imperative command already queued or running, dropping the redelivery",
					"command_id", m.Imperative.CommandId)
			}
		case *mitev1.OperatorMessage_ContentHeld:
			a.handleContentHeld(ctx, m.ContentHeld)
		case *mitev1.OperatorMessage_TokenGrant:
			grant := m.TokenGrant
			if grant != nil && grant.MiteJenkinsToken != "" {
				a.jenkinsTokenMu.Lock()
				if grant.MiteJenkinsTokenExp > a.jenkinsTokenExp {
					a.jenkinsToken = grant.MiteJenkinsToken
					a.jenkinsTokenExp = grant.MiteJenkinsTokenExp
					a.Logger.Debug("cached fresh token from grant", "exp", grant.MiteJenkinsTokenExp)
				} else {
					a.Logger.Debug("discarding stale token grant", "exp", grant.MiteJenkinsTokenExp, "current", a.jenkinsTokenExp)
				}
				a.jenkinsTokenMu.Unlock()
				a.wakeTokenWaiters()
			}
		case *mitev1.OperatorMessage_SecretsState:
			a.storeSecretsState(m.SecretsState)
		case *mitev1.OperatorMessage_AgentTasksState:
			a.storeAgentTasksState(m.AgentTasksState)
		case *mitev1.OperatorMessage_IdentityReply:
			a.identityWaiters.resolve(m.IdentityReply)
		case *mitev1.OperatorMessage_ClaimResponse:
			a.claimWaiters.resolve(m.ClaimResponse)
		case *mitev1.OperatorMessage_CrossTenantResponse:
			a.crossTenantWaiters.resolve(m.CrossTenantResponse)
		case *mitev1.OperatorMessage_EventAck:
			a.handleEventAck(ctx, m.EventAck)
		case *mitev1.OperatorMessage_TailControl:
			// Runs in its own goroutine: the Jenkins call it makes must
			// never block this loop from dispatching the next message.
			go a.handleTailControl(ctx, m.TailControl)
		case *mitev1.OperatorMessage_LogAck:
			a.handleLogAck(ctx, m.LogAck)
		case *mitev1.OperatorMessage_RunStateAck:
			if !a.runStateAckWaiters.resolve(m.RunStateAck) {
				a.runStateAcks.record(m.RunStateAck)
			}
		case *mitev1.OperatorMessage_RunStateResponse:
			a.runStateWaiters.resolve(m.RunStateResponse)
		case *mitev1.OperatorMessage_ContentRequest:
			req := m.ContentRequest
			if req != nil && req.RequestId != "" {
				resp := buildContentResponse(a.miteDir, req.RequestId)
				// Send off the receive loop: the receive loop must never
				// wait for sendMu, which a send that flow control stalls
				// holds.
				go func() {
					sendErr := a.send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_ContentResponse{ContentResponse: resp}})
					// A session that ends before this send is an ordinary
					// reconnect, not a fault, so it logs nothing.
					if sendErr != nil && !errors.Is(sendErr, errStreamNotConnected) {
						a.Logger.Error("send content response failed", "error", sendErr)
					}
				}()
			}
		}
	}
}

// commandWorker executes one command at a time from the mailbox.
// Desired-state and imperative commands are serialized so Jenkins writes
// never overlap. Command results are sent through the existing sendMu.
func (a *Agent) commandWorker(ctx context.Context, mb *commandMailbox) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-mb.signal:
		}
	workLoop:
		for {
			w, ok := mb.take()
			if !ok {
				break
			}

			if w.desiredStateCmd != nil && w.desiredStateCmd.ApplyWhen == "idle" {
				if !a.shouldApplyNow(w.desiredStateCmd) {
					a.deferMu.Lock()
					reason := a.deferReason
					a.applyDeferred = true
					a.deferMu.Unlock()
					a.Logger.Debug("deferring apply: builds still running",
						"hash", w.desiredStateCmd.DesiredStateHash,
						"reason", reason,
					)
					idleTimer := time.NewTimer(a.heartbeatInterval)
				idleLoop:
					for {
						// take can answer a deferred command while imperatives
						// stay queued, and their signal can already be used.
						// Wake the loop at once so a deferred apply never holds them.
						if mb.hasImperative() {
							mb.notify()
						}
						select {
						case <-ctx.Done():
							idleTimer.Stop()
							if w.span != nil {
								w.span.End()
							}
							a.setDeferState(false, "")
							return
						case <-idleTimer.C:
							if a.shouldApplyNow(w.desiredStateCmd) {
								a.setDeferState(false, "")
								break idleLoop
							}
							a.deferMu.Lock()
							a.applyDeferred = true
							a.deferMu.Unlock()
							idleTimer.Reset(a.heartbeatInterval)
						case <-mb.signal:
							idleTimer.Stop()
							newW, nOk := mb.take()
							if nOk {
								if newW.imperativeCmd != nil {
									if w.span != nil {
										w.span.End()
										w.span = nil
									}
									// A newer desired state that arrived during the
									// deferral stays in the slot, and w is dropped.
									mb.restoreDesired(w)
									a.runCommand(ctx, newW)
									mb.finish(newW)
									continue workLoop
								}
								if newW.desiredStateCmd != nil {
									if w.span != nil {
										w.span.End()
									}
									w = newW
								}
							}
							if a.shouldApplyNow(w.desiredStateCmd) {
								a.setDeferState(false, "")
								break idleLoop
							}
							a.deferMu.Lock()
							a.applyDeferred = true
							a.deferMu.Unlock()
							idleTimer.Reset(a.heartbeatInterval)
						}
					}
				}
			}

			a.runCommand(ctx, w)
			mb.finish(w)
		}
	}
}

// runCommand executes a single command and sends its result.
// On send error it closes the connection (unblocks the recv loop).
// isGenericTriggerPath reports whether a replay path names exactly the generic
// webhook trigger's invoke endpoint. It accepts one leading slash and one
// trailing slash, and it drops a query. Any other suffix, such as "invoker",
// is a different path.
func isGenericTriggerPath(p string) bool {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	return p == hibernation.GenericTriggerPath
}

func (a *Agent) runCommand(_ context.Context, w commandWork) {
	deadline := defaultCommandDeadline
	if w.desiredStateCmd != nil && w.desiredStateCmd.CommandDeadlineSec > 0 {
		deadline = time.Duration(w.desiredStateCmd.CommandDeadlineSec) * time.Second
	} else if w.imperativeCmd != nil && w.imperativeCmd.DeadlineSec > 0 {
		deadline = time.Duration(w.imperativeCmd.DeadlineSec) * time.Second
	}
	cctx, cancel := context.WithTimeout(w.ctx, deadline)
	defer cancel()

	if w.desiredStateCmd != nil {
		result := a.handleDesiredState(cctx, w.desiredStateCmd)
		// A completed items walk with refusals still applied the other items,
		// so the home is no longer empty and the export may open.
		if result.ItemsSuccess || len(result.ItemFailures) > 0 {
			a.openScheduleExport()
		}
		if w.span != nil {
			w.span.End()
		}
		if cctx.Err() == context.DeadlineExceeded {
			msg := fmt.Sprintf("command deadline exceeded (%s)", deadline)
			if w.desiredStateCmd.JcascYaml != "" && !result.ConfigSuccess {
				result.ConfigError = msg
			}
			if w.desiredStateCmd.RbacYaml != "" && !result.RbacSuccess {
				result.RbacError = msg
			}
			if w.desiredStateCmd.ItemsYaml != "" && !result.ItemsSuccess {
				result.ItemsError = msg
			}
		}
		resultMsg := &mitev1.MiteMessage{
			Message: &mitev1.MiteMessage_CommandResult{
				CommandResult: &mitev1.CommandResult{
					CommandId: w.desiredStateCmd.CommandId,
					Result:    &mitev1.CommandResult_DesiredState{DesiredState: result},
				},
			},
		}
		if err := a.send(resultMsg); err != nil {
			a.Logger.Warn("send command result failed", "error", err)
			return
		}
	} else if w.imperativeCmd != nil {
		cmd := w.imperativeCmd
		var success bool
		var errStr string
		var deferred bool
		var deferReason string
		var httpStatus int
		switch cmd.Type {
		case mitev1.CommandTypeDeleteItem:
			jenkinsClient := a.getJenkinsClient()
			// The lock spans the Jenkins delete and the record update. An apply
			// that re-creates the path must not save its hash between the two,
			// or Forget would drop that fresh hash.
			a.managedItemsMu.Lock()
			// The wait for the lock is unbounded, so the Jenkins call takes its
			// own budget after the lock is held.
			callCtx, cancelCall := context.WithTimeout(w.ctx, deadline)
			deleteErr := jenkinsClient.DeleteItem(callCtx, cmd.Target)
			timedOut := callCtx.Err() == context.DeadlineExceeded
			cancelCall()
			if deleteErr != nil && !errors.Is(deleteErr, jenkins.ErrItemNotFound) {
				errStr = deleteErr.Error()
				if timedOut {
					errStr = fmt.Sprintf("command deadline exceeded (%s)", deadline)
				}
			} else {
				success = true
				forgetErr := items.NewEngine(jenkinsClient, a.managedItemsPath()).Forget(cmd.Target)
				if forgetErr != nil {
					a.Logger.Error("items managed-items cache failed", "path", a.managedItemsPath(), "item", cmd.Target, "error", forgetErr)
					success = false
					errStr = fmt.Sprintf("item %s deleted, but the managed-items record was not updated: %v", cmd.Target, forgetErr)
				}
			}
			a.managedItemsMu.Unlock()
		case mitev1.CommandTypeReplayWebhook:
			payload := cmd.ReplayWebhook
			if payload == nil {
				errStr = "replay_webhook payload is nil"
				break
			}
			// Re-check the path allowlist (D7).
			allowlisted := false
			for _, prefix := range hibernation.ReplayPathAllowlist {
				if strings.HasPrefix(payload.Path, prefix) {
					allowlisted = true
					break
				}
			}
			if !allowlisted {
				errStr = fmt.Sprintf("replay path %q not allowlisted", payload.Path)
				break
			}
			// A resend of a delivery that this mite already saw Jenkins accept
			// answers the earlier status and posts nothing. A timed-out or
			// failed post is not recorded, so a resend can post it again.
			replayID := replayKey(cmd)
			if prior, done := a.replays.accepted(replayID); done {
				a.Logger.Info("webhook replay already accepted; not posting again",
					"command_id", cmd.CommandId, "delivery_id", payload.DeliveryId, "status", prior)
				httpStatus = prior
				success = true
				break
			}
			// A cell keeps its home and its queue in an emptyDir. A build
			// that a stopping pod accepted dies with the pod, so the
			// operator sends the replay to the next pod instead.
			if a.stopping.Load() && a.tenantGateIsCell() {
				httpStatus = http.StatusServiceUnavailable
				errStr = "the cell pod is stopping; the operator sends the replay to the next pod"
				break
			}
			// A new pod holds no job until its items apply. A generic 404 is
			// dropped for good, so a generic delivery waits for the tenant
			// named by its token. A push path names no tenant, and Jenkins
			// accepts a push that no job matches, so a push delivery waits
			// for all items. A timed-out wait answers status 0, and the
			// operator retries.
			tenant, _ := genericReplayTenant(payload.Path, payload.Query)
			if readyErr := a.awaitReplayReady(cctx, w.mailbox, tenant); readyErr != nil {
				errStr = fmt.Sprintf("replay %s: %v", payload.Path, readyErr)
				break
			}
			// The drain can start during the wait. Refuse again before the
			// post, because a build queued after this point dies with the pod.
			if a.stopping.Load() && a.tenantGateIsCell() {
				httpStatus = http.StatusServiceUnavailable
				errStr = "the cell pod is stopping; the operator sends the replay to the next pod"
				break
			}
			// Build the upstream URL. The mite always replays to the local
			// Jenkins process in its own pod.
			u := a.localJenkinsBase() + "/" + payload.Path
			if payload.Query != "" {
				u += "?" + payload.Query
			}
			body := payload.Body
			if body == nil {
				body = []byte{}
			}
			req, reqErr := http.NewRequestWithContext(cctx, http.MethodPost, u, bytes.NewReader(body))
			if reqErr != nil {
				errStr = fmt.Sprintf("build replay request: %v", reqErr)
				break
			}
			// Apply envelope headers from the original webhook.
			for k, v := range payload.Headers {
				req.Header.Set(k, v)
			}
			// Set after the envelope headers, so a forged inbound
			// X-Varroa-Delivery header cannot survive (design.md D13).
			// Skipped when the operator sent no delivery id.
			if payload.DeliveryId != "" {
				req.Header.Set("X-Varroa-Delivery", payload.DeliveryId)
			}
			// The generic trigger reads a Bearer value as the job token
			// before X-Gitlab-Token. Its own crumb exclusion needs no
			// credential, so this path sends no Authorization header.
			if isGenericTriggerPath(payload.Path) {
				req.Header.Del("Authorization")
			} else {
				req.Header.Set("Authorization", "Bearer "+a.currentJenkinsToken())
			}
			// 15s timeout for the upstream call.
			httpClient := &http.Client{Timeout: 15 * time.Second}
			resp, httpErr := httpClient.Do(req)
			if httpErr != nil {
				errStr = fmt.Sprintf("replay request failed: %v", httpErr)
				break
			}
			_ = resp.Body.Close()
			httpStatus = resp.StatusCode
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				success = true // leave errStr empty on success — HttpStatus carries the code
				a.replays.record(replayID, resp.StatusCode)
			} else {
				errStr = fmt.Sprintf("upstream status: %d", resp.StatusCode)
			}
		case mitev1.CommandTypeCollectPluginInventory:
			collErr := a.triggerCollectionAndPush(cctx)
			if collErr != nil {
				errStr = collErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeTriggerBuild:
			payload := cmd.TriggerBuild
			if payload == nil {
				errStr = "trigger_build payload is nil"
				break
			}
			// A wait that expires reaches no Jenkins, so the result keeps
			// the status 0 and the gateway reports a retryable failure.
			if readyErr := a.awaitTriggerReady(cctx, w.mailbox, payload.JobPath); readyErr != nil {
				errStr = fmt.Sprintf("trigger build %s: %v", payload.JobPath, readyErr)
				break
			}
			triggerStatus, triggerErr := a.triggerUntilJobExists(cctx, w.mailbox, jenkins.TriggerBuildRequest{
				RunID:                payload.RunId,
				IntentKey:            payload.IntentKey,
				JobPath:              payload.JobPath,
				Parameters:           payload.Parameters,
				ParameterDefinitions: parameterDefinitionsOf(payload.ParameterDefinitions),
				Actor:                payload.Actor,
				Cause:                payload.Cause,
				Revision:             payload.Revision,
			})
			httpStatus = triggerStatus
			if triggerErr != nil {
				errStr = triggerErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeCancelBuild:
			payload := cmd.CancelBuild
			if payload == nil {
				errStr = "cancel_build payload is nil"
				break
			}
			jenkinsClient := a.getJenkinsClient()
			cancelStatus, cancelErr := jenkinsClient.CancelBuild(cctx, jenkins.CancelBuildRequest{
				RunID:       payload.RunId,
				JobPath:     payload.JobPath,
				BuildNumber: payload.BuildNumber,
				Actor:       payload.Actor,
			})
			httpStatus = cancelStatus
			if cancelErr != nil {
				errStr = cancelErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeProceedInput:
			payload := cmd.ProceedInput
			if payload == nil {
				errStr = "proceed_input payload is nil"
				break
			}
			jenkinsClient := a.getJenkinsClient()
			proceedStatus, proceedErr := jenkinsClient.ProceedInput(cctx, jenkins.ProceedInputRequest{
				RunID:       payload.RunId,
				JobPath:     payload.JobPath,
				BuildNumber: payload.BuildNumber,
				InputID:     payload.InputId,
				Parameters:  payload.Parameters,
				ActingUser:  actingUserOf(payload.ActingUser),
			})
			httpStatus = proceedStatus
			if proceedErr != nil {
				errStr = proceedErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeAbortInput:
			payload := cmd.AbortInput
			if payload == nil {
				errStr = "abort_input payload is nil"
				break
			}
			jenkinsClient := a.getJenkinsClient()
			abortStatus, abortErr := jenkinsClient.AbortInput(cctx, jenkins.AbortInputRequest{
				RunID:       payload.RunId,
				JobPath:     payload.JobPath,
				BuildNumber: payload.BuildNumber,
				InputID:     payload.InputId,
				ActingUser:  actingUserOf(payload.ActingUser),
			})
			httpStatus = abortStatus
			if abortErr != nil {
				errStr = abortErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeReplayBuild:
			payload := cmd.ReplayBuild
			if payload == nil {
				errStr = "replay_build payload is nil"
				break
			}
			var acting *jenkins.ActingUser
			if payload.ActingUser != nil {
				user := actingUserOf(payload.ActingUser)
				acting = &user
			}
			jenkinsClient := a.getJenkinsClient()
			replayStatus, replayErr := jenkinsClient.ReplayBuild(cctx, jenkins.ReplayBuildRequest{
				RunID:                payload.RunId,
				IntentKey:            payload.IntentKey,
				JobPath:              payload.JobPath,
				SourceRunID:          payload.SourceRunId,
				Script:               payload.Script,
				Parameters:           payload.Parameters,
				ParameterDefinitions: parameterDefinitionsOf(payload.ParameterDefinitions),
				ActingUser:           acting,
			})
			httpStatus = replayStatus
			if replayErr != nil {
				errStr = replayErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeScanMultibranch:
			payload := cmd.ScanMultibranch
			if payload == nil {
				errStr = "scan_multibranch payload is nil"
				break
			}
			// A scan takes the items gate alone. It runs on the home member,
			// so the tenant gate of the job's tenant adds nothing to it.
			if readyErr := a.awaitScanReady(cctx, w.mailbox); readyErr != nil {
				errStr = fmt.Sprintf("scan multibranch %s: %v", payload.JobPath, readyErr)
				break
			}
			var acting *jenkins.ActingUser
			if payload.ActingUser != nil {
				user := actingUserOf(payload.ActingUser)
				acting = &user
			}
			scanStatus, scanErr := a.getJenkinsClient().ScanMultibranch(cctx, jenkins.ScanMultibranchRequest{
				ScanID:     payload.ScanId,
				JobPath:    payload.JobPath,
				ActingUser: acting,
			})
			httpStatus = scanStatus
			if scanErr != nil {
				errStr = scanErr.Error()
			} else {
				success = true
				a.openBranchScanWindow(time.Now())
			}
		case mitev1.CommandTypeRestartBuild:
			payload := cmd.RestartBuild
			if payload == nil {
				errStr = "restart_build payload is nil"
				break
			}
			var acting *jenkins.ActingUser
			if payload.ActingUser != nil {
				user := actingUserOf(payload.ActingUser)
				acting = &user
			}
			restartStatus, restartErr := a.restartWithRestore(cctx, payload, jenkins.RestartBuildRequest{
				RunID:             payload.RunId,
				IntentKey:         payload.IntentKey,
				JobPath:           payload.JobPath,
				SourceRunID:       payload.SourceRunId,
				SourceBuildNumber: payload.SourceBuildNumber,
				Stage:             payload.Stage,
				ActingUser:        acting,
			})
			httpStatus = restartStatus
			if restartErr != nil {
				errStr = restartErr.Error()
			} else {
				success = true
			}
		case mitev1.CommandTypeResumeBuild:
			if resumeErr := a.applyResumeBuild(cctx, cmd.ResumeBuild); resumeErr != nil {
				errStr = resumeErr.Error()
			} else {
				success = true
			}
		default:
			errStr = "unknown imperative command type"
		}
		if cctx.Err() == context.DeadlineExceeded && errStr == "" {
			errStr = fmt.Sprintf("command deadline exceeded (%s)", deadline)
			success = false
		}
		jobPath, runID := imperativeCommandSubject(cmd)
		a.logImperativeResult(cmd, jobPath, runID, success, errStr, httpStatus)
		sendErr := a.send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_CommandResult{
			CommandResult: &mitev1.CommandResult{
				CommandId: cmd.CommandId, Success: success, Error: errStr,
				Deferred: deferred, DeferReason: deferReason, HttpStatus: httpStatus,
				CommandType: cmd.Type, JobPath: jobPath, RunId: runID,
				Actor: imperativeCommandActor(cmd),
			},
		}})
		if sendErr != nil {
			a.Logger.Warn("send imperative result failed", "error", sendErr)
			return
		}
	}
}

// awaitTriggerReady runs the startup path's readiness check before a
// TRIGGER_BUILD call, then waits for the items gate and, on a cell, for
// the tenant gate of the job's tenant. One triggerReadyWait budget bounds
// every wait. It answers nil at once for a ready Jenkins whose items are
// applied.
//
// The command worker is serial, so the worker cannot run the desired
// state that opens a gate while this wait holds it. The wait therefore
// takes a pending desired-state command from mb and runs it inline. While
// the items gate is closed, the inline apply skips the idle deferral: no
// build runs on a Jenkins that holds no items yet. Once the items gate is
// open, builds can run, so the inline apply keeps the idle deferral. A nil
// mb waits for the gates alone.
func (a *Agent) awaitTriggerReady(ctx context.Context, mb *commandMailbox, jobPath string) error {
	return a.awaitRunReady(ctx, mb, jobPath, true, true)
}

// awaitScanReady runs the wait of awaitTriggerReady with the items gate
// alone. A scan names no tenant gate: the job's home member answers it
// once the items are applied, whatever tenant set the cell holds.
func (a *Agent) awaitScanReady(ctx context.Context, mb *commandMailbox) error {
	return a.awaitRunReady(ctx, mb, "", false, true)
}

// awaitReplayReady waits for a webhook replay. The tenant names the gate, as
// the first segment of the token of a generic trigger. An empty tenant, and
// every push path, waits for the items gate alone. The wait does not poll
// Jenkins, because a generic trigger answers 404 for a token that no job
// holds yet, and the operator drops a 404 for good.
func (a *Agent) awaitReplayReady(ctx context.Context, mb *commandMailbox, tenant string) error {
	return a.awaitRunReady(ctx, mb, tenant, tenant != "", false)
}

// genericReplayTenant reads the tenant named by the token of a generic
// trigger request. The token has the form "<tenant>:<secret>". generic
// reports whether the path is the generic trigger at all. A request whose
// token names no tenant returns an empty tenant.
func genericReplayTenant(path, rawQuery string) (tenant string, generic bool) {
	if !isGenericTriggerPath(path) {
		return "", false
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", true
	}
	name, rest, found := strings.Cut(q.Get("token"), ":")
	if !found || name == "" || rest == "" {
		return "", true
	}
	return name, true
}

// awaitRunReady is the shared wait. When tenantGate is false, the wait
// ends at the items gate alone and jobPath is not read. When waitJenkins
// is false, the wait does not poll Jenkins for a 200 on /login.
func (a *Agent) awaitRunReady(ctx context.Context, mb *commandMailbox, jobPath string, tenantGate, waitJenkins bool) error {
	ready := func() bool {
		if tenantGate {
			return a.tenantItemsReady(jobPath)
		}
		return a.itemsApplied()
	}
	wait := a.triggerReadyWait
	if wait <= 0 {
		wait = triggerReadyWaitDefault
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if waitJenkins {
		if err := a.waitForJenkinsWithFreshToken(wctx); err != nil {
			return fmt.Errorf("jenkins not ready after %s: %w", wait, err)
		}
	}
	if !a.itemsApplied() {
		a.openItemsGateFromMarker(wctx)
	}
	if ready() {
		return nil
	}
	tenant := jobTenant(jobPath)
	if a.itemsApplied() {
		a.Logger.Info("trigger waits for the tenant items apply",
			"tenant", tenant, "job_path", jobPath, "budget", wait)
	} else {
		a.Logger.Info("trigger waits for the items apply", "job_path", jobPath, "budget", wait)
	}
	waitErr := func() error {
		if a.itemsApplied() {
			return fmt.Errorf("tenant %s items not applied after %s", tenant, wait)
		}
		return fmt.Errorf("items not applied after %s", wait)
	}
	var signal <-chan struct{}
	if mb != nil {
		signal = mb.signal
	}
	recheck := a.heartbeatInterval
	if recheck <= 0 {
		recheck = 15 * time.Second
	}
	recheckTimer := time.NewTimer(recheck)
	recheckTimer.Stop()
	defer recheckTimer.Stop()
	for {
		if ready() {
			return nil
		}
		var recheckC <-chan time.Time
		if mb != nil {
			if dw, ok := mb.takeDesired(); ok {
				if a.deferInlineApply(dw) {
					mb.restoreDesired(dw)
					recheckTimer.Reset(recheck)
					recheckC = recheckTimer.C
				} else {
					// The trigger budget also bounds the inline apply, so
					// a stalled apply cannot hold the worker past the
					// budget. A cut apply reports its deadline, and the
					// operator pushes the desired state again.
					if dw.ctx == nil {
						dw.ctx = ctx
					}
					mb.clearSkipped()
					a.runInlineDesired(ctx, wctx, mb, dw)
					if wctx.Err() != nil {
						return waitErr()
					}
					continue
				}
			}
		}
		var bootC <-chan struct{}
		if !a.itemsApplied() {
			bootC = a.itemsAppliedSignal()
		}
		select {
		case <-bootC:
		case <-a.tenantGateSignal():
		case <-signal:
		case <-recheckC:
		case <-wctx.Done():
			if ready() {
				return nil
			}
			return waitErr()
		}
	}
}

// runInlineDesired runs the pending desired state dw on the worker's
// behalf. The deadline of wctx also bounds the apply.
func (a *Agent) runInlineDesired(ctx, wctx context.Context, mb *commandMailbox, dw commandWork) {
	if dw.ctx == nil {
		dw.ctx = ctx
	}
	deadline, _ := wctx.Deadline()
	var applyCancel context.CancelFunc
	dw.ctx, applyCancel = context.WithDeadline(dw.ctx, deadline)
	a.runCommand(ctx, dw)
	applyCancel()
	mb.finish(dw)
}

// triggerUntilJobExists makes a TRIGGER_BUILD call. A 404 means that the
// job does not exist yet. The listing shows a job once the bundle declares
// it, one operator tick before the cell holds it. The command worker is
// serial, so this wait runs the pending desired state inline, the same way
// awaitRunReady does. The call retries every triggerNotFoundRecheck and
// after each inline apply, until the job exists or triggerNotFoundWait
// ends. The last 404 stays, and the caller maps it to JOB_NOT_FOUND.
// An apply_when idle desired state keeps its idle deferral here too.
func (a *Agent) triggerUntilJobExists(ctx context.Context, mb *commandMailbox, req jenkins.TriggerBuildRequest) (int, error) {
	status, err := a.getJenkinsClient().TriggerBuild(ctx, req)
	if status != http.StatusNotFound {
		return status, err
	}
	wait := a.triggerNotFoundWait
	if wait <= 0 {
		wait = triggerNotFoundWaitDefault
	}
	recheck := a.triggerNotFoundRecheck
	if recheck <= 0 {
		recheck = triggerNotFoundRecheckDefault
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	a.Logger.Info("trigger waits for the job to appear", "job_path", req.JobPath, "budget", wait)
	var signal <-chan struct{}
	if mb != nil {
		signal = mb.signal
	}
	timer := time.NewTimer(recheck)
	defer timer.Stop()
	for {
		applied := false
		if mb != nil {
			if dw, ok := mb.takeDesired(); ok {
				if a.deferInlineApply(dw) {
					mb.restoreDesired(dw)
				} else {
					mb.clearSkipped()
					a.runInlineDesired(ctx, wctx, mb, dw)
					applied = true
				}
			}
		}
		if !applied {
			select {
			case <-signal:
				continue // re-check the mailbox before the next call
			case <-timer.C:
				timer.Reset(recheck)
			case <-wctx.Done():
				return status, err // the last 404 stays
			}
		}
		if wctx.Err() != nil {
			return status, err
		}
		// ctx, not wctx: the last call is never cut by the wait budget.
		status, err = a.getJenkinsClient().TriggerBuild(ctx, req)
		if status != http.StatusNotFound {
			return status, err
		}
	}
}

// deferInlineApply reports whether a waiting trigger must leave the
// desired state dw in the mailbox. It answers true for an apply_when
// idle command while builds run, but only once the items gate is open.
func (a *Agent) deferInlineApply(dw commandWork) bool {
	if !a.itemsApplied() || dw.desiredStateCmd == nil || dw.desiredStateCmd.ApplyWhen != "idle" {
		return false
	}
	if a.shouldApplyNow(dw.desiredStateCmd) {
		a.setDeferState(false, "")
		return false
	}
	_, reason := a.loadDeferState()
	a.setDeferState(true, reason)
	return true
}

// jobTenant answers the tenant a job path names: its first segment. On a
// cell, each tenant is a top-level folder named after the tenant.
func jobTenant(jobPath string) string {
	tenant, _, _ := strings.Cut(strings.Trim(jobPath, "/"), "/")
	return tenant
}

// tenantItemsReady reports whether a trigger for jobPath can make its
// call. The items gate must be open. On a cell, the job's tenant must
// also be in the tenant set of the newest applied desired state.
func (a *Agent) tenantItemsReady(jobPath string) bool {
	if !a.itemsApplied() {
		return false
	}
	a.tenantGateMu.Lock()
	defer a.tenantGateMu.Unlock()
	if !a.tenantGateCell {
		return true
	}
	return a.tenantGateNames[jobTenant(jobPath)]
}

// tenantGateSignal answers the tenant gate channel. It closes at the next
// update of the tenant set.
func (a *Agent) tenantGateSignal() <-chan struct{} {
	a.tenantGateMu.Lock()
	defer a.tenantGateMu.Unlock()
	if a.tenantGateC == nil {
		a.tenantGateC = make(chan struct{})
	}
	return a.tenantGateC
}

// setAppliedTenants replaces the tenant set and wakes every waiter. The
// set is replaced, not merged, so a tenant that left the cell leaves the
// set.
func (a *Agent) setAppliedTenants(cell bool, tenants []string) {
	names := make(map[string]bool, len(tenants))
	for _, t := range tenants {
		if t != "" {
			names[t] = true
		}
	}
	a.tenantGateMu.Lock()
	a.tenantGateCell = cell
	a.tenantGateNames = names
	old := a.tenantGateC
	a.tenantGateC = make(chan struct{})
	a.tenantGateMu.Unlock()
	if old != nil {
		close(old)
	}
}

// recordAppliedTenants replaces the tenant set with the tenants of cmd.
func (a *Agent) recordAppliedTenants(cmd *mitev1.DesiredStateCommand) {
	a.setAppliedTenants(cmd.Cell, tenantNames(cmd))
}

// tenantNames answers the sorted tenant names of cmd's tenant_homes.
func tenantNames(cmd *mitev1.DesiredStateCommand) []string {
	names := make([]string, 0, len(cmd.TenantHomes))
	for _, h := range cmd.TenantHomes {
		if h != nil && h.Tenant != "" {
			names = append(names, h.Tenant)
		}
	}
	sort.Strings(names)
	return names
}

// itemsAppliedSignal answers the items gate channel. It closes when the
// gate opens.
func (a *Agent) itemsAppliedSignal() chan struct{} {
	a.itemsAppliedInit.Do(func() { a.itemsAppliedC = make(chan struct{}) })
	return a.itemsAppliedC
}

// markItemsApplied opens the items gate. Later calls do nothing.
func (a *Agent) markItemsApplied() {
	ch := a.itemsAppliedSignal()
	a.itemsAppliedOnce.Do(func() { close(ch) })
}

// itemsApplied reports whether the items gate is open.
func (a *Agent) itemsApplied() bool {
	select {
	case <-a.itemsAppliedSignal():
		return true
	default:
		return false
	}
}

// openItemsGateFromMarker opens the items gate when the convergence
// marker's session equals the live Jenkins boot session. Only an apply in
// which every requested section succeeded sets the session, and a later
// partial apply keeps it. So such a marker proves that items were applied in
// this boot. Such a marker also
// restores the tenant gate from its cell and tenants lines.
func (a *Agent) openItemsGateFromMarker(ctx context.Context) {
	marker := a.readMarker()
	if marker.session == "" {
		return
	}
	live, err := a.getJenkinsClient().SessionID(ctx)
	if err == nil && live == marker.session {
		a.setAppliedTenants(marker.cell, marker.tenants)
		a.markItemsApplied()
	}
}

// imperativeCommandSubject answers the job path and the run identifier an
// imperative command names. A command type that names no run answers two
// empty strings.
func imperativeCommandSubject(cmd *mitev1.ImperativeCommand) (jobPath, runID string) {
	switch {
	case cmd.TriggerBuild != nil:
		return cmd.TriggerBuild.JobPath, cmd.TriggerBuild.RunId
	case cmd.CancelBuild != nil:
		return cmd.CancelBuild.JobPath, cmd.CancelBuild.RunId
	case cmd.ResumeBuild != nil:
		return cmd.ResumeBuild.JobPath, cmd.ResumeBuild.RunId
	case cmd.ProceedInput != nil:
		return cmd.ProceedInput.JobPath, cmd.ProceedInput.RunId
	case cmd.AbortInput != nil:
		return cmd.AbortInput.JobPath, cmd.AbortInput.RunId
	case cmd.ReplayBuild != nil:
		return cmd.ReplayBuild.JobPath, cmd.ReplayBuild.RunId
	case cmd.ScanMultibranch != nil:
		return cmd.ScanMultibranch.JobPath, ""
	case cmd.RestartBuild != nil:
		return cmd.RestartBuild.JobPath, cmd.RestartBuild.RunId
	case cmd.Target != "":
		return cmd.Target, ""
	}
	return "", ""
}

// imperativeCommandActor answers the sender of a run command: the trigger's
// or the cancel's actor, or the acting user's name of an input answer or a
// replay. Every other command answers an empty actor.
func imperativeCommandActor(cmd *mitev1.ImperativeCommand) string {
	switch {
	case cmd.TriggerBuild != nil:
		return cmd.TriggerBuild.Actor
	case cmd.CancelBuild != nil:
		return cmd.CancelBuild.Actor
	case cmd.ProceedInput != nil:
		return actingUserName(cmd.ProceedInput.ActingUser)
	case cmd.AbortInput != nil:
		return actingUserName(cmd.AbortInput.ActingUser)
	case cmd.ReplayBuild != nil:
		return actingUserName(cmd.ReplayBuild.ActingUser)
	case cmd.ScanMultibranch != nil:
		return actingUserName(cmd.ScanMultibranch.ActingUser)
	case cmd.RestartBuild != nil:
		return actingUserName(cmd.RestartBuild.ActingUser)
	}
	return ""
}

func actingUserName(user *mitev1.ActingUser) string {
	if user == nil {
		return ""
	}
	return user.Name
}

// logImperativeResult logs the outcome of one imperative command: Info on
// success and Warn on failure. A refused command leaves no other trace on
// the mite, so this line is the cell-side record of it.
func (a *Agent) logImperativeResult(cmd *mitev1.ImperativeCommand, jobPath, runID string,
	success bool, reason string, httpStatus int) {
	attrs := make([]any, 0, 12)
	attrs = append(attrs,
		"kind", cmd.Type.Label(),
		"command_id", cmd.CommandId,
		"job_path", jobPath,
		"run_id", runID,
	)
	if success {
		a.Logger.Info("imperative command succeeded", attrs...)
		return
	}
	attrs = append(attrs, "reason", reason, "http_status", httpStatus)
	a.Logger.Warn("imperative command failed", attrs...)
}

// actingUserOf maps an imperative command's acting user onto the Jenkins
// request value. An absent command value answers an empty user, which the
// plugin answers with a 400 status.
func actingUserOf(user *mitev1.ActingUser) jenkins.ActingUser {
	if user == nil {
		return jenkins.ActingUser{}
	}
	return jenkins.ActingUser{Name: user.Name, Email: user.Email, Groups: user.Groups}
}

// parameterDefinitionsOf maps the recorded parameter definitions of a start
// command onto the Jenkins request value. An empty list answers nil.
func parameterDefinitionsOf(definitions []*mitev1.BuildInputParameter) []jenkins.ParameterDefinition {
	var out []jenkins.ParameterDefinition
	for _, d := range definitions {
		if d == nil {
			continue
		}
		out = append(out, jenkins.ParameterDefinition{Name: d.Name, Type: d.Type, Choices: d.Choices})
	}
	return out
}

// cacheDrainTimeout caches the drain timeout that the termination drain uses.
// A value of zero changes nothing.
func (a *Agent) cacheDrainTimeout(sec int64) {
	if sec <= 0 {
		return
	}
	a.deferMu.Lock()
	a.appliedDrainTimeoutSec = sec
	a.deferMu.Unlock()
}

// handleContentHeld runs a content-held notice. The operator holds a content
// change back or cannot read the content, so no desired state follows. The items of an earlier apply are
// in the Jenkins home and stay in force, so the notice opens the items gate. A
// home with no record of an items apply, such as a new volume, keeps the gate
// closed: a generic webhook on a Jenkins with no job answers 404, and the
// operator drops that delivery for good.
//
// The notice carries no Jenkins token, and a push replay with no token gets a
// final 401. So the gate opens only after the mite holds a token. The operator
// repeats the notice, so a grant that does not arrive needs no retry here.
//
// The receive loop calls it, and that loop also delivers the token grant, so
// the wait for the grant must not run in it. The notice applies nothing and
// never enters the desired-state slot, so it cannot replace a push.
func (a *Agent) handleContentHeld(ctx context.Context, held *mitev1.ContentHeld) {
	a.cacheDrainTimeout(held.DrainTimeoutSec)
	if a.itemsApplied() {
		return
	}
	if !a.homeHoldsAppliedItems() {
		a.Logger.Warn("the operator sends no content for now, and the Jenkins home has no record of applied items; triggers wait")
		return
	}
	open := func() {
		a.Logger.Info("the operator sends no content for now; builds start on the items in the Jenkins home")
		a.markItemsApplied()
	}
	if a.currentJenkinsToken() != "" {
		open()
		return
	}
	go func() {
		a.requestTokenRefresh(ctx)
		if a.currentJenkinsToken() != "" {
			open()
		}
	}()
}

// homeHoldsAppliedItems reports whether an items apply completed in this
// Jenkins home. The convergence marker proves an earlier full apply. The managed-items
// cache proves an items walk that Jenkins refused in part, which writes no
// marker.
func (a *Agent) homeHoldsAppliedItems() bool {
	if a.hasLastAppliedHash() {
		return true
	}
	_, err := os.Stat(a.managedItemsPath())
	return err == nil
}

// handleDesiredState applies a desired-state command: JCasC configuration,
// plugin synchronization, safe restart, and RBAC configuration.
func (a *Agent) handleDesiredState(ctx context.Context, cmd *mitev1.DesiredStateCommand) *mitev1.DesiredStateResult {
	result := &mitev1.DesiredStateResult{AppliedHash: cmd.DesiredStateHash}

	// Cache the operator-signed Jenkins JWT (in-memory only).
	// Only accept a token fresher than the current cache so a stale
	// or replayed DesiredStateCommand cannot downgrade a fresh grant.
	if cmd.MiteJenkinsToken != "" {
		a.jenkinsTokenMu.Lock()
		if cmd.MiteJenkinsTokenExp > a.jenkinsTokenExp {
			a.jenkinsToken = cmd.MiteJenkinsToken
			a.jenkinsTokenExp = cmd.MiteJenkinsTokenExp
		}
		a.jenkinsTokenMu.Unlock()
		a.wakeTokenWaiters()
	}

	// Cache the tenant home map this command carries. The cache is
	// refreshed before the convergence gate, so a converged push still
	// delivers a fresh map to the loopback route.
	a.cacheTenantHomes(cmd)

	// Convergence gate: if the desired state hash matches the last applied
	// hash and this is not an explicit reload, skip all Jenkins writes.
	// Token is already cached above so a converged drift push still delivers
	// a fresh token without re-applying unchanged config.
	//
	// The marker alone is not enough: it lives on the persistent volume, but
	// init.groovy.d resets the authorization strategy on EVERY Jenkins boot.
	// Skipping is therefore only safe when the live Jenkins boot session
	// (X-Jenkins-Session, regenerated per JVM boot) still matches the one
	// recorded at the last apply. On a session mismatch — or when the probe
	// fails (Jenkins down, likely restarting) — fall through and re-apply.
	//
	// A reprovision request of a person passes this gate and the section check,
	// because a person can have changed Jenkins. The operator repeats the
	// request on each push, and the mite acts on it one time.
	requested, requestErr := a.newReprovisionRequest(cmd)
	if cmd.DesiredStateHash != "" && !cmd.Reload && !requested && requestErr == nil {
		marker := a.readMarker()
		if marker.composite == cmd.DesiredStateHash && rehydrationConverged(marker, cmd) && itemsConverged(marker, cmd) {
			live, err := a.getJenkinsClient().SessionID(ctx)
			switch {
			case err == nil && marker.session != "" && live == marker.session:
				a.Logger.Debug("converged — skipping apply", "hash", cmd.DesiredStateHash, "session", live)
				result.ConfigSuccess = true
				result.PluginsSuccess = true
				result.RbacSuccess = true
				result.ItemsSuccess = true
				result.RehydrationSuccess = true
				a.recordAppliedTenants(cmd)
				a.markItemsApplied()
				return result
			case err == nil:
				a.Logger.Info("jenkins boot session changed since last apply — re-applying desired state",
					"stored", marker.session, "live", live)
			default:
				a.Logger.Warn("jenkins session probe failed — assuming restart and re-applying", "error", err)
			}
		}
	}

	// Wait for Jenkins to be ready before applying any config. Managed plugins
	// are installed out of band by the plugins-init init container before the
	// Jenkins JVM starts, so they are already loaded here. The mite never installs
	// plugins (an ADMINISTER-gated path) and never restarts Jenkins; first boot
	// applies JCasC config and items directly.
	if err := a.waitForJenkinsWithFreshToken(ctx); err != nil {
		return result
	}

	jenkinsClient := a.getJenkinsClient()

	// Capture the Jenkins boot session BEFORE applying. If Jenkins restarts
	// mid-apply, the recorded (pre-restart) session won't match the new boot,
	// so the next push re-applies instead of trusting a stale marker.
	appliedSession, sessionErr := jenkinsClient.SessionID(ctx)
	if sessionErr != nil {
		a.Logger.Warn("jenkins session probe failed before apply — marker will force a re-apply", "error", sessionErr)
		appliedSession = ""
	}

	// Per-section convergence: skip sections whose hash hasn't changed within
	// the same boot session. A session change or legacy marker (sections==nil)
	// means nothing is converged — everything re-applies.
	marker, markerErr := a.loadMarker()
	if markerErr == nil {
		markerErr = requestErr
	}
	desired := a.desiredSectionHashes(cmd)
	converged := func(name string) bool {
		// Build records are not configuration, so a request leaves them.
		if requested && name != "rehydration" {
			return false
		}
		return appliedSession != "" && marker.session == appliedSession && marker.sections != nil && marker.sections[name] == desired[name]
	}

	// 3. Apply JCasC + RBAC configuration via /configuration-as-code/reload.
	//    The mite always uses the MANAGE-gated reload path — write the
	//    bundle file(s) into the CASC directory, then POST .../reload. The
	//    mite has no path to the admin-gated apply/check endpoints, so it
	//    needs no Jenkins.ADMINISTER. rbac.yaml is written and reloaded
	//    together with config in the same call. Each document gets its own
	//    verdict, so a refused rbac.yaml does not fail an accepted
	//    config.yaml.
	configChanged := cmd.JcascYaml != "" && !converged("config")
	rbacChanged := cmd.RbacYaml != "" && !converged("rbac")
	rehydrationChanged := cmd.Rehydration != nil && !converged("rehydration")
	itemsChanged := cmd.ItemsYaml != "" && !converged("items")

	// The marker must not claim a section that this apply can change in part.
	// So the claim goes before the first write, and a crash or a failure leaves
	// a marker that makes the next push write the section again.
	var written []string
	if configChanged || rbacChanged {
		// One reload loads both documents, and a failed rollback can lose both.
		written = append(written, "config", "rbac")
	}
	if rehydrationChanged {
		written = append(written, "rehydration")
	}
	if itemsChanged {
		written = append(written, "items")
	}
	if markerErr == nil {
		marker, markerErr = a.dropMarkerClaims(marker, written)
	}
	// The record of the request comes after each claim is gone. A crash before
	// it repeats the request. A failure after it writes the failed parts again,
	// because no claim covers them, and never the whole content on each push.
	if markerErr == nil && requested {
		// The items engine skips an item whose hash is in its cache.
		if itemsChanged {
			markerErr = a.dropManagedItemHashes(cmd.ItemsYaml)
		}
		if markerErr == nil {
			markerErr = a.recordReprovisionRequest(cmd)
		}
	}
	if markerErr != nil {
		// Only the items section carries the text. The operator reads an error
		// text of the config or rbac section as a refusal of that document.
		a.Logger.Error("desired state not applied: the record of applied content is not readable or not writable", "error", markerErr)
		result.ItemsError = fmt.Sprintf("nothing was applied: %v", markerErr)
		return result
	}

	if configChanged || rbacChanged {
		out := a.applyConfigViaReload(ctx, jenkinsClient, cmd)
		if cmd.JcascYaml != "" {
			result.ConfigSuccess, result.ConfigError = out.configOK, out.configErr
		}
		if cmd.RbacYaml != "" {
			result.RbacSuccess, result.RbacError = out.rbacOK, out.rbacErr
		}
		// Update stored last-good for snapshot hashes.
		if out.configOK && cmd.JcascYaml != "" {
			if err := os.WriteFile(filepath.Join(a.miteDir, "last-jcasc.yaml"), []byte(cmd.JcascYaml), 0600); err != nil {
				a.Logger.Error("store jcasc failed", "error", err)
			}
		}
		if out.rbacOK && cmd.RbacYaml != "" {
			if err := os.WriteFile(filepath.Join(a.miteDir, "last-rbac.yaml"), []byte(cmd.RbacYaml), 0600); err != nil {
				a.Logger.Error("store rbac failed", "error", err)
			}
		}
	} else {
		// Both sections converged (or absent): mark present sections successful.
		if cmd.JcascYaml != "" {
			result.ConfigSuccess = true
		}
		if cmd.RbacYaml != "" {
			result.RbacSuccess = true
		}
	}
	// A command without rbac.yaml has no RBAC to apply, so the section is
	// trivially converged. The operator reads RbacSuccess as the rbac
	// section of the apply result.
	if cmd.RbacYaml == "" {
		result.RbacSuccess = true
	}

	// 4. Apply the rehydration section: write every seeded build record
	// under JENKINS_HOME. Runs after config/RBAC and before items, so a job
	// the items section is about to touch is already seeded. See D5.
	rehydrationApplied := false
	if cmd.Rehydration != nil {
		if !rehydrationChanged {
			result.RehydrationSuccess = true
		} else {
			applyResult, err := applyRehydrationBundle(a.jenkinsHomeDir, cmd.Rehydration)
			if err != nil {
				a.Logger.Error("rehydration apply failed", "error", err)
				result.RehydrationSuccess = false
				result.RehydrationError = err.Error()
			} else {
				result.RehydrationSuccess = true
				result.RehydrationDeferredJobs = applyResult.deferredJobs
				rehydrationApplied = true
			}
		}
	} else {
		// No rehydration payload requested: trivially converged, matching
		// the existing rule for an absent items document.
		result.RehydrationSuccess = true
	}

	// 5. Apply items configuration. Items authenticate through the same
	// operator-JWT client as config/rbac/plugins; the declarative CASC boot
	// apply secures the realm from t=0, so a transient early-boot auth failure
	// here simply retries on the next push (RBAC is never torn down on restart).
	if cmd.ItemsYaml != "" {
		if !itemsChanged {
			result.ItemsSuccess = true
		} else {
			// A new job scans at once, so the plugin needs its declarations first.
			a.refreshPluginSecrets(ctx, a.pluginWait)
			a.Logger.Debug("applying items", "len", len(cmd.ItemsYaml))
			itemsEngine := items.NewEngine(jenkinsClient, a.managedItemsPath())
			a.managedItemsMu.Lock()
			applyResult, err := itemsEngine.Apply(ctx, cmd.ItemsYaml)
			a.managedItemsMu.Unlock()
			switch {
			case err != nil:
				// An abort saves nothing and reports no per-item failures.
				a.Logger.Error("items apply failed", "error", err)
				result.ItemsSuccess = false
				result.ItemsError = err.Error()
			case len(applyResult.Failed) > 0:
				// Jenkins refused some items. The other items were applied, so
				// the schedule poller wakes. The section stays unconverged, so
				// the operator resends it and the refused items are retried.
				a.Logger.Error("items apply refused items", "count", len(applyResult.Failed))
				result.ItemsSuccess = false
				result.ItemsError = applyResult.FailureText()
				result.ItemsRemovalReached = applyResult.RemovalReached
				if applyResult.CacheError != nil {
					a.Logger.Error("items managed-items cache failed", "path", a.managedItemsPath(), "error", applyResult.CacheError)
					result.ItemsError += "; " + applyResult.CacheError.Error()
				}
				result.ItemFailures = make([]*mitev1.ItemFailure, 0, len(applyResult.Failed))
				for _, f := range applyResult.Failed {
					result.ItemFailures = append(result.ItemFailures, &mitev1.ItemFailure{
						Path:  f.Path,
						Error: f.Error(),
					})
				}
				if len(applyResult.DeferredDeletions) > 0 {
					result.DeferredItemDeletions = toProtoDeferredDeletions(applyResult.DeferredDeletions)
				}
				a.wakeSchedulePoller()
			case applyResult.CacheError != nil:
				// The walk applied the declared items, but the managed-items cache is
				// not readable or not durable. The section stays unconverged, so the
				// operator resends it.
				a.Logger.Error("items managed-items cache failed", "path", a.managedItemsPath(), "error", applyResult.CacheError)
				result.ItemsSuccess = false
				result.ItemsError = applyResult.CacheError.Error()
				result.ItemsRemovalReached = applyResult.RemovalReached
				if len(applyResult.DeferredDeletions) > 0 {
					result.DeferredItemDeletions = toProtoDeferredDeletions(applyResult.DeferredDeletions)
				}
				a.wakeSchedulePoller()
			default:
				result.ItemsSuccess = true
				result.ItemsRemovalReached = applyResult.RemovalReached
				if len(applyResult.DeferredDeletions) > 0 {
					result.DeferredItemDeletions = toProtoDeferredDeletions(applyResult.DeferredDeletions)
				}
				if err := os.WriteFile(filepath.Join(a.miteDir, "last-items.yaml"), []byte(cmd.ItemsYaml), 0600); err != nil {
					a.Logger.Error("store items failed", "error", err)
				}
				// The applied items may create jobs. Wake the schedule
				// poller so the inventory reports them without waiting
				// for the next interval.
				a.wakeSchedulePoller()
			}
		}
	} else {
		// Bundle has no item-type inputs: nothing to apply, so the section is
		// trivially converged. Without this the zero-value ItemsSuccess=false
		// flows back to the operator, which ANDs it into Succeeded (see
		// controller_controller.go) and stamps a failed "items" section with no
		// error message — surfacing as "items: rejected, no message returned".
		result.ItemsSuccess = true
	}
	// 4b. The items apply creates the jobs of a new cell home. A job
	// deferred before the items apply can take its seed now.
	if rehydrationApplied && len(result.RehydrationDeferredJobs) > 0 {
		deferredBefore := len(result.RehydrationDeferredJobs)
		retry, err := applyRehydrationBundle(a.jenkinsHomeDir, cmd.Rehydration)
		if err != nil {
			a.Logger.Error("rehydration retry after items apply failed", "error", err)
			result.RehydrationSuccess = false
			result.RehydrationError = err.Error()
			result.RehydrationBranchScansUnknown = true
		} else {
			keep := retry.deferredJobs
			var (
				branches   *mitev1.JobBranchSet
				pollFailed bool
			)
			if result.ItemsSuccess {
				var gone map[string]bool
				if len(cmd.RehydrationGoneFolders) > 0 {
					gone = make(map[string]bool, len(cmd.RehydrationGoneFolders))
					for _, folder := range cmd.RehydrationGoneFolders {
						gone[folder] = true
					}
				}
				var orphans []string
				keep, orphans = orphanDeferredJobs(a.jenkinsHomeDir, retry.deferredJobs, gone, func() *mitev1.JobBranchSet {
					set, err := a.pollJobBranches(ctx)
					if err != nil {
						a.Logger.Warn("rehydration branch inventory poll failed, keeping multibranch deferrals", "error", err)
						pollFailed = true
						return nil
					}
					branches = set
					return set
				})
				if len(orphans) > 0 {
					sample := orphans
					if len(sample) > 5 {
						sample = sample[:5]
					}
					a.Logger.Info("rehydration dropped records of jobs the items apply did not create",
						"orphans", len(orphans), "sample", sample)
				}
				if len(gone) > 0 {
					// The gone rule needs the inventory. Without it no job
					// can be released by a forge verdict.
					if branches != nil {
						// The scan-only rule runs again without the gone set. The
						// difference is the orphans the forge verdict caused.
						_, base := orphanDeferredJobs(a.jenkinsHomeDir, retry.deferredJobs, nil, func() *mitev1.JobBranchSet { return branches })
						if released := len(orphans) - len(base); released > 0 {
							a.Logger.Info("rehydration released jobs of folders the forge reports gone",
								"released", released, "gone_folders", len(gone))
						}
					}
				}
			}
			a.Logger.Info("rehydration seeded deferred jobs after the items apply",
				"deferred_before", deferredBefore, "deferred_after", len(keep))
			result.RehydrationDeferredJobs = keep
			if len(keep) > 0 {
				// Without a successful items apply the branch inventory was
				// not read, so the failed scans are unknown.
				result.RehydrationBranchScansUnknown = !result.ItemsSuccess || pollFailed
				if !result.RehydrationBranchScansUnknown {
					result.RehydrationFailedScans = failedBranchScans(a.jenkinsHomeDir, keep, branches)
				}
			}
		}
	}

	// A failed items apply opens the gate too: one broken item must not
	// hold back the triggers of every other tenant on the cell. The same
	// rule opens the tenant gate for every tenant of this desired state.
	a.recordAppliedTenants(cmd)
	a.markItemsApplied()

	// 6. Reload every item the rehydration section named. Runs after the
	// items apply, so a job the items section just created adopts its
	// seeded records. A failed reload fails no section: the operator
	// attributes each failure to the item's tenant, and the tenant holds
	// until a resend reloads the item. An item Jenkins no longer holds
	// is skipped, not failed: the record store keeps runs of a job the
	// tenant has since removed, and a failure here would fence every
	// other job of the tenant behind NOT_READY for good.
	if cmd.Rehydration != nil {
		for _, itemPath := range cmd.Rehydration.ReloadItems {
			err := jenkinsClient.ReloadItem(ctx, itemPath)
			if errors.Is(err, jenkins.ErrItemNotFound) {
				a.Logger.Info("rehydration item absent, skipping reload", "item", itemPath)
				continue
			}
			if err != nil {
				a.Logger.Error("rehydration item reload failed", "item", itemPath, "error", err)
				result.RehydrationReloadFailures = append(result.RehydrationReloadFailures,
					&mitev1.RehydrationReloadFailure{Item: itemPath, Error: err.Error()})
			}
		}
	}

	// Record convergence: persist the per-section marker only when all
	// requested components succeeded. Carry forward unchanged section hashes.
	if a.allComponentsSucceeded(result, cmd) {
		// A section that this command does not carry keeps its hash. A hash of
		// an earlier boot is not carried, because the marker gets a new session.
		newSections := make(map[string]string)
		if marker.session == appliedSession {
			for _, name := range markerSectionNames {
				if h, ok := marker.sections[name]; ok {
					newSections[name] = h
				}
			}
		}
		for _, name := range markerSectionNames {
			if _, ok := desired[name]; ok {
				newSections[name] = desired[name]
			}
		}
		// A job still deferred has no seeded record, and a reload that
		// failed has no reload. The marker must not record the section,
		// or a resend would skip the job's seed or its reload.
		if len(result.RehydrationDeferredJobs) > 0 || len(result.RehydrationReloadFailures) > 0 {
			delete(newSections, "rehydration")
		}
		// A deferred deletion must be walked again on each push. The
		// operator rebuilds the pending list from each result, so a
		// fast-path push with no walk would answer an empty list.
		if len(result.DeferredItemDeletions) > 0 {
			delete(newSections, "items")
		}
		a.writeMarker(appliedMarker{
			composite: cmd.DesiredStateHash,
			session:   appliedSession,
			sections:  newSections,
			cell:      cmd.Cell,
			tenants:   tenantNames(cmd),
		})

		// Capture a live-drift baseline from a fresh export.
		// Failure here is logged and non-fatal — drift detection is best-effort.
		if cmd.JcascYaml != "" {
			a.captureLiveFingerprintBaseline(ctx, cmd.JcascYaml)
		}
	}

	return result
}

// cascDir returns the live CASC directory from the CASC_JENKINS_CONFIG env
// var (set by the operator), or falls back to /var/jenkins_home/casc.
func cascDir() string {
	if d := os.Getenv("CASC_JENKINS_CONFIG"); d != "" {
		return d
	}
	return "/var/jenkins_home/casc"
}

// cascLastGoodDir returns the sibling directory where last-good copies of
// bundle files are kept — outside the live CASC directory so a restore
// cannot overwrite the live file.
func cascLastGoodDir() string {
	return cascDir() + "-last-good"
}

// confinedJoin joins name under base, rejecting names that contain a path
// separator or "..". It keeps command-supplied CASC filenames from escaping the
// CASC directory via path traversal.
func confinedJoin(base, name string) (string, error) {
	if name != filepath.Base(name) || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return "", fmt.Errorf("unsafe path component %q", name)
	}
	return filepath.Join(base, name), nil
}

// saveLastGood copies the named file from the live CASC directory into the
// last-good sibling directory.  Errors are logged; the copy is best-effort.
// When no live file exists, it removes the last-good copy: a copy from an
// earlier pod is not live content, and a rollback must not restore it.
func (a *Agent) saveLastGood(filename string) {
	src, err := confinedJoin(cascDir(), filename)
	if err != nil {
		a.Logger.Warn("save last-good rejected unsafe filename", "file", filename, "error", err)
		return
	}
	dstDir := cascLastGoodDir()
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		a.Logger.Warn("cannot create last-good dir", "dir", dstDir, "error", err)
		return
	}
	dst, err := confinedJoin(dstDir, filename)
	if err != nil {
		a.Logger.Warn("save last-good rejected unsafe filename", "file", filename, "error", err)
		return
	}
	srcData, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		if rerr := os.Remove(dst); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			a.Logger.Warn("remove stale last-good failed", "file", filename, "error", rerr)
		}
		return
	}
	if err != nil {
		a.Logger.Warn("read live file for last-good failed", "file", filename, "error", err)
		return
	}
	if err := os.WriteFile(dst, srcData, 0600); err != nil {
		a.Logger.Warn("save last-good failed", "file", filename, "error", err)
	}
}

// restoreLastGood copies the named file from the last-good sibling directory
// back into the live CASC directory.  Returns an error when no last-good
// copy exists.
func (a *Agent) restoreLastGood(filename string) error {
	src, err := confinedJoin(cascLastGoodDir(), filename)
	if err != nil {
		return err
	}
	if _, err := os.Stat(src); err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	dst, err := confinedJoin(cascDir(), filename)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0600)
}

// hasLastGood reports whether a last-good copy of filename exists.
func (a *Agent) hasLastGood(filename string) bool {
	p, err := confinedJoin(cascLastGoodDir(), filename)
	if err != nil {
		return false
	}
	_, err = os.Stat(p)
	return err == nil
}

// cascReloadOutcome is the verdict of one CASC reload apply on each bundle
// document of a command. A document that the command does not carry has ok
// false and an empty error.
type cascReloadOutcome struct {
	configOK, rbacOK   bool
	configErr, rbacErr string
}

// cascDoc is one bundle document that a command writes into the live CASC
// directory, with its verdict.
type cascDoc struct {
	name    string
	content string
	// changed is true when content differs from the live file that the
	// write replaces, or when no live file existed.
	changed bool
	ok      bool
	err     string
}

// Suffixes of the failure text of a refused document. They tell the three
// rollback outcomes apart.
const (
	cascRolledBack       = "rolled back to last-good"
	cascRollbackFailed   = "rollback also failed"
	cascNoLastGood       = "no last-good to roll back to"
	cascReloadFailedText = "reload failed: %v; %s"
)

// applyConfigViaReload writes the bundle file(s) of cmd into the live CASC
// directory, saves last-good copies, and triggers /configuration-as-code/reload.
// JCasC loads every document of the directory in one reload, so one refused
// document fails the whole reload. When the reload fails and both documents
// changed, the mite reloads each document alone with the last-good copy of
// the other, so a refused rbac.yaml does not block an accepted config.yaml.
// A refused document is put back to its last-good copy and is reported as
// failed. Convergence is never recorded for a failed document (the caller
// must gate on the verdict).
func (a *Agent) applyConfigViaReload(ctx context.Context, client *jenkins.Client, cmd *mitev1.DesiredStateCommand) cascReloadOutcome {
	config := &cascDoc{name: "config.yaml", content: cmd.JcascYaml}
	rbac := &cascDoc{name: "rbac.yaml", content: cmd.RbacYaml}
	var docs []*cascDoc
	for _, d := range []*cascDoc{config, rbac} {
		if d.content != "" {
			docs = append(docs, d)
		}
	}
	a.reloadCascDocs(ctx, client, docs)
	return cascReloadOutcome{configOK: config.ok, configErr: config.err, rbacOK: rbac.ok, rbacErr: rbac.err}
}

// reloadCascDocs writes docs, reloads JCasC, and sets the verdict of each
// document.
func (a *Agent) reloadCascDocs(ctx context.Context, client *jenkins.Client, docs []*cascDoc) {
	failAll := func(msg string) {
		for _, d := range docs {
			d.ok, d.err = false, msg
		}
	}
	if err := os.MkdirAll(cascDir(), 0755); err != nil {
		failAll(fmt.Sprintf("mkdir casc dir: %v", err))
		return
	}

	// Do NOT preflight with /configuration-as-code/check — it requires
	// Jenkins.ADMINISTER. The reload below re-parses the written bundle and
	// fails on a bad config; the rollback path restores last-good. This keeps
	// the mite's config push within the MANAGE permission tier. JCasC
	// answers a failed reload with HTTP 200 and its error page, so the
	// client's Reload reads the final request path, not the status code.

	// Save last-good copies before overwriting.
	for _, d := range docs {
		a.saveLastGood(d.name)
		d.changed = a.cascDocChanged(d.name, d.content)
	}
	for _, d := range docs {
		if err := writeCascDoc(d.name, d.content); err != nil {
			failAll(fmt.Sprintf("write %s: %v", d.name, err))
			return
		}
	}

	reloadErr := client.Reload(ctx)
	if reloadErr == nil {
		for _, d := range docs {
			d.ok = true
		}
		return
	}
	a.Logger.Error("casc reload failed", "error", reloadErr)

	// blame holds the reload error that refused each document.
	blame := make(map[*cascDoc]error, len(docs))
	if len(docs) == 2 && docs[0].changed && docs[1].changed {
		if a.isolateCascDocs(ctx, client, docs, reloadErr, blame) {
			return
		}
	} else {
		// An unchanged document holds live content, so the changed
		// documents caused the refusal.
		for _, d := range docs {
			if d.changed {
				blame[d] = reloadErr
			}
		}
		if len(blame) == 0 {
			for _, d := range docs {
				blame[d] = reloadErr
			}
		}
	}

	suffix := a.rollbackCascDocs(ctx, client, docs)
	for _, d := range docs {
		cause, blamed := blame[d]
		switch {
		case blamed:
			d.ok, d.err = false, fmt.Sprintf(cascReloadFailedText, cause, suffix)
		case suffix == cascRolledBack:
			// The rollback put back the same content, and Jenkins accepted it.
			d.ok = true
		default:
			d.ok, d.err = false, fmt.Sprintf(cascReloadFailedText, reloadErr, suffix)
		}
	}
}

// isolateCascDocs reloads each of two changed documents alone, with the
// last-good copy of the other. combined is the error of the reload of both
// documents. When one reload succeeds, isolateCascDocs sets every verdict and
// answers true: the live directory then holds the accepted document and the
// last-good copy of the refused one. Otherwise it records the error of each
// document in blame and answers false. The caller then rolls back both.
func (a *Agent) isolateCascDocs(ctx context.Context, client *jenkins.Client, docs []*cascDoc, combined error, blame map[*cascDoc]error) bool {
	alone := make([]error, len(docs))
	for i, d := range docs {
		other := docs[1-i]
		if err := writeCascDoc(d.name, d.content); err != nil {
			a.Logger.Warn("casc isolation write failed", "file", d.name, "error", err)
			break
		}
		if err := a.revertCascDoc(other.name); err != nil {
			a.Logger.Warn("casc isolation restore failed", "file", other.name, "error", err)
			break
		}
		alone[i] = client.Reload(ctx)
		if alone[i] != nil {
			a.Logger.Warn("casc reload refused one document", "file", d.name, "error", alone[i])
			continue
		}
		// d loads alone, so the other document caused the refusal. When
		// the first document loads alone, the error of the reload of both
		// documents belongs to the second document. When the second
		// document loads alone, the first document has the error of its
		// own reload.
		cause := combined
		if i == 1 {
			cause = alone[0]
		}
		d.ok = true
		other.ok, other.err = false, fmt.Sprintf(cascReloadFailedText, cause, cascRolledBack)
		return true
	}
	for i, d := range docs {
		blame[d] = alone[i]
		if blame[d] == nil {
			blame[d] = combined
		}
	}
	return false
}

// rollbackCascDocs puts the last-good copy of each document back, removes a
// document that did not exist before the write, and re-issues the reload
// exactly once. It answers the suffix of the failure text.
func (a *Agent) rollbackCascDocs(ctx context.Context, client *jenkins.Client, docs []*cascDoc) string {
	anyLastGood := false
	restored := true
	for _, d := range docs {
		if a.hasLastGood(d.name) {
			anyLastGood = true
		}
		// A refused document must leave the CASC directory even when no
		// last-good copy exists, so a later pod start does not read it.
		if err := a.revertCascDoc(d.name); err != nil {
			a.Logger.Warn("restore last-good failed", "file", d.name, "error", err)
			restored = false
		}
	}
	if !restored {
		return cascRollbackFailed
	}
	if !anyLastGood {
		return cascNoLastGood
	}
	if err := client.Reload(ctx); err != nil {
		return cascRollbackFailed
	}
	return cascRolledBack
}

// writeCascDoc writes one document into the live CASC directory.
func writeCascDoc(name, content string) error {
	p, err := confinedJoin(cascDir(), name)
	if err != nil {
		return err
	}
	return os.WriteFile(p, []byte(content), 0600)
}

// revertCascDoc puts the live file of name back to its last-good copy. A
// document with no last-good copy did not exist before the write, so its live
// file is removed.
func (a *Agent) revertCascDoc(name string) error {
	if a.hasLastGood(name) {
		return a.restoreLastGood(name)
	}
	p, err := confinedJoin(cascDir(), name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// cascDocChanged reports whether content differs from the last-good copy of
// name, which saveLastGood took from the live file. A document with no
// last-good copy is new, so it counts as changed.
func (a *Agent) cascDocChanged(name, content string) bool {
	p, err := confinedJoin(cascLastGoodDir(), name)
	if err != nil {
		return true
	}
	prior, err := os.ReadFile(p)
	if err != nil {
		return true
	}
	return string(prior) != content
}

// toProtoDeferredDeletions converts items engine DeferredDeletion values
// into the proto representation surfaced on CommandResult.
func toProtoDeferredDeletions(dds []items.DeferredDeletion) []*mitev1.DeferredDeletion {
	out := make([]*mitev1.DeferredDeletion, 0, len(dds))
	for _, d := range dds {
		out = append(out, &mitev1.DeferredDeletion{Path: d.Path, Reason: d.Reason})
	}
	return out
}

// setDeferState updates the idle-defer flags under deferMu.
func (a *Agent) setDeferState(deferred bool, reason string) {
	a.deferMu.Lock()
	defer a.deferMu.Unlock()
	a.applyDeferred = deferred
	if deferred {
		a.deferReason = reason
	} else {
		a.deferReason = ""
	}
}

// shouldApplyNow returns true when an idle-mode apply should proceed:
// no builds running, or max-defer deadline exceeded. A failed count defers
// the apply, because builds can run.
// When the hash, apply_when, or the reprovision request changes, it resets the
// defer deadline.
func (a *Agent) shouldApplyNow(cmd *mitev1.DesiredStateCommand) bool {
	a.deferMu.Lock()
	defer a.deferMu.Unlock()

	now := time.Now()
	hashKey := cmd.DesiredStateHash + ":" + cmd.ApplyWhen
	if _, ok := mitev1.ReprovisionStamp(cmd.ReprovisionRequest); ok {
		hashKey += ":" + cmd.ReprovisionRequest
	}

	if a.deferHash != hashKey {
		a.deferHash = hashKey
		if cmd.MaxDeferSec > 0 {
			a.deferDeadline = now.Add(time.Duration(cmd.MaxDeferSec) * time.Second)
		} else {
			a.deferDeadline = now.Add(30 * time.Minute)
		}
	}

	if now.After(a.deferDeadline) {
		return true
	}

	running, err := a.runningBuildsLocked()
	if err != nil {
		a.Logger.Warn("failed to count the running builds, deferring the apply", "error", err)
		a.deferReason = deferUnknownBuildsText
		return false
	}
	if running == 0 {
		return true
	}

	a.deferReason = deferBuildsText(running)
	return false
}

// deferUnknownBuildsText is the idle-defer reason after a failed count.
const deferUnknownBuildsText = "the count of running builds is not available"

// deferBuildsText answers the idle-defer reason for a count of running
// builds, for example "1 build running" or "2 builds running".
func deferBuildsText(running int) string {
	if running == 1 {
		return "1 build running"
	}
	return fmt.Sprintf("%d builds running", running)
}

// runningBuildsLocked reads the number of builds in progress from Jenkins. A
// Pipeline that waits for an agent or an input counts. The caller holds
// deferMu, which the function releases during the request.
func (a *Agent) runningBuildsLocked() (int, error) {
	a.deferMu.Unlock()
	defer a.deferMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	builds, err := a.getJenkinsClient().GetRunningBuilds(ctx)
	return builds.Running, err
}

// loadDeferState reads the current idle-defer flags (for snapshot).
func (a *Agent) loadDeferState() (deferred bool, reason string) {
	a.deferMu.Lock()
	defer a.deferMu.Unlock()
	return a.applyDeferred, a.deferReason
}

// drainTiming holds the time bounds of a termination drain.
type drainTiming struct {
	// poll is the wait between two counts.
	poll time.Duration
	// request bounds one try, so a request with no answer leaves time for
	// more tries inside errorBudget.
	request time.Duration
	// errorBudget is the longest time without a good answer. A Jenkins that
	// is broken for good must not hold the pod for the full drain timeout.
	errorBudget time.Duration
}

var defaultDrainTiming = drainTiming{
	poll:        2 * time.Second,
	request:     15 * time.Second,
	errorBudget: time.Minute,
}

// drainBuilds quiets Jenkins down and waits until no build that a restart
// breaks is in progress. It never stops a build. Every other build in
// progress is a Pipeline that quiet-down pauses before its next step, so a
// wait for its end lasts until ctx expires.
//
// A failed request does not end the wait before errorBudget passes. A refused
// connection ends it at once, because no Jenkins process listens.
//
// It answers the last count, and an error when builds can still be in
// progress.
func (a *Agent) drainBuilds(ctx context.Context, client *jenkins.Client, timing drainTiming) (jenkins.RunningBuilds, error) {
	var last jenkins.RunningBuilds
	quiet := false
	lastAnswer := time.Now()
	for {
		builds, err := func() (jenkins.RunningBuilds, error) {
			rctx, cancel := context.WithTimeout(ctx, timing.request)
			defer cancel()
			if !quiet {
				if err := client.QuietDown(rctx); err != nil {
					return last, err
				}
				quiet = true
			}
			return client.GetRunningBuilds(rctx)
		}()
		switch {
		case err == nil && builds.RestartBlocking == 0:
			return builds, nil
		case err == nil:
			if builds != last {
				a.Logger.Info("termination drain waits for builds",
					"restart_blocking", builds.RestartBlocking, "running", builds.Running)
			}
			last = builds
			lastAnswer = time.Now()
		case errors.Is(err, syscall.ECONNREFUSED), time.Since(lastAnswer) >= timing.errorBudget:
			return last, err
		default:
			a.Logger.Warn("termination drain request failed, trying again", "error", err)
		}
		if !sleepContext(ctx, timing.poll) {
			return last, fmt.Errorf("drain timeout: %w", ctx.Err())
		}
	}
}

// waitForJenkinsWithFreshToken polls Jenkins until it responds 200 on /login,
// re-reading the API token on each attempt. The token file may not exist when
// the first desired-state command arrives (Jenkins hasn't finished booting),
// so we must re-read rather than using a client created once upfront.
func (a *Agent) waitForJenkinsWithFreshToken(ctx context.Context) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		if a.currentJenkinsToken() != "" {
			client := a.getJenkinsClient()
			if err := client.WaitForJenkins(ctx); err == nil {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// writeOperatorStatus writes the mite-to-operator connection state to a
// JSON file served by Jenkins so the banner script can poll live status
// from the same origin instead of relying on a stale URL parameter.
func (a *Agent) writeOperatorStatus(connected bool) {
	ucDir := filepath.Join(jenkinsHome, "userContent")
	if err := os.MkdirAll(ucDir, 0755); err != nil {
		a.Logger.Error("writeOperatorStatus: mkdir failed", "error", err)
		return
	}
	content := `{"connected":false}`
	if connected {
		content = `{"connected":true}`
	}
	if err := os.WriteFile(filepath.Join(ucDir, "varroa-operator-status.json"), []byte(content), 0644); err != nil {
		a.Logger.Error("writeOperatorStatus: write failed", "error", err)
	}
}

// currentJenkinsToken returns the in-memory operator-signed JWT for Jenkins auth.
func (a *Agent) currentJenkinsToken() string {
	a.jenkinsTokenMu.Lock()
	defer a.jenkinsTokenMu.Unlock()
	return a.jenkinsToken
}

// currentJenkinsTokenExp returns the expiry of the in-memory operator-signed JWT.
func (a *Agent) currentJenkinsTokenExp() int64 {
	a.jenkinsTokenMu.Lock()
	defer a.jenkinsTokenMu.Unlock()
	return a.jenkinsTokenExp
}

// getAppliedDrainTimeoutSec reads the cached drain timeout under deferMu so
// the SIGTERM goroutine does not perform a bare read that the -race detector
// would flag (appliedDrainTimeoutSec is written under deferMu).
func (a *Agent) getAppliedDrainTimeoutSec() int64 {
	a.deferMu.Lock()
	defer a.deferMu.Unlock()
	return a.appliedDrainTimeoutSec
}

// getJenkinsClient returns the long-lived Jenkins client, creating it lazily
// on first access. The client uses a dynamic token function so it always reads
// the current Bearer token without being recreated.
func (a *Agent) getJenkinsClient() *jenkins.Client {
	a.jenkinsClientMu.Lock()
	defer a.jenkinsClientMu.Unlock()
	if a.jenkinsClient != nil {
		return a.jenkinsClient
	}
	c := jenkins.NewClient(a.cfg.JenkinsURL, "varroa-mite", a.currentJenkinsToken())
	c.SetTokenFunc(a.currentJenkinsToken)
	c.Logger = a.Logger
	a.jenkinsClient = c
	return c
}

// wakeTokenWaiters notifies all token refresh waiters whose baseline
// expiry is now satisfied by the current cached token. Waiters whose
// baseline is not yet satisfied remain in the list (stale grants do
// not falsely unblock them).
func (a *Agent) wakeTokenWaiters() {
	exp := a.currentJenkinsTokenExp()
	a.tokenWaitersMu.Lock()
	defer a.tokenWaitersMu.Unlock()
	var remaining []*tokenWaiter
	for _, w := range a.tokenWaiters {
		if exp > w.baseline {
			select {
			case w.ch <- struct{}{}:
			default:
			}
		} else {
			remaining = append(remaining, w)
		}
	}
	a.tokenWaiters = remaining
}

// removeWaiter removes a specific waiter from the token waiters list.
func (a *Agent) removeWaiter(w *tokenWaiter) {
	a.tokenWaitersMu.Lock()
	defer a.tokenWaitersMu.Unlock()
	var remaining []*tokenWaiter
	for _, existing := range a.tokenWaiters {
		if existing != w {
			remaining = append(remaining, existing)
		}
	}
	a.tokenWaiters = remaining
}

// startTokenRefreshLoop periodically checks the cached token and requests a
// fresh one from the operator via the gRPC stream when the token is missing or
// approaching expiry. Requesting while missing (exp == 0) is the safety net for
// a lost initial grant: the request relay (gateway→operator) is best-effort, so
// a controller that misses its first reactive grant would otherwise stay
// tokenless forever — starving anything that needs an authenticated Jenkins
// call (health probe, activity/idle-gauge poll, CASC apply).
func (a *Agent) startTokenRefreshLoop(ctx context.Context) {
	const checkInterval = 30 * time.Second
	const refreshWindow = 10 * time.Minute

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			exp := a.currentJenkinsTokenExp()
			if exp == 0 || time.Until(time.Unix(exp, 0)) < refreshWindow {
				a.requestTokenRefresh(ctx)
			}
		}
	}
}

// requestTokenRefresh sends a TokenRefreshRequest to the operator over the
// gRPC command stream and blocks until the cached token has advanced past
// the expiry observed when the refresh began, or a 10-second timeout elapses.
func (a *Agent) requestTokenRefresh(ctx context.Context) {
	baseline := a.currentJenkinsTokenExp()

	w := &tokenWaiter{ch: make(chan struct{}, 1), baseline: baseline}
	a.tokenWaitersMu.Lock()
	a.tokenWaiters = append(a.tokenWaiters, w)
	a.tokenWaitersMu.Unlock()

	msg := &mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_TokenRefreshRequest{
			TokenRefreshRequest: &mitev1.TokenRefreshRequest{},
		},
	}
	if err := a.send(msg); err != nil {
		a.Logger.Warn("token refresh request send failed", "error", err)
		a.removeWaiter(w)
		return
	}

	select {
	case <-ctx.Done():
		a.removeWaiter(w)
		return
	case <-w.ch:
		return
	case <-time.After(10 * time.Second):
		a.Logger.Warn("token refresh grant timeout")
		a.removeWaiter(w)
	}
}

// appliedMarker is the convergence marker persisted to disk.
type appliedMarker struct {
	composite, session string
	sections           map[string]string // "config"|"rbac"|"items" → hash
	// cell and tenants restore the tenant gate after a mite restart in
	// the same Jenkins boot. A marker without a cell line restores no
	// tenant gate.
	cell    bool
	tenants []string
}

var markerSectionNames = []string{"config", "plugins", "rbac", "items", "rehydration"}

// incompleteComposite is the composite of a marker during an apply and after
// a partial apply. It equals no desired-state hash.
const incompleteComposite = "incomplete"

// dropMarkerClaims removes the hashes of the named sections and the composite
// hash from the marker on disk. The file, its session, and its tenants stay,
// because they prove the items of an earlier apply. A home with no marker
// claims nothing, so it gets no file. It returns the marker that disk holds.
func (a *Agent) dropMarkerClaims(m appliedMarker, names []string) (appliedMarker, error) {
	if len(names) == 0 || m.composite == "" {
		return m, nil
	}
	kept := maps.Clone(m.sections)
	for _, name := range names {
		delete(kept, name)
	}
	if m.composite == incompleteComposite && len(kept) == len(m.sections) {
		return m, nil
	}
	m.composite, m.sections = incompleteComposite, kept
	return m, a.saveMarker(m)
}

// reprovisionRequestName is the file that holds the last reprovision request
// that an apply took up. The convergence marker cannot hold it, because a home
// with no full apply has no marker.
const reprovisionRequestName = "last-reprovision-request"

// newReprovisionRequest reports whether cmd names a reprovision request that
// no apply took up yet. A text that is no canonical time is no request.
func (a *Agent) newReprovisionRequest(cmd *mitev1.DesiredStateCommand) (bool, error) {
	if cmd.ReprovisionRequest == "" {
		return false, nil
	}
	if _, ok := mitev1.ReprovisionStamp(cmd.ReprovisionRequest); !ok {
		a.Logger.Warn("ignored a reprovision request that is no time stamp")
		return false, nil
	}
	data, err := os.ReadFile(filepath.Join(a.miteDir, reprovisionRequestName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("read the last reprovision request: %w", err)
	}
	return string(data) != cmd.ReprovisionRequest, nil
}

// recordReprovisionRequest records that an apply takes up the request of cmd.
func (a *Agent) recordReprovisionRequest(cmd *mitev1.DesiredStateCommand) error {
	if err := os.MkdirAll(a.miteDir, 0755); err != nil {
		return fmt.Errorf("make the directory of the reprovision request: %w", err)
	}
	path := filepath.Join(a.miteDir, reprovisionRequestName)
	if err := os.WriteFile(path+".tmp", []byte(cmd.ReprovisionRequest), 0600); err != nil {
		return fmt.Errorf("write the reprovision request: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("replace the reprovision request: %w", err)
	}
	return nil
}

// dropManagedItemHashes makes the next walk of itemsYaml write each item that
// it declares.
func (a *Agent) dropManagedItemHashes(itemsYaml string) error {
	a.managedItemsMu.Lock()
	defer a.managedItemsMu.Unlock()
	return items.NewEngine(a.getJenkinsClient(), a.managedItemsPath()).DropHashes(itemsYaml)
}

// readMarker answers the convergence marker, or an empty marker when the file
// is absent or not readable.
func (a *Agent) readMarker() appliedMarker {
	m, _ := a.loadMarker()
	return m
}

// loadMarker reads the convergence marker file. An absent file is an empty
// marker. Any other read failure is an error, because the file can still hold
// claims. Backward-compatible: legacy single-line "hash [session]" form parses
// with sections == nil.
func (a *Agent) loadMarker() (appliedMarker, error) {
	data, err := os.ReadFile(a.lastAppliedHashPath())
	if errors.Is(err, fs.ErrNotExist) {
		return appliedMarker{}, nil
	}
	if err != nil {
		return appliedMarker{}, fmt.Errorf("read the convergence marker: %w", err)
	}
	return parseMarker(string(data)), nil
}

func parseMarker(data string) appliedMarker {
	lines := strings.Split(strings.TrimSpace(data), "\n")
	if len(lines) == 1 && !strings.Contains(lines[0], " ") {
		// Legacy single-hash, no session.
		return appliedMarker{composite: lines[0]}
	}
	// A marker with no session and no section also has one line.
	if len(lines) == 1 && !strings.HasPrefix(lines[0], "composite ") {
		fields := strings.Fields(lines[0])
		if len(fields) == 1 {
			return appliedMarker{composite: fields[0]}
		}
		return appliedMarker{composite: fields[0], session: fields[1]}
	}
	m := appliedMarker{sections: make(map[string]string)}
	for _, line := range lines {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 {
			continue
		}
		key, val := parts[0], parts[1]
		switch key {
		case "composite":
			m.composite = val
		case "session":
			m.session = val
		case "cell":
			m.cell = val == "true"
		case "tenants":
			m.tenants = strings.Split(val, ",")
		default:
			m.sections[key] = val
		}
	}
	return m
}

// isConvergedToLatest returns true when the on-disk convergence marker
// matches the cached latest DesiredStateHash.
func (a *Agent) isConvergedToLatest() bool {
	a.deferMu.Lock()
	hash := a.latestDesiredStateHash
	a.deferMu.Unlock()
	if hash == "" {
		return false
	}
	return a.readMarker().composite == hash
}

const fingerprintBaselineName = "last-live-fingerprint.hash"

// fingerprintBaselinePath returns the path to the baseline file.
func (a *Agent) fingerprintBaselinePath() string {
	return filepath.Join(a.miteDir, fingerprintBaselineName)
}

// captureLiveFingerprintBaseline exports live config, projects it onto
// managed paths, and writes the hash as the drift-detection baseline.
// Errors are logged and never fail the apply.
func (a *Agent) captureLiveFingerprintBaseline(ctx context.Context, appliedJCasC string) {
	export, err := a.getJenkinsClient().ExportConfig(ctx)
	if err != nil {
		a.Logger.Warn("failed to export config for drift baseline", "error", err)
		return
	}
	hash, err := projectAndHash(export, appliedJCasC)
	if err != nil {
		a.Logger.Warn("failed to hash drift baseline", "error", err)
		return
	}
	if hash == "" {
		return
	}
	if err := os.MkdirAll(a.miteDir, 0755); err != nil {
		a.Logger.Warn("failed to create mite dir for fingerprint baseline", "error", err)
		return
	}
	// Atomic write via temp file.
	tmp := a.fingerprintBaselinePath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(hash+"\n"), 0600); err != nil {
		a.Logger.Warn("failed to write fingerprint baseline temp", "error", err)
		return
	}
	if err := os.Rename(tmp, a.fingerprintBaselinePath()); err != nil {
		a.Logger.Warn("failed to atomically rename fingerprint baseline", "error", err)
	}
}

// writeMarker records a full apply. A failure is not fatal: the marker on disk
// then claims less than Jenkins holds, and the next push applies again.
func (a *Agent) writeMarker(m appliedMarker) {
	if m.composite == "" {
		return
	}
	if err := a.saveMarker(m); err != nil {
		a.Logger.Error("write convergence marker failed", "error", err)
	}
}

// saveMarker atomically persists the convergence marker.
func (a *Agent) saveMarker(m appliedMarker) error {
	if err := os.MkdirAll(a.miteDir, 0755); err != nil {
		return fmt.Errorf("make the directory of the convergence marker: %w", err)
	}
	var buf strings.Builder
	buf.WriteString("composite " + m.composite + "\n")
	if m.session != "" {
		buf.WriteString("session " + m.session + "\n")
	}
	for _, name := range markerSectionNames {
		if h, ok := m.sections[name]; ok {
			buf.WriteString(name + " " + h + "\n")
		}
	}
	if m.cell {
		buf.WriteString("cell true\n")
		if len(m.tenants) > 0 {
			buf.WriteString("tenants " + strings.Join(m.tenants, ",") + "\n")
		}
	}
	tmpFile := a.lastAppliedHashPath() + ".tmp"
	if err := os.WriteFile(tmpFile, []byte(buf.String()), 0600); err != nil {
		return fmt.Errorf("write the convergence marker: %w", err)
	}
	if err := os.Rename(tmpFile, a.lastAppliedHashPath()); err != nil {
		return fmt.Errorf("replace the convergence marker: %w", err)
	}
	return nil
}

// hasLastAppliedHash returns true if the convergence marker exists.
func (a *Agent) hasLastAppliedHash() bool {
	_, err := os.Stat(a.lastAppliedHashPath())
	return err == nil
}

// desiredSectionHashes computes per-section content hashes from a command,
// matching the operator-side computeChangedSections semantics.
func (a *Agent) desiredSectionHashes(cmd *mitev1.DesiredStateCommand) map[string]string {
	m := make(map[string]string, 5)
	if cmd.JcascYaml != "" {
		m["config"] = sha256hex([]byte(cmd.JcascYaml))
	}
	if cmd.RbacYaml != "" {
		m["rbac"] = sha256hex([]byte(cmd.RbacYaml))
	}
	if cmd.ItemsYaml != "" {
		m["items"] = sha256hex([]byte(cmd.ItemsYaml))
	}
	if cmd.Rehydration != nil {
		m["rehydration"] = cmd.Rehydration.ContentHash
	}
	return m
}

// allComponentsSucceeded returns true if every component present in the
// command was applied successfully. Empty (unset) components count as
// success (they were not requested).
// rehydrationConverged reports whether the marker already records the
// rehydration bundle of cmd. A command with no bundle is converged.
func rehydrationConverged(m appliedMarker, cmd *mitev1.DesiredStateCommand) bool {
	return cmd.Rehydration == nil || (m.sections != nil && m.sections["rehydration"] == cmd.Rehydration.ContentHash)
}

// itemsConverged reports whether the marker already records the items
// section of cmd. A command with no items is converged. A marker that
// records deferred deletions has no items section, so the push walks the
// items again.
func itemsConverged(m appliedMarker, cmd *mitev1.DesiredStateCommand) bool {
	return cmd.ItemsYaml == "" || (m.sections != nil && m.sections["items"] == sha256hex([]byte(cmd.ItemsYaml)))
}

func (a *Agent) allComponentsSucceeded(result *mitev1.DesiredStateResult, cmd *mitev1.DesiredStateCommand) bool {
	if cmd.JcascYaml != "" && !result.ConfigSuccess {
		return false
	}
	if cmd.RbacYaml != "" && !result.RbacSuccess {
		return false
	}
	if cmd.ItemsYaml != "" && !result.ItemsSuccess {
		return false
	}
	if cmd.Rehydration != nil && !result.RehydrationSuccess {
		return false
	}
	return true
}

// startHealthProbe periodically probes Jenkins health (GET /api/json) on a
// slower cadence (~60s), independent of the 15s gRPC heartbeat. The cached
// health is reported by sendHeartbeats without an extra Jenkins request.
func (a *Agent) startHealthProbe(ctx context.Context) {
	const probeInterval = 60 * time.Second
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	// Probe immediately on start to populate initial health.
	a.healthProbeTick(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.healthProbeTick(ctx)
		}
	}
}

// healthProbeTick performs a single Jenkins health probe and updates the
// cached health/version. It also triggers recovery actions when Jenkins
// transitions from unreachable back to healthy.
func (a *Agent) healthProbeTick(ctx context.Context) {
	client := a.getJenkinsClient()

	info, err := client.GetInfo(ctx)
	if err != nil {
		a.setHealth("unreachable", "")
		return
	}
	health := "healthy"
	if info.QuietingDown {
		health = "unhealthy"
	}
	a.setHealth(health, info.Version)
}

// startObservabilityProbe periodically probes Jenkins observability
// surfaces on a slower cadence (~60s), independent of heartbeat and
// health probing. It builds an ObservabilityReport and sends it to the
// operator.
func (a *Agent) startObservabilityProbe(ctx context.Context) {
	const probeInterval = 60 * time.Second
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	a.observabilityProbeTick(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.observabilityProbeTick(ctx)
		}
	}
}

// observabilityProbeTick performs a single observability probe pass:
// Jenkins API summary, Prometheus endpoint detection, and OpenTelemetry
// config detection. It builds and sends an ObservabilityReport.
func (a *Agent) observabilityProbeTick(ctx context.Context) {
	client := a.getJenkinsClient()
	report := &mitev1.ObservabilityReport{
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		TTLSeconds: 180,
	}

	var sources []*mitev1.ObservableSource
	var capabilities []string

	// Jenkins API summary.
	if ok, src := a.probeJenkinsAPI(ctx, client); ok {
		sources = append(sources, src)
		capabilities = append(capabilities, "jenkins.health")
		// Collect bounded job/build summary.
		if summary := a.collectJenkinsSummary(ctx, client); summary != nil {
			report.Summary = summary
			if summary.TotalJobs > 0 {
				capabilities = append(capabilities, "jenkins.jobs.summary")
			}
			if len(summary.RecentBuilds) > 0 {
				capabilities = append(capabilities, "jenkins.builds.recent")
			}
		}
	}
	// Prometheus endpoint detection.
	if ok, src := a.probePrometheusEndpoint(ctx, client); ok {
		sources = append(sources, src)
		if src.Status == "exposed" {
			capabilities = append(capabilities, "jenkins.metrics.endpoint")
		}
	}
	// OpenTelemetry config detection.
	if ok, src := a.probeOpenTelemetry(ctx, client); ok {
		sources = append(sources, src)
		if src.Status == "configured" || src.Status == "exposed" {
			capabilities = append(capabilities, "jenkins.traces.exporting")
		}
	}

	report.Sources = sources
	report.Capabilities = capabilities

	err := a.send(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_ObservabilityReport{ObservabilityReport: report},
	})
	if err != nil {
		a.Logger.Warn("observability report send failed", "error", err)
	}
}

// startFingerprintTicker runs the live-drift fingerprint on a configurable
// interval, decoupled from the 15s heartbeat.
func (a *Agent) startFingerprintTicker(ctx context.Context) {
	// Poll the interval at ≤60s so disable/interval changes take effect promptly.
	const pollInterval = 60 * time.Second
	var lastFingerprint time.Time
	for {
		a.deferMu.Lock()
		intervalSec := a.liveFingerprintIntervalSec
		a.deferMu.Unlock()

		if intervalSec < 0 {
			// Disabled — poll every 60s so re-enable is detected.
			select {
			case <-ctx.Done():
				return
			case <-time.After(pollInterval):
			}
			continue
		}
		if intervalSec == 0 {
			intervalSec = 600
		}
		if intervalSec < 60 {
			intervalSec = 60
		}

		wait := pollInterval
		if elapsed := time.Since(lastFingerprint); elapsed < time.Duration(intervalSec)*time.Second {
			wait = time.Duration(intervalSec)*time.Second - elapsed
			if wait > pollInterval {
				wait = pollInterval
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		if time.Since(lastFingerprint) >= time.Duration(intervalSec)*time.Second {
			a.runFingerprintTick()
			lastFingerprint = time.Now()
		}
	}
}

const (
	certRenewalCheckInterval = 10 * time.Minute
	certRenewalThresholdNum  = 7
	certRenewalThresholdDen  = 10
)

// shouldRenewCert reports whether a certificate with the given validity window
// has crossed the certRenewalThresholdNum/certRenewalThresholdDen fraction of
// its lifetime. Integer comparison (elapsed*den >= lifetime*num) avoids float
// rounding at the durations involved here.
func shouldRenewCert(notBefore, notAfter time.Time) bool {
	lifetime := notAfter.Sub(notBefore)
	elapsed := time.Since(notBefore)
	return elapsed*certRenewalThresholdDen >= lifetime*certRenewalThresholdNum
}

// startCertRenewalLoop proactively renews the mTLS client certificate once it
// crosses the renewal threshold, so long-running mite processes never rely on
// a pod restart to pick up a fresh cert before expiry.
//
// client is the session's own client. The loop never reads a.client, which
// the run loop replaces on the next connect.
func (a *Agent) startCertRenewalLoop(ctx context.Context, client mitev1.MiteClient) {
	ticker := time.NewTicker(certRenewalCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.certMu.Lock()
			cert := a.cert
			a.certMu.Unlock()
			if cert == nil || cert.Leaf == nil {
				continue
			}
			if !shouldRenewCert(cert.Leaf.NotBefore, cert.Leaf.NotAfter) {
				continue
			}
			if err := a.renewWithExistingKeypair(ctx, client); err != nil {
				a.Logger.Warn("cert renewal failed, will retry", "error", err)
				continue
			}
			a.certMu.Lock()
			newNotAfter := a.cert.Leaf.NotAfter
			a.certMu.Unlock()
			a.Logger.Info("mite cert renewed", "new_not_after", newNotAfter)
		}
	}
}

// runFingerprintTick performs a single fingerprint cycle: exports live config,
// computes the projected hash, and compares it to the baseline.
func (a *Agent) runFingerprintTick() {
	tickCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	export, err := a.getJenkinsClient().ExportConfig(tickCtx)
	if err != nil {
		a.Logger.Warn("fingerprint export failed, skipping tick", "error", err)
		return
	}

	appliedPath := filepath.Join(a.miteDir, "last-jcasc.yaml")
	applied, err := os.ReadFile(appliedPath)
	if err != nil {
		a.Logger.Warn("fingerprint: failed to read applied JCasC", "error", err)
		return
	}

	liveHash, err := projectAndHash(export, string(applied))
	if err != nil {
		a.Logger.Warn("fingerprint: hash failed, skipping tick", "error", err)
		return
	}

	if liveHash == "" {
		return
	}

	baselineData, err := os.ReadFile(a.fingerprintBaselinePath())
	if err == nil {
		baselineHash := strings.TrimSpace(string(baselineData))
		a.deferMu.Lock()
		a.liveConfigHash = liveHash
		a.liveDrift = liveHash != baselineHash
		a.deferMu.Unlock()
		return
	}

	// No baseline yet. Bootstrap it only when converged to the latest desired hash.
	if a.isConvergedToLatest() {
		if err := os.MkdirAll(a.miteDir, 0755); err != nil {
			a.Logger.Warn("fingerprint: failed to create mite dir for bootstrap", "error", err)
			return
		}
		tmp := a.fingerprintBaselinePath() + ".tmp"
		if err := os.WriteFile(tmp, []byte(liveHash+"\n"), 0600); err != nil {
			a.Logger.Warn("fingerprint: failed to write bootstrap baseline", "error", err)
			return
		}
		if err := os.Rename(tmp, a.fingerprintBaselinePath()); err != nil {
			a.Logger.Warn("fingerprint: failed to rename bootstrap baseline", "error", err)
			return
		}
	}
	a.deferMu.Lock()
	a.liveConfigHash = liveHash
	a.liveDrift = false
	a.deferMu.Unlock()
}

// probeJenkinsAPI probes Jenkins for a bounded API summary. Returns a
// source observation and populates the report with job/build data.
func (a *Agent) probeJenkinsAPI(ctx context.Context, client *jenkins.Client) (bool, *mitev1.ObservableSource) {
	info, err := client.GetInfo(ctx)
	if err != nil {
		return false, &mitev1.ObservableSource{
			Provider: "jenkins-api",
			Status:   "unavailable",
			Error:    err.Error(),
		}
	}
	_ = info
	return true, &mitev1.ObservableSource{
		Provider: "jenkins-api",
		Status:   "exposed",
	}
}

// collectJenkinsSummary fetches a bounded job/build summary from
// Jenkins and returns it as an observability summary payload.
func (a *Agent) collectJenkinsSummary(ctx context.Context, client *jenkins.Client) *mitev1.ObservabilitySummary {
	js, err := client.GetJobSummary(ctx)
	if err != nil {
		return nil
	}
	if js == nil || js.TotalJobs == 0 {
		return nil
	}
	running, err := client.GetRunningBuilds(ctx)
	if err != nil {
		return nil
	}
	var builds []*mitev1.ObservabilityBuild
	for _, b := range js.RecentBuilds {
		builds = append(builds, &mitev1.ObservabilityBuild{
			JobName:         b.JobName,
			BuildNumber:     b.BuildNumber,
			Status:          b.Status,
			StartedAt:       b.StartedAt,
			DurationSeconds: b.DurationSeconds,
			URL:             b.URL,
		})
	}
	return &mitev1.ObservabilitySummary{
		TotalJobs:     js.TotalJobs,
		RunningBuilds: running.Running,
		RecentBuilds:  builds,
	}
}

// probePrometheusEndpoint checks whether Jenkins exposes the
// Prometheus plugin endpoint. It sends an HTTP GET to /prometheus/.
func (a *Agent) probePrometheusEndpoint(ctx context.Context, client *jenkins.Client) (bool, *mitev1.ObservableSource) {
	err := a.prometheusReachable(ctx, client)
	if err != nil {
		return false, &mitev1.ObservableSource{
			Provider: "prometheus",
			Status:   "unavailable",
			Error:    err.Error(),
		}
	}
	return true, &mitev1.ObservableSource{
		Provider: "prometheus",
		Status:   "exposed",
		Hints:    map[string]string{"endpoint": "/prometheus/"},
	}
}

// prometheusReachable sends a request to the Jenkins Prometheus
// endpoint and returns nil if it responds (any non-error response).
func (a *Agent) prometheusReachable(ctx context.Context, client *jenkins.Client) error {
	info, err := client.GetInfo(ctx)
	if err != nil {
		return err // Jenkins itself is unreachable; can't check Prometheus
	}
	_ = info

	// Issue a GET to /prometheus/. If the plugin is installed the
	// endpoint will respond; if not, Jenkins returns 404 and we
	// treat that as unavailable.
	resp, err := client.DoGet(ctx, "/prometheus/")
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("prometheus plugin not installed")
	}
	return nil
}

// probeOpenTelemetry checks whether OpenTelemetry configuration
// appears present in Jenkins. Conservative detection based on
// plugin or config evidence.
func (a *Agent) probeOpenTelemetry(ctx context.Context, client *jenkins.Client) (bool, *mitev1.ObservableSource) {
	return false, nil
}

// string if the file cannot be read.
func (a *Agent) fileHash(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// sha256hex returns the hex-encoded SHA-256 hash of data.
func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// computeStateHash combines the config, plugins, RBAC, and items hashes
// into a single state hash. A section hash is empty when its file is
// missing, so each part is framed with its name and length. Without the
// frame, a missing section would let the next section take its place.
func computeStateHash(configHash, pluginsHash, rbacHash, itemsHash string) string {
	h := sha256.New()
	for _, part := range []struct{ name, body string }{
		{"config", configHash}, {"plugins", pluginsHash}, {"rbac", rbacHash}, {"items", itemsHash},
	} {
		fmt.Fprintf(h, "%s:%d:", part.name, len(part.body))
		_, _ = io.WriteString(h, part.body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// buildContentResponse answers a ContentRequest from the last-applied files
// in miteDir. Every credential value is redacted before it leaves the pod,
// because the answer reaches any caller with controller read access. The
// files on disk stay unredacted: the convergence hashes read them.
func buildContentResponse(miteDir, requestID string) *mitev1.ContentResponse {
	return &mitev1.ContentResponse{
		RequestId:  requestID,
		JcascYaml:  secretredact.JCasC(readFileEmpty(filepath.Join(miteDir, "last-jcasc.yaml"))),
		ItemsYaml:  secretredact.Items(readFileEmpty(filepath.Join(miteDir, "last-items.yaml"))),
		PluginsTxt: readFileEmpty(filepath.Join(miteDir, "last-plugins.txt")),
	}
}

// readFileEmpty reads a file's content, returning "" if the file does not exist,
// cannot be read, or exceeds maxSize (defaults to 4 MB — the gRPC/NATS message limit).
func readFileEmpty(path string) string {
	const maxSize = 4 * 1024 * 1024
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxSize {
		return ""
	}
	return string(data)
}

// ---------------------------------------------------------------------------
// Plugin inventory collection
// ---------------------------------------------------------------------------

const (
	// pluginInventoryResendInterval is the minimum time between inventory
	// pushes on stream re-establishment (heartbeatInterval × 20 = 5 minutes).
	pluginInventoryResendInterval = 20 * 15 * time.Second
	// pluginInventoryCollectTimeout bounds a single collection attempt.
	pluginInventoryCollectTimeout = 25 * time.Second
)

// startPluginInventoryCollector periodically collects the installed plugin
// inventory from Jenkins. It runs in its own goroutine with its own timeout
// so a hung Jenkins never blocks the heartbeat send path.
func (a *Agent) startPluginInventoryCollector(ctx context.Context) {
	// Collect immediately on start, and push it. The push is NOT optional here:
	// the heartbeat goroutine reads the latched inventory's hash as soon as it
	// exists, so collecting without pushing advertises a hash the operator has
	// no inventory for. It then marks the controller stale and self-heals with a
	// COLLECT_PLUGIN_INVENTORY round-trip — on every mite start and reconnect —
	// to fetch an inventory the mite had already collected.
	a.collectAndLatch(ctx)
	a.maybePushInventory(ctx)

	ticker := time.NewTicker(a.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.collectAndLatch(ctx)
			// After each collection, check if we should push.
			a.maybePushInventory(ctx)
		}
	}
}

// collectAndLatch runs a single collection attempt and stores the result
// in the atomic pointer. It uses a plugininv.CollectSelection with the
// Jenkins client implementing the jenkinsPluginAPI seam and the plugins
// directory as the filesystem fallback.
func (a *Agent) collectAndLatch(ctx context.Context) {
	collectCtx, cancel := context.WithTimeout(ctx, pluginInventoryCollectTimeout)
	defer cancel()

	client := a.getJenkinsClient()
	if client == nil {
		return
	}

	// Use os.DirFS for the plugins directory as the filesystem fallback.
	pluginsDir := filepath.Join(jenkinsHome, "plugins")
	fsys := os.DirFS(pluginsDir)

	inv := plugininv.CollectSelection(collectCtx, client, fsys)
	// Normalize BEFORE publishing, while this goroutine is still the only
	// owner. Hash() normalizes a copy (it must not mutate a pointee shared with
	// the heartbeat goroutine), so without this the serialized records would be
	// the raw ones — duplicates and all — while the hash described the deduped
	// canonical set, and the reported version of a duplicated plugin would
	// depend on collection order.
	inv.Normalize()
	a.pluginInventory.Store(&inv)
}

// maybePushInventory determines whether the inventory should be pushed
// over the command stream and does so if needed. Called after each
// collection tick and on stream re-establishment.
func (a *Agent) maybePushInventory(ctx context.Context) {
	inv := a.pluginInventory.Load()
	if inv == nil {
		return
	}

	hash := inv.Hash()
	source := inv.Source
	failed := inv.CollectionFailed

	a.pluginInventoryMu.Lock()
	force := a.pushOnCollect
	if !force {
		// Nothing changed.
		if hash == a.lastPushedHash && source == a.lastPushedSource &&
			failed == a.lastPushedFailed {
			a.pluginInventoryMu.Unlock()
			return
		}
	}
	a.pushOnCollect = false
	a.pluginInventoryMu.Unlock()

	a.pushInventoryUnlocked(ctx, inv)
}

// pushInventoryUnlocked sends the PluginInventory message over the stream.
// It takes sendMu. The caller must have already checked the push condition.
func (a *Agent) pushInventoryUnlocked(_ context.Context, inv *plugininv.Inventory) {
	pi := inventoryToProto(inv)

	msg := &mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_PluginInventory{PluginInventory: pi},
	}
	if err := a.send(msg); err != nil {
		a.Logger.Warn("plugin inventory push failed", "error", err)
		return
	}

	// Record the successfully pushed state.
	hash := inv.Hash()
	a.pluginInventoryMu.Lock()
	a.lastPushedHash = hash
	a.lastPushedSource = inv.Source
	a.lastPushedFailed = inv.CollectionFailed
	a.lastPushTime = time.Now()
	a.pluginInventoryMu.Unlock()
}

// resendInventoryIfStale is called on stream re-establishment. It re-pushes
// the inventory only if enough time has passed since the last push.
func (a *Agent) resendInventoryIfStale(ctx context.Context) {
	inv := a.pluginInventory.Load()
	if inv == nil {
		return
	}

	a.pluginInventoryMu.Lock()
	elapsed := time.Since(a.lastPushTime)
	a.pluginInventoryMu.Unlock()

	if elapsed >= pluginInventoryResendInterval {
		a.pushInventoryUnlocked(ctx, inv)
	}
}

// triggerCollectionAndPush unconditionally re-collects and pushes the
// inventory. Called by the COLLECT_PLUGIN_INVENTORY command.
func (a *Agent) triggerCollectionAndPush(ctx context.Context) error {
	collectCtx, cancel := context.WithTimeout(ctx, pluginInventoryCollectTimeout)
	defer cancel()

	client := a.getJenkinsClient()
	pluginsDir := filepath.Join(jenkinsHome, "plugins")
	fsys := os.DirFS(pluginsDir)

	inv := plugininv.CollectSelection(collectCtx, client, fsys)
	inv.Normalize() // canonical before publish; see collectInventory
	a.pluginInventory.Store(&inv)

	a.pluginInventoryMu.Lock()
	a.lastPushedHash = "" // force push
	a.pluginInventoryMu.Unlock()

	a.pushInventoryUnlocked(ctx, &inv)
	if inv.CollectionFailed {
		return fmt.Errorf("plugin inventory collection failed: %s", inv.CollectionError)
	}
	return nil
}

// inventoryToProto converts a plugininv.Inventory to the proto form.
// Applies the degradation ladder: if the marshalled MiteMessage would
// exceed ~900 KiB (leaving headroom below NATS' 1 MiB limit), first
// drops optional edges, then all edges.
func inventoryToProto(inv *plugininv.Inventory) *mitev1.PluginInventory {
	const maxBudget = 900 * 1024

	pi := &mitev1.PluginInventory{
		InstalledPluginsHash: inv.Hash(),
		CollectedAt:          inv.CollectedAt.Format(time.RFC3339),
		Source:               inv.Source,
		CollectionFailed:     inv.CollectionFailed,
		CollectionError:      inv.CollectionError,
	}

	// Build plugin list with all deps.
	pi.Plugins = recordsToProto(inv.Records, false, false)
	pi.Degraded = inv.Source == plugininv.SourceFilesystem

	// Measure marshalled size.
	msg := &mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_PluginInventory{PluginInventory: pi},
	}
	data, _ := msg.MarshalJSON()
	if len(data) <= maxBudget {
		return pi
	}

	// Step 1: drop optional edges.
	pi.OptionalEdgesDropped = true
	pi.Plugins = recordsToProto(inv.Records, true, false)
	msg.Message = &mitev1.MiteMessage_PluginInventory{PluginInventory: pi}
	data, _ = msg.MarshalJSON()
	if len(data) <= maxBudget {
		return pi
	}

	// Step 2: drop all edges.
	pi.AllEdgesDropped = true
	pi.Truncated = true
	pi.Plugins = recordsToProto(inv.Records, false, true)
	return pi
}

// recordsToProto converts a slice of Records to proto InstalledPlugins.
// dropOptional: omit optional deps. dropAll: omit all deps.
func recordsToProto(records []plugininv.Record, dropOptional, dropAll bool) []*mitev1.InstalledPlugin {
	out := make([]*mitev1.InstalledPlugin, 0, len(records))
	for _, r := range records {
		ip := &mitev1.InstalledPlugin{
			Name:     r.Name,
			Version:  r.Version,
			Enabled:  triToString(r.Enabled),
			Detached: triToString(r.Detached),
			Bundled:  triToString(r.Bundled),
		}
		if !dropAll {
			for _, d := range r.Deps {
				if dropOptional && d.Optional {
					continue
				}
				ip.Deps = append(ip.Deps, &mitev1.PluginDep{
					Name:     d.Name,
					Min:      d.Min,
					Optional: d.Optional,
				})
			}
		}
		out = append(out, ip)
	}
	return out
}

// triToString converts a plugininv.Tri to its JSON string form.
func triToString(t plugininv.Tri) string {
	switch t {
	case plugininv.TriTrue:
		return "true"
	case plugininv.TriFalse:
		return "false"
	default:
		return ""
	}
}
