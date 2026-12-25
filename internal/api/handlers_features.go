package api

import (
	"net/http"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// featuresResponse holds one boolean for each opt-in feature. It carries no
// configuration value, no version, and no secret.
type featuresResponse struct {
	AgentTasks    bool `json:"agentTasks"`
	SecretsEngine bool `json:"secretsEngine"`
}

// handleFeatures answers which opt-in features are on. It needs a signed-in
// caller and no grant. The route exists in both states of each feature.
func (s *Server) handleFeatures(w http.ResponseWriter, r *http.Request) {
	if auth.ClaimsFromContext(r.Context()) == nil {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	s.writeJSON(w, http.StatusOK, featuresResponse{AgentTasks: s.deps.AgentTasks, SecretsEngine: s.deps.SecretsEngine})
}
