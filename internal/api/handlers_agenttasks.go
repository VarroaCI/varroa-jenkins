package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// AgentTaskSource is the cached view of the AgentTask and Tenant objects.
type AgentTaskSource interface {
	Snapshot() taskaccept.Input
	// Synced reports whether the view has listed each resource once.
	Synced() bool
}

// AgentTaskView is one agent task of the read routes and the read tools.
type AgentTaskView struct {
	Namespace string                   `json:"namespace"`
	Name      string                   `json:"name"`
	Tenant    string                   `json:"tenant"`
	Principal string                   `json:"principal"`
	Spec      v1alpha1.AgentTaskSpec   `json:"spec"`
	Status    v1alpha1.AgentTaskStatus `json:"status"`
	// SpecHash is the hash that a grant of the unattended writes names.
	SpecHash   string                  `json:"specHash"`
	Acceptance AgentTaskAcceptanceView `json:"acceptance"`
	Unattended AgentTaskUnattendedView `json:"unattended"`
}

// AgentTaskAcceptanceView is the acceptance of a task. Reason is empty for an
// accepted task.
type AgentTaskAcceptanceView struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
}

// AgentTaskUnattendedView is the grant state of the unattended writes of a
// task. Granted holds the values that have effect.
type AgentTaskUnattendedView struct {
	Requested []string `json:"requested"`
	Granted   []string `json:"granted"`
	Reason    string   `json:"reason"`
}

// AgentTaskRunView is one run of an agent task.
type AgentTaskRunView struct {
	ID string `json:"id"`
	// RequestID is the id that a manual start answered. It is nil for each other
	// trigger.
	RequestID  *string `json:"requestId"`
	Trigger    string  `json:"trigger"`
	State      string  `json:"state"`
	SkipReason *string `json:"skipReason"`
	// WaitReason is no_worker while the run waits for a free worker.
	WaitReason *string    `json:"waitReason"`
	ErrorCode  *string    `json:"errorCode"`
	ExitCode   *int       `json:"exitCode"`
	StartedAt  time.Time  `json:"startedAt"`
	ReportedAt *time.Time `json:"reportedAt"`
	EndedAt    *time.Time `json:"endedAt"`
	// Usage is the usage report of the task image. It is nil without a report.
	// Varroa does not check it, and no budget reads it.
	Usage any `json:"usage,omitempty"`
	// PullRequestURL is the address of the draft pull request that the run opened.
	PullRequestURL string `json:"pullRequestUrl,omitempty"`
	// PullRequestNumber is the number of the pull request that the run opened.
	PullRequestNumber int `json:"pullRequestNumber,omitempty"`
	// FollowUp says why the run changes a pull request. Each other run has none.
	FollowUp *AgentTaskFollowUp `json:"followUp,omitempty"`
	// StartedBy is the build that started the run. Each other run has none.
	StartedBy *startedByJSON `json:"startedBy,omitempty"`
	// CancelledBy is the person or the build whose cancel ended the run.
	CancelledBy *taskActor `json:"cancelledBy,omitempty"`
}

// AgentTaskFollowUp is the cause of a follow-up. Round is absent for a skipped run, and
// Head is absent for a run that pushed nothing.
type AgentTaskFollowUp struct {
	Cause string `json:"cause"`
	Round *int   `json:"round,omitempty"`
	Head  string `json:"head,omitempty"`
}

func followUpView(snap snapshot.Snapshot) *AgentTaskFollowUp {
	if snap.Cause == "" {
		return nil
	}
	out := &AgentTaskFollowUp{Cause: snap.Cause}
	if p := snap.PullRequest; p != nil {
		out.Round = &p.Round
		if p.Head != p.StartHead {
			out.Head = p.Head
		}
	}
	return out
}

// AgentTaskRunPage is one page of runs. NextCursor is empty on the last page.
type AgentTaskRunPage struct {
	Items      []AgentTaskRunView `json:"items"`
	NextCursor string             `json:"nextCursor"`
}

// ListAgentTasks returns each task of tenant, accepted or not. An empty
// namespace selects each namespace of the Tenant.
func (s *Server) ListAgentTasks(ctx context.Context, claims *auth.Claims, tenant, namespace string) ([]AgentTaskView, *ServiceError) {
	in, serr := s.readableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return nil, serr
	}
	return s.agentTaskViews(ctx, in, taskaccept.Find(in, tenant, "", namespace))
}

// GetAgentTask returns one task of tenant, accepted or not. It answers 409 when
// two namespaces of the Tenant hold the name and namespace is empty.
func (s *Server) GetAgentTask(ctx context.Context, claims *auth.Claims, tenant, name, namespace string) (AgentTaskView, *ServiceError) {
	in, serr := s.readableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskView{}, serr
	}
	t, serr := oneAgentTask(in, tenant, name, namespace)
	if serr != nil {
		return AgentTaskView{}, serr
	}
	views, serr := s.agentTaskViews(ctx, in, []*v1alpha1.AgentTask{t})
	if serr != nil {
		return AgentTaskView{}, serr
	}
	return views[0], nil
}

// ListAgentTaskRuns returns one page of the runs of a task, newest first. A zero
// limit takes the default of the store.
func (s *Server) ListAgentTaskRuns(ctx context.Context, claims *auth.Claims, tenant, name, namespace, cursor string, limit int, pullRequest *int) (AgentTaskRunPage, *ServiceError) {
	out := AgentTaskRunPage{Items: []AgentTaskRunView{}}
	in, serr := s.readableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return out, serr
	}
	t, serr := oneAgentTask(in, tenant, name, namespace)
	if serr != nil {
		return out, serr
	}
	st := s.deps.Assistant.Store
	page, err := st.ListSessions(ctx, store.SessionQuery{
		Kind: agent.KindAgentTask, Principal: taskaccept.Principal(t), Cursor: cursor, Limit: limit, PullRequest: pullRequest,
		// The run fence keeps the runs of an earlier Tenant object of the name out of the list.
		Since: s.runReadFence(claims, tenant),
	})
	if errors.Is(err, store.ErrInvalid) {
		return out, &ServiceError{Status: http.StatusBadRequest, Message: "invalid cursor"}
	}
	if err != nil {
		return out, s.assistantStoreFault(err)
	}
	// The fence reads a time, and the UID in the row is exact. A
	// page can therefore hold fewer runs than its limit.
	present := taskaccept.TenantOf(in, t)
	page.Items = slices.DeleteFunc(page.Items, func(sess agent.Session) bool { return !snapshot.RunOf(sess, present) })
	ids := make([]uuid.UUID, 0, len(page.Items))
	for _, sess := range page.Items {
		ids = append(ids, sess.ID)
	}
	codes, err := st.ErrorCodes(ctx, ids)
	if err != nil {
		return out, s.assistantStoreFault(err)
	}
	seen := s.newTaskProjection(claims)
	seen.readDenials(ctx, page.Items...)
	for _, sess := range page.Items {
		view, _, err := seen.runView(ctx, sess, codes[sess.ID])
		if err != nil {
			s.deps.Logger.Error("agent task runs", "run", sess.ID, "error", err)
			return out, &ServiceError{Status: http.StatusInternalServerError, Message: "read the run failed"}
		}
		out.Items = append(out.Items, view)
	}
	out.NextCursor = page.NextCursor
	return out, nil
}

// runView builds the view of one run as the reader can see it. code is the code of its
// last error event.
func (p *taskProjection) runView(ctx context.Context, sess agent.Session, code agent.ErrorCode) (AgentTaskRunView, snapshot.Snapshot, error) {
	out, snap, err := agentTaskRunView(sess, code)
	if err != nil {
		return out, snap, err
	}
	view := p.projectTaskSession(ctx, sess)
	out.StartedBy, out.CancelledBy = view.StartedBy, view.CancelledBy
	return out, snap, nil
}

// agentTaskRunView builds the facts of one run from its row. runView adds the build.
func agentTaskRunView(sess agent.Session, code agent.ErrorCode) (AgentTaskRunView, snapshot.Snapshot, error) {
	snap, err := snapshot.Read(sess)
	if err != nil {
		return AgentTaskRunView{}, snap, err
	}
	report := sess.TaskReport()
	wait := ""
	if sess.State == agent.StateRunning && report.WaitsForWorker() {
		wait = agent.WaitNoWorker
	}
	number := 0
	if sess.PullRequest != nil {
		number = *sess.PullRequest
	}
	return AgentTaskRunView{
		ID: sess.ID.String(), RequestID: textOrNil(startreq.ManualID(snap.Trigger.Key)), Trigger: sess.Trigger, State: string(sess.State),
		SkipReason: textOrNil(sess.SkipReason), WaitReason: textOrNil(wait), ErrorCode: textOrNil(code), ExitCode: sess.ExitCode,
		StartedAt: sess.StartedAt, ReportedAt: sess.ReportedAt, EndedAt: sess.EndedAt,
		Usage: report.Usage, PullRequestURL: report.PullRequestURL, PullRequestNumber: number, FollowUp: followUpView(snap),
	}, snap, nil
}

// readableAgentTasks applies the tenant read check to the pipelines Tenant itself
// and returns the cached objects. A caller with no grant gets the answer of a
// Tenant that does not exist.
func (s *Server) readableAgentTasks(ctx context.Context, claims *auth.Claims, tenant string) (taskaccept.Input, *ServiceError) {
	if s.deps.RecordStore == nil {
		return taskaccept.Input{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	ref, serr := s.resolvePipelinesTenant(ctx, claims, tenant)
	if serr != nil {
		return taskaccept.Input{}, serr
	}
	if !s.canReadPipeline(claims, ref, "") {
		return taskaccept.Input{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}
	return s.agentTaskInput()
}

// agentTaskInput returns the cached objects, or 503 while the session store or
// the cache is absent. A partial cache would show each task as not accepted.
func (s *Server) agentTaskInput() (taskaccept.Input, *ServiceError) {
	if s.deps.Assistant == nil {
		return taskaccept.Input{}, &ServiceError{Status: http.StatusServiceUnavailable, Code: assistantErrDisabled, Message: "the assistant is not enabled"}
	}
	if s.deps.AgentTaskSource == nil || !s.deps.AgentTaskSource.Synced() {
		return taskaccept.Input{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "cannot read the agent tasks now; try again"}
	}
	return s.deps.AgentTaskSource.Snapshot(), nil
}

// oneAgentTask resolves one task of tenant by name.
func oneAgentTask(in taskaccept.Input, tenant, name, namespace string) (*v1alpha1.AgentTask, *ServiceError) {
	found := taskaccept.Find(in, tenant, name, namespace)
	switch len(found) {
	case 0:
		return nil, &ServiceError{Status: http.StatusNotFound, Message: "agent task not found"}
	case 1:
		return found[0], nil
	}
	namespaces := make([]string, 0, len(found))
	for _, t := range found {
		namespaces = append(namespaces, t.Namespace)
	}
	return nil, &ServiceError{
		Status:  http.StatusConflict,
		Message: "more than one namespace holds this task: " + strings.Join(namespaces, ", ") + ". Set namespace to select one.",
	}
}

// agentTaskViews builds the views of tasks with one read of the settings.
func (s *Server) agentTaskViews(ctx context.Context, in taskaccept.Input, tasks []*v1alpha1.AgentTask) ([]AgentTaskView, *ServiceError) {
	settings, err := s.deps.Assistant.Store.GetSettings(ctx, agent.ScopeGlobal)
	if err != nil {
		return nil, s.assistantStoreFault(err)
	}
	verdicts := taskaccept.Decide(in)
	out := make([]AgentTaskView, 0, len(tasks))
	for _, t := range tasks {
		v := verdicts[taskaccept.KeyOf(t)]
		var tenantUID types.UID
		if tenant := taskaccept.TenantOf(in, t); tenant != nil {
			tenantUID = tenant.UID
		}
		granted, reason := grant.Effective(t, tenantUID, settings)
		out = append(out, AgentTaskView{
			Namespace: t.Namespace, Name: t.Name, Tenant: t.Spec.TenantRef.Name, Principal: taskaccept.Principal(t),
			Spec: t.Spec, Status: t.Status, SpecHash: grant.Hash(&t.Spec, tenantUID),
			Acceptance: AgentTaskAcceptanceView{Accepted: v.Accepted, Reason: v.Reason, Message: v.Message},
			Unattended: AgentTaskUnattendedView{
				Requested: append([]string{}, t.Spec.Unattended...), Granted: append([]string{}, granted...), Reason: reason,
			},
		})
	}
	return out, nil
}

// textOrNil returns nil for an empty value.
func textOrNil[T ~string](v T) *string {
	if v == "" {
		return nil
	}
	text := string(v)
	return &text
}

// handleListAgentTasks serves GET /pipelines/{tenant}/tasks.
func (s *Server) handleListAgentTasks(w http.ResponseWriter, r *http.Request) {
	items, serr := s.ListAgentTasks(r.Context(), auth.ClaimsFromContext(r.Context()), r.PathValue("tenant"), r.URL.Query().Get("namespace"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleGetAgentTask serves GET /pipelines/{tenant}/tasks/{task}.
func (s *Server) handleGetAgentTask(w http.ResponseWriter, r *http.Request) {
	view, serr := s.GetAgentTask(r.Context(), auth.ClaimsFromContext(r.Context()), r.PathValue("tenant"), r.PathValue("task"), r.URL.Query().Get("namespace"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, view)
}

// handleListAgentTaskRuns serves GET /pipelines/{tenant}/tasks/{task}/runs.
func (s *Server) handleListAgentTaskRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 200 {
			s.writeJSONError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	var pullRequest *int
	if q.Has("pullRequest") {
		raw := q.Get("pullRequest")
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > math.MaxInt32 {
			s.writeJSONError(w, http.StatusBadRequest, "pullRequest must be a number of 1 or more")
			return
		}
		pullRequest = &n
	}
	page, serr := s.ListAgentTaskRuns(r.Context(), auth.ClaimsFromContext(r.Context()), r.PathValue("tenant"), r.PathValue("task"),
		q.Get("namespace"), q.Get("cursor"), limit, pullRequest)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, page)
}

// handleListAllAgentTasks serves GET /agents/tasks: each task of the cluster, for
// the review of a grant.
func (s *Server) handleListAllAgentTasks(w http.ResponseWriter, r *http.Request) {
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanReadAgentSessions(auth.ClaimsFromContext(r.Context())) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	tasks := make([]*v1alpha1.AgentTask, 0, len(in.Tasks))
	for i := range in.Tasks {
		tasks = append(tasks, &in.Tasks[i])
	}
	slices.SortFunc(tasks, func(a, b *v1alpha1.AgentTask) int {
		return strings.Compare(grant.Key(a), grant.Key(b))
	})
	items, serr := s.agentTaskViews(r.Context(), in, tasks)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
