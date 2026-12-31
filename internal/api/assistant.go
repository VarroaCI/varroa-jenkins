package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/datashare"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/sealedkey"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/pgdial"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// assistantMaxBody caps the size of one assistant request body. The message
// limit is 8000 characters, and the rest of a request is small.
const assistantMaxBody = 64 << 10

// Assistant error codes. Each answers a 4xx or 5xx body with a code field.
const (
	assistantErrDisabled      = "assistant_disabled"
	assistantErrKeyUnavail    = "assistant_key_unavailable"
	assistantErrOff           = "assistant_off"
	assistantErrBusy          = "assistant_busy"
	assistantErrPromptNoStart = "prompt_not_startable"
	assistantErrKillSwitch    = "kill_switch"
	// assistantErrApprovalExpired answers a decision on an approval whose
	// expiry passed. The decision is refused and the session is not resumed.
	assistantErrApprovalExpired = "approval_expired"
	// assistantErrTenantAgent answers a message to a Tenant agent session. Its
	// turns come from the runner, so a person cannot add one.
	assistantErrTenantAgent = "tenant_agent_session"
	// assistantErrAgentTask answers a message to a task run. Its task alone
	// writes to it.
	assistantErrAgentTask = "agent_task_session"
	// assistantErrDataLevel refuses a continuation whose data level dropped since the session started.
	assistantErrDataLevel = "data_level_lowered"
)

// AssistantRuntime holds the parts of the assistant that the BFF wires at
// start. A nil *AssistantRuntime on Dependencies turns every assistant route
// off.
type AssistantRuntime struct {
	// Live holds the AssistantConfig snapshot. A handler reads one snapshot
	// with snap and uses it for the whole request.
	Live *assistantconfig.Live
	// Operator reads and writes the AssistantConfig object. Nil turns the
	// config routes off.
	Operator AssistantOperator
	// SecretsEngine says that the secrets engine is on. While it is false, a config
	// write that adds or changes an engine reference is refused.
	SecretsEngine bool
	// Store is the session store. The BFF wraps it with newNotifyingStore.
	Store store.Store
	// HostFor returns the tool host that acts as the caller.
	HostFor func(*auth.Claims) loop.ToolHost
	// HostForOrigin returns the tool host that acts as the caller and stamps
	// origin on its activity. A Tenant agent approval uses it with the
	// tenant_agent origin.
	HostForOrigin func(*auth.Claims, string) loop.ToolHost
	// Sealer opens and seals user keys. Nil turns PUT /me/assistant/key off.
	Sealer  *sealedkey.Sealer
	Owner   string
	Cluster string
	// Publish sends one bus message. Nil turns notifications off.
	Publish func(subject string, data []byte) error
	Logger  *slog.Logger
	Now     func() time.Time

	wg sync.WaitGroup
}

func (rt *AssistantRuntime) now() time.Time {
	if rt.Now == nil {
		return time.Now().UTC()
	}
	return rt.Now().UTC()
}

func (rt *AssistantRuntime) logger() *slog.Logger {
	if rt.Logger == nil {
		return slog.Default()
	}
	return rt.Logger
}

// Wait blocks until every started run returns. Tests use it.
func (rt *AssistantRuntime) Wait() { rt.wg.Wait() }

// snap returns the AssistantConfig snapshot of the current request or run.
// A runtime without a Live value reads the absent-object defaults.
func (rt *AssistantRuntime) snap() *assistantconfig.Snapshot {
	if rt.Live == nil {
		return assistantconfig.Build(nil, nil, "")
	}
	return rt.Live.Load()
}

// RunConfig is the only builder of a loop.RunConfig. The approval and
// message handlers use it too, so every run reads the same settings. snap is
// the snapshot the caller read for its request.
func (rt *AssistantRuntime) RunConfig(snap *assistantconfig.Snapshot, claims *auth.Claims, s agent.Session, key provider.Key, tenants datashare.TenantResolver) loop.RunConfig {
	return loop.RunConfig{
		Host:        rt.HostFor(claims),
		DecideWrite: loop.AlwaysApprove,
		DaySpend: func(ctx context.Context) (int64, int64, error) {
			total, err := rt.Store.DaySpend(ctx, s.Principal)
			return total, snap.Config.Budgets.UserDay, err
		},
		Provider:       providerFor(snap, s.Provider),
		Key:            key,
		KeyFor:         keyFor(snap, s),
		Model:          s.Model,
		Store:          rt.Store,
		SessionID:      s.ID,
		Owner:          rt.Owner,
		SessionBudget:  snap.Config.Budgets.Session,
		StepBudget:     snap.Config.Budgets.Steps,
		ApprovalExpiry: snap.Config.ApprovalExpiry,
		Tenants:        tenants,
		TenantLevels: func(ctx context.Context) (map[string]agent.DataSharing, error) {
			g, err := rt.Store.GetSettings(ctx, agent.ScopeGlobal)
			if err != nil {
				return nil, err
			}
			return g.TenantDataSharing, nil
		},
		Logger: rt.logger(),
		Now:    rt.now,
	}
}

// keyFor returns the key read of each model call for a session whose provider has an
// engine reference, and nil for each other session. A key of the user wins.
func keyFor(snap *assistantconfig.Snapshot, s agent.Session) func(context.Context) (provider.Key, error) {
	e, ok := snap.Registry.Get(s.Provider)
	if !ok || !e.Endpoint.KeyFromSource || s.KeySource == agent.KeySourceUser {
		return nil
	}
	return func(ctx context.Context) (provider.Key, error) { return snap.Registry.KeyFor(ctx, s.Provider) }
}

// providerFor returns the adapter of a provider name, or nil. A nil adapter
// makes the provider call fail, which ends the session as a provider error.
func providerFor(snap *assistantconfig.Snapshot, name string) provider.Provider {
	e, ok := snap.Registry.Get(name)
	if !ok {
		return nil
	}
	return e.Provider
}

// startRun runs the loop in its own goroutine. The run uses a background
// context, so a finished request does not stop it.
func (rt *AssistantRuntime) startRun(cfg loop.RunConfig, trig loop.Trigger) {
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		if err := loop.Run(context.Background(), cfg, trig); err != nil {
			rt.logger().Error("assistant run failed", "session", cfg.SessionID.String(), "error", err.Error())
		}
	}()
}

// assistantTenantLookup maps a run or a tenant to its tenant for the caller.
// A lookup that finds nothing returns the empty tenant.
type assistantTenantLookup struct {
	s      *Server
	claims *auth.Claims
}

func (l assistantTenantLookup) RunTenant(ctx context.Context, runID string) (string, error) {
	if l.s.deps.RecordStore == nil {
		return "", nil
	}
	run, _, err := l.s.deps.RecordStore.GetRun(ctx, runID)
	if err != nil {
		return "", nil //nolint:nilerr // a run the lookup cannot find has no tenant to share data with
	}
	return run.Tenant, nil
}

func (l assistantTenantLookup) TenantTenant(ctx context.Context, tenant string) (string, error) {
	refs, serr := l.s.resolveTenantTenants(ctx, l.claims, tenant)
	if fault := resolveFault(serr); fault != nil {
		// A tenant that the resolver cannot read now can hold a lower data
		// level, so the check fails and does not use the session level.
		return "", fault
	}
	if serr != nil || len(refs) == 0 {
		return "", nil //nolint:nilerr // an unresolved tenant has no tenant to share data with
	}
	return refs[0].Tenant, nil
}

// TenantExists reads the Tenant objects of the core cluster. The tenant of a linked
// task run is always one of them.
func (l assistantTenantLookup) TenantExists(tenant string) bool {
	return TaskTenantExists(l.s.deps, tenant)
}

// TaskTenantExists reports whether the cache of the agent tasks holds a Tenant with the
// name. It answers false while the cache is absent or not complete.
func TaskTenantExists(deps *Dependencies, tenant string) bool {
	src := deps.AgentTaskSource
	return src != nil && src.Synced() && slices.ContainsFunc(src.Snapshot().Tenants, func(t v1alpha1.Tenant) bool { return t.Name == tenant })
}

// assistantOrDisabled returns the runtime, or writes the disabled answer.
func (s *Server) assistantOrDisabled(w http.ResponseWriter) (*AssistantRuntime, bool) {
	if s.deps.Assistant == nil {
		writeAssistantError(s, w, http.StatusServiceUnavailable, assistantErrDisabled, "the assistant is not enabled")
		return nil, false
	}
	return s.deps.Assistant, true
}

// writeAssistantError writes an error body with a code field.
func writeAssistantError(s *Server, w http.ResponseWriter, status int, code, msg string) {
	s.writeJSONErrorStatus(w, status, msg, map[string]any{"code": code})
}

// assistantStoreError writes the answer of a store error.
func (s *Server) assistantStoreError(w http.ResponseWriter, err error) {
	s.writeServiceError(w, s.assistantStoreFault(err))
}

// assistantStoreFault maps a store error. A missing row is 404, an expired
// approval is 409 approval_expired, a state conflict is 409 assistant_busy,
// an old schema is 503 assistant_disabled, a database that does not answer is
// 503 record_store_unreachable, and anything else is 500. The schema case
// comes first, so an old schema never reads as an outage.
func (s *Server) assistantStoreFault(err error) *ServiceError {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &ServiceError{Status: http.StatusNotFound, Message: "not found"}
	case errors.Is(err, store.ErrExpired):
		return &ServiceError{Status: http.StatusConflict, Code: assistantErrApprovalExpired, Message: "the approval expired"}
	case errors.Is(err, store.ErrConflict):
		return &ServiceError{Status: http.StatusConflict, Code: assistantErrBusy, Message: "the session changed; reload and try again"}
	case errors.Is(err, recordstore.ErrSchemaTooOld), errors.Is(err, store.ErrSchemaTooOld):
		return &ServiceError{Status: http.StatusServiceUnavailable, Code: assistantErrDisabled, Message: "the record store schema is too old for the assistant"}
	case errors.Is(err, store.ErrUnavailable), errors.Is(err, recordstore.ErrUnavailable), pgdial.IsUnreachable(err):
		return &ServiceError{Status: http.StatusServiceUnavailable, Code: codeRecordStoreUnreachable, Message: "record store unreachable"}
	}
	s.deps.Logger.Error("assistant store", "error", err)
	return &ServiceError{Status: http.StatusInternalServerError, Message: "assistant store failed"}
}

// assistantSessionJSON is the session shape of the API.
type assistantSessionJSON struct {
	ID               string         `json:"id"`
	Kind             string         `json:"kind"`
	Principal        string         `json:"principal"`
	Tenant           string         `json:"tenant"`
	Cluster          string         `json:"cluster"`
	Trigger          string         `json:"trigger"`
	Context          map[string]any `json:"context"`
	FirstMessage     string         `json:"firstMessage"`
	Provider         string         `json:"provider"`
	Model            string         `json:"model"`
	KeySource        string         `json:"keySource"`
	DataSharing      string         `json:"dataSharing"`
	State            string         `json:"state"`
	SkipReason       *string        `json:"skipReason"`
	PromptTokens     int64          `json:"promptTokens"`
	CompletionTokens int64          `json:"completionTokens"`
	Steps            int            `json:"steps"`
	StartedAt        time.Time      `json:"startedAt"`
	EndedAt          *time.Time     `json:"endedAt"`
	// StartedBy and CancelledBy are set only for a task run (taskProjection).
	StartedBy   *startedByJSON `json:"startedBy,omitempty"`
	CancelledBy *taskActor     `json:"cancelledBy,omitempty"`
}

// toAssistantSessionJSON gives the context as it is stored. A response that can hold a
// task run goes through taskProjection.sessionJSON.
func toAssistantSessionJSON(s agent.Session) assistantSessionJSON {
	out := assistantSessionJSON{
		ID: s.ID.String(), Kind: string(s.Kind), Principal: s.Principal, Tenant: s.Tenant,
		Cluster: s.Cluster, Trigger: s.Trigger, Context: s.Context, FirstMessage: s.FirstMessage,
		Provider: s.Provider, Model: s.Model, KeySource: string(s.KeySource), DataSharing: string(s.DataSharing),
		State: string(s.State), PromptTokens: s.PromptTokens, CompletionTokens: s.CompletionTokens,
		Steps: s.Steps, StartedAt: s.StartedAt, EndedAt: s.EndedAt,
	}
	if out.Context == nil {
		out.Context = map[string]any{}
	}
	if s.SkipReason != "" {
		r := string(s.SkipReason)
		out.SkipReason = &r
	}
	return out
}

// assistantApprovalJSON is the approval shape of the API.
type assistantApprovalJSON struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"sessionId"`
	CallID      string          `json:"callId"`
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	TargetKind  string          `json:"targetKind"`
	TargetRef   string          `json:"targetRef"`
	State       string          `json:"state"`
	RequestedAt time.Time       `json:"requestedAt"`
	ExpiresAt   time.Time       `json:"expiresAt"`
	ResolvedBy  taskActor       `json:"resolvedBy"`
	ResolvedAt  *time.Time      `json:"resolvedAt"`
	Reason      string          `json:"reason"`
	Result      *string         `json:"result"`
	// ResultWithheld is true when the caller may view the session but not its
	// tool result content. Result is then nil.
	ResultWithheld bool `json:"resultWithheld"`
}

// toAssistantApprovalJSON gives the decider as it is stored. A response that can hold an
// approval of a task run goes through taskProjection.approvalJSON.
func toAssistantApprovalJSON(a agent.Approval, result *string) assistantApprovalJSON {
	args := a.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	return assistantApprovalJSON{
		ID: a.ID.String(), SessionID: a.SessionID.String(), CallID: a.CallID, Tool: a.Tool,
		Arguments: args, TargetKind: string(a.TargetKind), TargetRef: a.TargetRef,
		State: string(a.State), RequestedAt: a.RequestedAt, ExpiresAt: a.ExpiresAt,
		ResolvedBy: taskActor{text: a.ResolvedBy}, ResolvedAt: a.ResolvedAt, Reason: a.Reason, Result: result,
	}
}

// sessionUUID parses a path id. It answers false on a bad id.
func sessionUUID(raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	return id, err == nil
}
