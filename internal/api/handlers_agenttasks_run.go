package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const (
	// agentTaskMaxInputs and agentTaskMaxInputBytes bound the inputs of a manual
	// run. The bytes are the JSON of the object with no space between its tokens.
	agentTaskMaxInputs     = 16
	agentTaskMaxInputBytes = 4 << 10
	// agentTaskStartTimeout bounds the wait for the acknowledgement of a start
	// request.
	agentTaskStartTimeout = 5 * time.Second
)

// AgentTaskRunRequest answers a manual start. The run row appears after the start
// check, and the check can also skip the run.
type AgentTaskRunRequest struct {
	RequestID string `json:"requestId"`
	// Event is the activity event of the request. The caller publishes it.
	Event activity.Event `json:"-"`
}

// AgentTaskRunCancel names a cancelled run. State is running while the pull
// request of the run opens, and the answer of the forge then decides its end.
type AgentTaskRunCancel struct {
	ID    string         `json:"id"`
	State string         `json:"state"`
	Event activity.Event `json:"-"`
}

// RunAgentTask requests one run of an accepted task of tenant. inputs is a JSON
// object or empty.
func (s *Server) RunAgentTask(ctx context.Context, claims *auth.Claims, tenant, name string, inputs json.RawMessage, probe bool) (AgentTaskRunRequest, *ServiceError) {
	none := func(status int, format string, args ...any) (AgentTaskRunRequest, *ServiceError) {
		return AgentTaskRunRequest{}, &ServiceError{Status: status, Message: fmt.Sprintf(format, args...)}
	}
	ref, serr := s.agentTaskWriter(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskRunRequest{}, serr
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		return AgentTaskRunRequest{}, serr
	}
	t, ok := taskaccept.Resolve(in, tenant, name)
	if !ok {
		if len(taskaccept.Find(in, tenant, name, "")) == 0 {
			return none(http.StatusNotFound, "agent task not found")
		}
		return none(http.StatusConflict, "the agent task is not accepted")
	}
	if !taskaccept.Enabled(t) {
		return none(http.StatusConflict, "the agent task is disabled")
	}
	var values map[string]any
	var compact bytes.Buffer
	if len(inputs) > 0 {
		if json.Unmarshal(inputs, &values) != nil || json.Compact(&compact, inputs) != nil {
			return none(http.StatusBadRequest, "inputs must be a JSON object")
		}
	}
	if len(values) > agentTaskMaxInputs || compact.Len() > agentTaskMaxInputBytes {
		return none(http.StatusUnprocessableEntity, "inputs can hold at most %d keys and %d bytes", agentTaskMaxInputs, agentTaskMaxInputBytes)
	}
	limits := snapshot.Limits(&t.Spec, s.deps.AgentTaskOptions)
	if limits.ConcurrencyPolicy == v1alpha1.AgentTaskConcurrencySkip {
		running, err := s.deps.Assistant.Store.CountRunning(ctx, taskaccept.Principal(t))
		if err != nil {
			return AgentTaskRunRequest{}, s.assistantStoreFault(err)
		}
		if running >= int(limits.Concurrency) {
			return none(http.StatusConflict, "the agent task is at its limit of %d running runs", limits.Concurrency)
		}
	}
	id, err := uuid.NewV7()
	if err != nil {
		return none(http.StatusInternalServerError, "make the request id failed")
	}
	// Resolve accepts only a task with a Tenant object.
	present := taskaccept.TenantOf(in, t)
	if serr := s.startAgentTask(ctx, startreq.StartRequest{
		Namespace: t.Namespace, Name: t.Name, Tenant: tenant, TenantUID: present.UID,
		TriggerType: v1alpha1.AgentTaskTriggerManual, TriggerKey: startreq.ManualKey(id),
		Inputs: values, Probe: probe, RequestedBy: ActorFrom(claims),
	}); serr != nil {
		return AgentTaskRunRequest{}, serr
	}
	event := s.agentTaskWritten(ref, t.Namespace, t.Name, "requested").Event
	event.Message = fmt.Sprintf("A run of agent task %s/%s was requested", t.Namespace, t.Name)
	return AgentTaskRunRequest{RequestID: id.String(), Event: event}, nil
}

// startAgentTask publishes one start request. It answers 503 when the stream does
// not store the request, so the caller can try again.
func (s *Server) startAgentTask(ctx context.Context, r startreq.StartRequest) *ServiceError {
	if s.deps.AgentTaskStart == nil {
		return &ServiceError{Status: http.StatusServiceUnavailable, Message: "the bus connection is not configured"}
	}
	ctx, cancel := context.WithTimeout(ctx, agentTaskStartTimeout)
	defer cancel()
	err := s.deps.AgentTaskStart(ctx, r)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, startreq.ErrTooLarge):
		return &ServiceError{Status: http.StatusRequestEntityTooLarge, Message: "the start request is too large"}
	}
	s.deps.Logger.Error("agent task start", "task", r.Namespace+"/"+r.Name, "trigger", r.TriggerType, "error", err)
	return &ServiceError{Status: http.StatusServiceUnavailable, Message: "cannot request the run now; try again"}
}

// CancelAgentTaskRun cancels one running or waiting run of a task of tenant, accepted or
// not. Only a person or an API key cancels a run.
func (s *Server) CancelAgentTaskRun(ctx context.Context, claims *auth.Claims, tenant, name, namespace, run string) (AgentTaskRunCancel, *ServiceError) {
	if !directCaller(ctx, claims) {
		return AgentTaskRunCancel{}, &ServiceError{Status: http.StatusForbidden, Message: "only a person or an API key can cancel a run"}
	}
	if _, serr := s.agentTaskWriter(ctx, claims, tenant); serr != nil {
		return AgentTaskRunCancel{}, serr
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		return AgentTaskRunCancel{}, serr
	}
	_, sess, serr := s.agentTaskRun(ctx, claims, in, tenant, name, namespace, run, sessionCancel)
	if serr != nil {
		return AgentTaskRunCancel{}, serr
	}
	state, event, serr := s.cancelTaskRun(ctx, claims, sess)
	if serr != nil {
		if serr.Status == http.StatusConflict {
			// The contract requires the code only on the assistant route.
			serr.Code = ""
		}
		return AgentTaskRunCancel{}, serr
	}
	return AgentTaskRunCancel{ID: sess.ID.String(), State: string(state), Event: event}, nil
}

// agentTaskRun resolves one run of a task of tenant, accepted or not, and applies
// the rule of verb. A run of another task or of an earlier Tenant object answers
// 404.
func (s *Server) agentTaskRun(ctx context.Context, claims *auth.Claims, in taskaccept.Input, tenant, name, namespace, run string, verb sessionVerb) (*v1alpha1.AgentTask, agent.Session, *ServiceError) {
	fail := func(serr *ServiceError) (*v1alpha1.AgentTask, agent.Session, *ServiceError) {
		return nil, agent.Session{}, serr
	}
	t, serr := oneAgentTask(in, tenant, name, namespace)
	if serr != nil {
		return fail(serr)
	}
	notFound := &ServiceError{Status: http.StatusNotFound, Message: "run not found"}
	id, ok := sessionUUID(run)
	if !ok {
		return fail(notFound)
	}
	sess, err := s.deps.Assistant.Store.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return fail(notFound)
	}
	if err != nil {
		return fail(s.assistantStoreFault(err))
	}
	if sess.Kind != agent.KindAgentTask || sess.Principal != taskaccept.Principal(t) {
		return fail(notFound)
	}
	switch s.agentTaskSessionDecision(ctx, claims, sess, verb) {
	case grantAllowed:
		return t, sess, nil
	case grantUnknown:
		return fail(&ServiceError{Status: http.StatusServiceUnavailable, Message: "cannot check the run access now; try again"})
	}
	return fail(notFound)
}

// cancelTaskRun cancels a run and returns its state and the activity event of the
// cancel. A cancel of a waiting run denies its approval. The caller applies the
// access check first.
func (s *Server) cancelTaskRun(ctx context.Context, claims *auth.Claims, sess agent.Session) (agent.SessionState, activity.Event, *ServiceError) {
	fail := func(serr *ServiceError) (agent.SessionState, activity.Event, *ServiceError) {
		return "", activity.Event{}, serr
	}
	snap, err := snapshot.Read(sess)
	if err != nil {
		s.deps.Logger.Error("agent task cancel", "error", err)
		return fail(&ServiceError{Status: http.StatusInternalServerError, Message: "read the run failed"})
	}
	st := s.deps.Assistant.Store
	state, verb := agent.StateCancelled, "was cancelled"
	if sess.State == agent.StateWaitingApproval {
		page, err := st.ListApprovals(ctx, store.ApprovalQuery{SessionID: sess.ID, State: agent.ApprovalPending, Limit: 1})
		if err != nil {
			return fail(s.assistantStoreFault(err))
		}
		if len(page.Items) == 0 {
			return fail(&ServiceError{Status: http.StatusConflict, Code: assistantErrBusy, Message: taskClaimed})
		}
		if _, serr := s.denyTaskPullRequest(ctx, claims, sess, page.Items[0].ID, "the run was cancelled"); serr != nil {
			return fail(serr)
		}
	} else {
		outcome, err := st.CancelTaskRun(ctx, sess.ID, s.deps.Assistant.now())
		if err != nil {
			return fail(s.assistantStoreFault(err))
		}
		switch outcome {
		case store.TaskNotRunning:
			return fail(&ServiceError{Status: http.StatusConflict, Code: assistantErrBusy, Message: "the run is not running"})
		case store.TaskCancelDeferred:
			state, verb = agent.StateRunning, "got a cancel request while its pull request opens"
		}
	}
	return state, storedTenantTag(sess.Tenant, sess.Tenant).Apply(activity.Event{
		Type: agentTaskRunRequested, Reason: "cancelled", Severity: "info",
		Namespace: snap.Task.Namespace, Cluster: s.deps.CoreCluster,
		Message: fmt.Sprintf("Run %s of agent task %s/%s %s", sess.ID, snap.Task.Namespace, snap.Task.Name, verb),
	}), nil
}

// handleRunAgentTask serves POST /pipelines/{tenant}/tasks/{task}/run.
func (s *Server) handleRunAgentTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Inputs json.RawMessage `json:"inputs"`
		Probe  bool            `json:"probe"`
	}
	if r.ContentLength != 0 && !s.decodeAgentTaskBody(w, r, &body) {
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	out, serr := s.RunAgentTask(r.Context(), claims, r.PathValue("tenant"), r.PathValue("task"), body.Inputs, body.Probe)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.publishAgentTaskWrite(claims, out.Event)
	s.writeJSON(w, http.StatusAccepted, out)
}

// handleCancelAgentTaskRun serves
// POST /pipelines/{tenant}/tasks/{task}/runs/{run}/cancel.
func (s *Server) handleCancelAgentTaskRun(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	out, serr := s.CancelAgentTaskRun(r.Context(), claims, r.PathValue("tenant"), r.PathValue("task"), r.URL.Query().Get("namespace"), r.PathValue("run"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.publishAgentTaskWrite(claims, out.Event)
	w.WriteHeader(http.StatusAccepted)
}
