package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const (
	// agentTaskRunRequested is the activity type of each write of a task and of
	// each manual start. Event.Reason names the write.
	agentTaskRunRequested = "agent_task.run_requested"
	// agentTaskMaxBody bounds the body of a write route.
	agentTaskMaxBody = 256 << 10
	// agentTaskMaxName is the name limit of the CRD.
	agentTaskMaxName = 40
	// agentTaskInvalidSpec is the code of a 422 answer that lists problems.
	agentTaskInvalidSpec = "invalid_spec"
)

// AgentTaskRelay sends a write of an AgentTask to the operator of a cluster.
type AgentTaskRelay interface {
	Apply(ctx context.Context, cluster string, req taskapi.ApplyRequest) (taskapi.Reply, error)
	Delete(ctx context.Context, cluster string, req taskapi.DeleteRequest) (taskapi.Reply, error)
}

// AgentTaskProblem is one refused field of a task spec.
type AgentTaskProblem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// AgentTaskWrite names the task of an accepted write.
type AgentTaskWrite struct {
	Tenant    string `json:"tenant"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Event is the activity event of the write. The caller publishes it, because
	// a route and a tool have different sources.
	Event activity.Event `json:"-"`
}

// CreateAgentTask creates one task of tenant. An empty namespace selects the
// agent namespace of the Tenant. rawSpec is the JSON spec without tenantRef.
func (s *Server) CreateAgentTask(ctx context.Context, claims *auth.Claims, tenant, name, namespace string, rawSpec []byte) (AgentTaskWrite, *ServiceError) {
	in, ref, serr := s.writableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	spec, serr := decodeAgentTaskSpec(rawSpec)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	if len(name) > agentTaskMaxName || len(validation.IsDNS1123Label(name)) > 0 {
		return AgentTaskWrite{}, agentTaskProblems([]AgentTaskProblem{{
			Field: "name", Message: fmt.Sprintf("the name must be a DNS label of at most %d characters", agentTaskMaxName),
		}})
	}
	obj := pipelinesTenantObject(in, tenant)
	if obj == nil {
		return AgentTaskWrite{}, &ServiceError{Status: http.StatusUnprocessableEntity, Message: "the pipelines tenant does not exist"}
	}
	if namespace == "" {
		namespace = obj.Spec.Pipelines.AgentNamespace
	}
	if !slices.Contains(obj.Spec.Namespaces, namespace) {
		return AgentTaskWrite{}, &ServiceError{Status: http.StatusUnprocessableEntity,
			Message: fmt.Sprintf("the tenant does not list the namespace %q", namespace)}
	}
	if found := taskaccept.Find(in, tenant, name, ""); len(found) > 0 {
		return AgentTaskWrite{}, &ServiceError{Status: http.StatusConflict,
			Message: fmt.Sprintf("the tenant already has an agent task %q in the namespace %q", name, found[0].Namespace)}
	}
	accepted := 0
	verdicts := taskaccept.Decide(in)
	for _, t := range taskaccept.Find(in, tenant, "", "") {
		if verdicts[taskaccept.KeyOf(t)].Accepted {
			accepted++
		}
	}
	if accepted >= in.MaxPerTenant {
		return AgentTaskWrite{}, &ServiceError{Status: http.StatusUnprocessableEntity,
			Message: fmt.Sprintf("the tenant already has %d accepted agent tasks, which is the limit", accepted)}
	}
	return s.applyAgentTask(ctx, claims, ref, taskapi.ApplyRequest{
		Tenant: tenant, Namespace: namespace, Name: name, Spec: *spec, Create: true,
	})
}

// UpdateAgentTask replaces the whole spec of one task of tenant, accepted or
// not. rawSpec is the JSON spec without tenantRef.
func (s *Server) UpdateAgentTask(ctx context.Context, claims *auth.Claims, tenant, name, namespace string, rawSpec []byte) (AgentTaskWrite, *ServiceError) {
	in, ref, serr := s.writableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	spec, serr := decodeAgentTaskSpec(rawSpec)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	t, serr := oneAgentTask(in, tenant, name, namespace)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	return s.applyAgentTask(ctx, claims, ref, taskapi.ApplyRequest{
		Tenant: tenant, Namespace: t.Namespace, Name: t.Name, Spec: *spec,
	})
}

// DeleteAgentTask deletes one task of tenant, accepted or not.
func (s *Server) DeleteAgentTask(ctx context.Context, claims *auth.Claims, tenant, name, namespace string) (AgentTaskWrite, *ServiceError) {
	in, ref, serr := s.writableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	t, serr := oneAgentTask(in, tenant, name, namespace)
	if serr != nil {
		return AgentTaskWrite{}, serr
	}
	reply, err := s.deps.AgentTaskRelay.Delete(ctx, s.deps.CoreCluster, taskapi.DeleteRequest{
		Tenant: tenant, Namespace: t.Namespace, Name: t.Name, Actor: ActorFrom(claims),
	})
	if serr := s.agentTaskReplyError(reply, err); serr != nil {
		return AgentTaskWrite{}, serr
	}
	return s.agentTaskWritten(ref, t.Namespace, t.Name, "deleted"), nil
}

// applyAgentTask validates the spec and sends the write to the operator.
func (s *Server) applyAgentTask(ctx context.Context, claims *auth.Claims, ref TenantRef, req taskapi.ApplyRequest) (AgentTaskWrite, *ServiceError) {
	if found := validate.Spec(&req.Spec, s.deps.AgentTaskOptions); len(found) > 0 {
		problems := make([]AgentTaskProblem, 0, len(found))
		for _, p := range found {
			problems = append(problems, AgentTaskProblem{Field: p.Field, Message: p.Message})
		}
		return AgentTaskWrite{}, agentTaskProblems(problems)
	}
	req.Spec.TenantRef.Name = req.Tenant
	req.Actor = ActorFrom(claims)
	reply, err := s.deps.AgentTaskRelay.Apply(ctx, s.deps.CoreCluster, req)
	if serr := s.agentTaskReplyError(reply, err); serr != nil {
		return AgentTaskWrite{}, serr
	}
	reason := "updated"
	if req.Create {
		reason = "created"
	}
	return s.agentTaskWritten(ref, req.Namespace, req.Name, reason), nil
}

// writableAgentTasks applies the caller rule and the tenant write check, and
// returns the cached objects. Only a person or an API key defines a task: a
// session of an agent can otherwise give its own principal a new command.
func (s *Server) writableAgentTasks(ctx context.Context, claims *auth.Claims, tenant string) (taskaccept.Input, TenantRef, *ServiceError) {
	none := func(serr *ServiceError) (taskaccept.Input, TenantRef, *ServiceError) {
		return taskaccept.Input{}, TenantRef{}, serr
	}
	if !directCaller(ctx, claims) {
		return none(&ServiceError{Status: http.StatusForbidden, Message: "only a person or an API key can define an agent task"})
	}
	ref, serr := s.agentTaskWriter(ctx, claims, tenant)
	if serr != nil {
		return none(serr)
	}
	if s.deps.AgentTaskRelay == nil {
		return none(&ServiceError{Status: http.StatusServiceUnavailable, Message: "the operator connection is not configured"})
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		return none(serr)
	}
	return in, ref, nil
}

// agentTaskWriter applies the tenant write check of the task routes. A caller
// with only the read grant gets 403, and a caller with no grant gets the answer
// of a Tenant that does not exist.
func (s *Server) agentTaskWriter(ctx context.Context, claims *auth.Claims, tenant string) (TenantRef, *ServiceError) {
	if s.deps.RecordStore == nil {
		return TenantRef{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return TenantRef{}, serr
	}
	// Another ref can share the folder name, so only the ref of the pipelines
	// Tenant itself decides a write of its tasks.
	ref, ok := tenantPipelinesTenant(refs, tenant)
	if !ok || !s.canWritePipeline(claims, ref, "") {
		if ok && s.canReadPipeline(claims, ref, "") {
			return TenantRef{}, &ServiceError{Status: http.StatusForbidden, Message: "forbidden"}
		}
		return TenantRef{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}
	return ref, nil
}

// directCaller reports whether the call comes from a person or an API key. It
// is false in each agent session and for the token of a schedule.
func directCaller(ctx context.Context, claims *auth.Claims) bool {
	if _, ok := auth.AgentSessionFrom(ctx); ok {
		return false
	}
	if _, ok := agent.SessionContextFrom(ctx); ok {
		return false
	}
	if c, ok := auth.CredentialFrom(ctx); ok && c.Kind == auth.CredentialSchedule {
		return false
	}
	return !auth.ReservedSubject(claims)
}

// pipelinesTenantObject returns the pipelines Tenant object of a name, or nil.
func pipelinesTenantObject(in taskaccept.Input, tenant string) *v1alpha1.Tenant {
	for i := range in.Tenants {
		if in.Tenants[i].Name == tenant && in.Tenants[i].Spec.Pipelines != nil {
			return &in.Tenants[i]
		}
	}
	return nil
}

// decodeAgentTaskSpec reads a spec with no tenantRef. It refuses an unknown
// field, so a wrong field name does not vanish.
func decodeAgentTaskSpec(raw []byte) (*v1alpha1.AgentTaskSpec, *ServiceError) {
	if len(raw) > agentTaskMaxBody {
		return nil, agentTaskTooLarge()
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, &ServiceError{Status: http.StatusBadRequest, Message: "spec must be a JSON object"}
	}
	var spec v1alpha1.AgentTaskSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, &ServiceError{Status: http.StatusBadRequest, Message: "invalid spec: " + err.Error()}
	}
	if spec.TenantRef.Name != "" {
		return nil, agentTaskProblems([]AgentTaskProblem{{
			Field: "tenantRef", Message: "remove tenantRef, because the request path or the tenant argument names the Tenant",
		}})
	}
	return &spec, nil
}

func agentTaskTooLarge() *ServiceError {
	return &ServiceError{Status: http.StatusRequestEntityTooLarge, Message: fmt.Sprintf("request body exceeds %d bytes", agentTaskMaxBody)}
}

// agentTaskProblems builds the 422 answer of an invalid spec. The message also
// holds each problem, because an MCP tool returns only the message.
func agentTaskProblems(problems []AgentTaskProblem) *ServiceError {
	texts := make([]string, 0, len(problems))
	for _, p := range problems {
		texts = append(texts, p.Field+": "+p.Message)
	}
	return &ServiceError{
		Status: http.StatusUnprocessableEntity, Code: agentTaskInvalidSpec, Problems: problems,
		Message: "the agent task is not valid: " + strings.Join(texts, "; "),
	}
}

// agentTaskReplyError maps the answer of the operator onto an HTTP status. It
// returns nil for a write that succeeded.
func (s *Server) agentTaskReplyError(reply taskapi.Reply, err error) *ServiceError {
	switch {
	case err != nil && isOperatorUnavailable(err):
		return &ServiceError{Status: http.StatusServiceUnavailable, Code: codeOperatorUnavailable, Message: noOperatorText(s.deps.CoreCluster)}
	case err != nil && isOperatorTimeout(err):
		return &ServiceError{Status: http.StatusGatewayTimeout, Code: codeOperatorTimeout,
			Message: "the operator did not answer in time. The change can exist. Read the task before you try again."}
	case err != nil:
		s.deps.Logger.Error("agent task write", "error", err)
		return &ServiceError{Status: http.StatusBadGateway, Message: "the request to the operator failed"}
	case reply.OK:
		return nil
	}
	status := http.StatusBadGateway
	switch reply.Code {
	case taskapi.CodeExists:
		status = http.StatusConflict
	case taskapi.CodeNotFound:
		status = http.StatusNotFound
	case taskapi.CodeNamespace, taskapi.CodeTenant, taskapi.CodeInvalid:
		status = http.StatusUnprocessableEntity
	}
	return &ServiceError{Status: status, Message: reply.Error}
}

// agentTaskWritten builds the result of one write with its activity event. The
// event names the core cluster, because each AgentTask object is there.
func (s *Server) agentTaskWritten(ref TenantRef, namespace, name, reason string) AgentTaskWrite {
	return AgentTaskWrite{
		Tenant: ref.Tenant, Namespace: namespace, Name: name,
		Event: tenantTag(ref, ref.Folder).Apply(activity.Event{
			Type: agentTaskRunRequested, Reason: reason, Severity: "info",
			Namespace: namespace, Cluster: s.deps.CoreCluster,
			Message: fmt.Sprintf("Agent task %s/%s was %s", namespace, name, reason),
		}),
	}
}

// publishAgentTaskWrite publishes the event of a write that a route made.
func (s *Server) publishAgentTaskWrite(claims *auth.Claims, e activity.Event) {
	if s.deps.ActivityPublisher == nil {
		return
	}
	e.Timestamp, e.Source, e.Actor = time.Now().UTC(), "user", ActorFrom(claims)
	s.deps.ActivityPublisher.Publish(e)
}

// decodeAgentTaskBody reads the bounded JSON body of a write route.
func (s *Server) decodeAgentTaskBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentTaskMaxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(into)
	if err == nil {
		// A second value after the object is a malformed body.
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		s.writeServiceError(w, agentTaskTooLarge())
		return false
	}
	s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
	return false
}

// handleCreateAgentTask serves POST /pipelines/{tenant}/tasks.
func (s *Server) handleCreateAgentTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string          `json:"name"`
		Namespace string          `json:"namespace"`
		Spec      json.RawMessage `json:"spec"`
	}
	if !s.decodeAgentTaskBody(w, r, &body) {
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	out, serr := s.CreateAgentTask(r.Context(), claims, r.PathValue("tenant"), body.Name, body.Namespace, body.Spec)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.publishAgentTaskWrite(claims, out.Event)
	s.writeJSON(w, http.StatusCreated, out)
}

// handleUpdateAgentTask serves PUT /pipelines/{tenant}/tasks/{task}.
func (s *Server) handleUpdateAgentTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Spec json.RawMessage `json:"spec"`
	}
	if !s.decodeAgentTaskBody(w, r, &body) {
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	out, serr := s.UpdateAgentTask(r.Context(), claims, r.PathValue("tenant"), r.PathValue("task"), r.URL.Query().Get("namespace"), body.Spec)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.publishAgentTaskWrite(claims, out.Event)
	s.writeJSON(w, http.StatusOK, out)
}

// handleDeleteAgentTask serves DELETE /pipelines/{tenant}/tasks/{task}.
func (s *Server) handleDeleteAgentTask(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	out, serr := s.DeleteAgentTask(r.Context(), claims, r.PathValue("tenant"), r.PathValue("task"), r.URL.Query().Get("namespace"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.publishAgentTaskWrite(claims, out.Event)
	w.WriteHeader(http.StatusNoContent)
}
