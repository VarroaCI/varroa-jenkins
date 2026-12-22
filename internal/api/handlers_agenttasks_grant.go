package api

import (
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// handlePutAgentTaskUnattended serves PUT
// /agents/tasks/{namespace}/{name}/unattended. It reads the live task and the
// live Tenant, because a cached object can be older than the one that the
// administrator reviewed. The stored grant names the hash of the request, so a
// change after this read stops the grant.
func (s *Server) handlePutAgentTaskUnattended(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanGrantTaskUnattended(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	rt, ok := s.assistantOrDisabled(w)
	if !ok {
		return
	}
	var body struct {
		Tools    []string `json:"tools"`
		SpecHash string   `json:"specHash"`
	}
	if !s.decodeAgentTaskBody(w, r, &body) {
		return
	}
	// An absent list is an error, because an empty list removes the grant.
	if body.Tools == nil || body.SpecHash == "" {
		s.writeJSONError(w, http.StatusBadRequest, "tools and specHash are required")
		return
	}
	task, err := crdstore.Get[v1alpha1.AgentTask](ctx, s.deps.Store, r.PathValue("name"), r.PathValue("namespace"))
	if apierrors.IsNotFound(err) {
		s.writeJSONError(w, http.StatusNotFound, "agent task not found")
		return
	}
	if err != nil {
		s.deps.Logger.Error("read agent task", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "read agent task failed")
		return
	}
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, task.Spec.TenantRef.Name, "")
	if apierrors.IsNotFound(err) {
		s.writeJSONError(w, http.StatusConflict, "the Tenant of the task does not exist")
		return
	}
	if err != nil {
		s.deps.Logger.Error("read tenant of agent task", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "read tenant failed")
		return
	}
	hash := grant.Hash(&task.Spec, tenant.UID)
	if hash != body.SpecHash {
		s.writeJSONError(w, http.StatusConflict, "the task or its Tenant changed after the read; read the task again")
		return
	}
	for _, tool := range body.Tools {
		if !slices.Contains(task.Spec.Unattended, tool) {
			s.writeJSONError(w, http.StatusUnprocessableEntity, "the task does not request "+tool+" in spec.unattended")
			return
		}
	}

	// The stored list has the order of the task and no repeated tool.
	var tools []string
	for _, tool := range task.Spec.Unattended {
		if slices.Contains(body.Tools, tool) && !slices.Contains(tools, tool) {
			tools = append(tools, tool)
		}
	}

	actor, key := ActorFrom(claims), grant.Key(task)
	var stored *agent.TaskGrant
	settings := agent.Settings{}
	if len(tools) > 0 {
		stored = &agent.TaskGrant{Tools: tools, UID: string(task.UID), Hash: hash, By: actor, At: time.Now().UTC()}
		settings.AgentTaskUnattended = map[string]agent.TaskGrant{key: *stored}
	}
	if err := rt.Store.PutAgentTaskUnattended(ctx, key, stored, actor); err != nil {
		s.assistantStoreError(w, err)
		return
	}
	granted, reason := grant.Effective(task, tenant.UID, settings)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"namespace": task.Namespace, "name": task.Name,
		"unattended": AgentTaskUnattendedView{
			Requested: append([]string{}, task.Spec.Unattended...), Granted: append([]string{}, granted...), Reason: reason,
		},
	})
}
