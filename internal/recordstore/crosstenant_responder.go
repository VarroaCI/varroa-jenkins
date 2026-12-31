package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/strictjson"
)

// crossTenantQueueGroup is the NATS queue group the recorder's
// cross-tenant responder joins, so more than one recorder replica shares
// the subscription.
const crossTenantQueueGroup = "recorder"

// crossTenantTimeout bounds one cross-tenant request's database work, so
// a stalled Postgres connection does not hold the responder goroutine
// open indefinitely. It follows the claim, owner, and tenant-sync
// responders' own bound; design.md D14's shorter wire-level budgets
// belong to the gateway and the plugin, not to this internal safety
// bound.
const crossTenantTimeout = 10 * time.Second

// crossTenantBlobSigner is the subset of blob.Store the artifact_url
// kind needs: minting a signed read URL for a recorded key. It stays a
// narrow local interface, matching ObjectDeleter's precedent
// (retention_objects.go), because this responder never puts, appends,
// reads, or deletes an object.
type crossTenantBlobSigner interface {
	SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// CrossTenantDeps carries every dependency the cross-tenant responder
// needs to answer one request.
type CrossTenantDeps struct {
	Pool        *pgxpool.Pool
	Evaluator   *GrantEvaluator
	Reader      Reader
	Blob        crossTenantBlobSigner
	Conn        *bus.Conn
	Metrics     *CrossTenantMetrics
	LockMetrics *FleetLockMetrics
	// LockNotifier publishes the lock notifications the responder's lock
	// kinds owe after their own transaction commits. A nil LockNotifier
	// publishes nothing, so a test with no bus keeps working.
	LockNotifier *RunNotifier
	// AgentTaskDeps holds what the three task kinds need. Their handlers get
	// this value and the pool alone.
	AgentTaskDeps
}

// AgentTaskDeps is what the handlers of the three task kinds may use besides
// the pool. It holds no connection for a request, because these handlers do
// only database work.
type AgentTaskDeps struct {
	// AgentTasks is true when VARROA_AGENT_TASKS is 1.
	AgentTasks bool
	// Cluster is the cluster of the recorder.
	Cluster string
	// DashboardURL starts the link of a task run. An empty value and a value
	// that taskDashboard refuses give no link.
	DashboardURL string
	// Runs publishes the task notification after the commit. A nil value
	// publishes nothing.
	Runs *RunNotifier
	// OnReservation runs after the commit of each new reservation. It can be
	// nil. It must not block.
	OnReservation func()
}

// RegisterCrossTenantResponder subscribes to bus.LedgerCrossTenantSubject
// with queue group "recorder". The returned Responder subscribes again after a denial and stops
// when unsubscribed. It registers its own CrossTenantMetrics on mp;
// registration failure is logged and the responder still starts, with
// that instrument counting nothing. lockMetrics is the one
// FleetLockMetrics the caller also wires into the maintenance round's
// MaintenanceConfig: the three gauges and the expired counter are one
// shared instrument set, registered once, never twice on the same
// meter. notifier publishes the lock notifications of the three lock
// kinds and of the three task kinds, and a nil notifier publishes nothing.
// tasks holds the settings of the three task kinds.
func RegisterCrossTenantResponder(mp metric.MeterProvider, conn *bus.Conn, pool *pgxpool.Pool, store crossTenantBlobSigner, lockMetrics *FleetLockMetrics, notifier *RunNotifier, tasks AgentTaskDeps, logger *slog.Logger) (*bus.Responder, error) {
	if logger == nil {
		logger = slog.Default()
	}
	metrics, err := NewCrossTenantMetrics(mp)
	if err != nil {
		logger.Warn("cross-tenant metrics registration failed; the cross-tenant responder starts anyway", "error", err)
	}
	tasks.Runs = notifier
	logTaskDashboard(logger, tasks)
	deps := CrossTenantDeps{
		Pool:          pool,
		Evaluator:     NewGrantEvaluator(pool),
		Reader:        NewReader(pool),
		Blob:          store,
		Conn:          conn,
		Metrics:       metrics,
		LockMetrics:   lockMetrics,
		LockNotifier:  notifier,
		AgentTaskDeps: tasks,
	}
	handler := func(data []byte) []byte {
		return handleCrossTenantBytes(logger, deps, data)
	}
	return conn.ServeRequests(bus.LedgerCrossTenantSubject, crossTenantQueueGroup, handler)
}

// handleCrossTenantBytes decodes a CrossTenantRequest, dispatches it by
// Kind, and encodes the CrossTenantResponse. A body the decoder rejects
// answers code=INTERNAL, because a request the recorder cannot read
// carries no valid kind either. The decode also refuses a key that is not
// the exact name of its field and a repeated key, because such a key could
// replace a value that the gateway verified.
func handleCrossTenantBytes(logger *slog.Logger, deps CrossTenantDeps, data []byte) []byte {
	var req CrossTenantRequest
	if err := strictjson.Decode(data, &req); err != nil {
		logger.Warn("cross-tenant request decode failed", "error", err)
		out, _ := json.Marshal(CrossTenantResponse{Code: CodeInternal, Error: "malformed cross-tenant request"})
		return out
	}

	ctx, cancel := context.WithTimeout(context.Background(), crossTenantTimeout)
	defer cancel()

	resp := dispatchCrossTenant(ctx, deps, req)
	out, err := json.Marshal(resp)
	if err != nil {
		logger.Error("cross-tenant response encode failed", "kind", req.Kind, "error", err)
		out, _ = json.Marshal(CrossTenantResponse{Kind: req.Kind, Code: CodeInternal, Error: "encode cross-tenant response"})
	}
	return out
}

// dispatchCrossTenant runs req against the kind its Kind field names.
// An error a handler returns is a system fault, never a policy veto:
// dispatchCrossTenant maps it through classifyDBError, the same mapping
// the claim path uses, so a Postgres outage answers UNAVAILABLE and
// every other fault answers INTERNAL. A kind outside the eleven allocated
// values answers INTERNAL on its own, with no database read: the
// gateway relay already rejects it, but this subject accepts requests
// from no other guard.
func dispatchCrossTenant(ctx context.Context, deps CrossTenantDeps, req CrossTenantRequest) CrossTenantResponse {
	var (
		resp CrossTenantResponse
		err  error
	)
	switch req.Kind {
	case CrossTenantKindBuild:
		resp, err = handleCrossTenantBuild(ctx, deps, req)
	case CrossTenantKindStatus:
		resp, err = handleCrossTenantStatus(ctx, deps, req)
	case CrossTenantKindLastSuccessful:
		resp, err = handleCrossTenantLastSuccessful(ctx, deps, req)
	case CrossTenantKindArtifactList:
		resp, err = handleCrossTenantArtifactList(ctx, deps, req)
	case CrossTenantKindArtifactURL:
		resp, err = handleCrossTenantArtifactURL(ctx, deps, req)
	case CrossTenantKindLockAcquire:
		resp, err = handleCrossTenantLockAcquire(ctx, deps, req)
	case CrossTenantKindLockRenew:
		resp, err = handleCrossTenantLockRenew(ctx, deps, req)
	case CrossTenantKindLockRelease:
		resp, err = handleCrossTenantLockRelease(ctx, deps, req)
	case CrossTenantKindTaskStart:
		resp, err = taskStart(ctx, deps.Pool, deps.AgentTaskDeps, req)
	case CrossTenantKindTaskStatus:
		resp, err = taskStatus(ctx, deps.Pool, deps.AgentTaskDeps, req)
	case CrossTenantKindTaskCancel:
		resp, err = taskCancel(ctx, deps.Pool, deps.AgentTaskDeps, req)
	default:
		resp = CrossTenantResponse{Kind: req.Kind, Code: CodeInternal,
			Error: fmt.Sprintf("unknown cross-tenant request kind %q", req.Kind)}
		deps.Metrics.addRequest(ctx, req.Kind, crossTenantRequestOutcome(resp))
		return resp
	}
	if err != nil {
		resp = CrossTenantResponse{Kind: req.Kind, Code: classifyDBError(err), Error: err.Error()}
		deps.Metrics.addRequest(ctx, req.Kind, crossTenantRequestOutcome(resp))
		return resp
	}
	resp.Kind = req.Kind
	switch {
	case resp.maskedVeto != "":
		deps.Metrics.addGrantDenied(ctx, crossTenantGrantDenialReason(resp.maskedVeto))
	case resp.ReasonCode == ReasonCrossTenant:
		deps.Metrics.addGrantDenied(ctx, crossTenantGrantDenialReason(resp.Message))
	}
	deps.Metrics.addRequest(ctx, req.Kind, crossTenantRequestOutcome(resp))
	return resp
}
