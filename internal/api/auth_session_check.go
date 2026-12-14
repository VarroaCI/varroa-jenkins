package api

import (
	"net/http"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// localSessionCheckResponse is the JSON body for GET /api/v1/auth/session.
type localSessionCheckResponse struct {
	Subject string   `json:"subject"`
	Groups  []string `json:"groups"`
}

// HandleSessionCheck answers the present groups of a local account session
// for the Jenkins security realm. The auth middleware verifies the bearer
// token first. For a local session, Verify reads the present User and Group
// objects. So this route applies every rule of the request path.
//
// The token itself is the credential, so the answer holds only what its
// holder can read. The route answers only for a local session sent as a
// bearer header: an API key, an IdP or LDAP session, and a cookie without
// a bearer header get 401.
func (s *Server) HandleSessionCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims := auth.ClaimsFromContext(r.Context())
	header := r.Header.Get("Authorization")
	bearer, ok := strings.CutPrefix(header, "Bearer ")
	if claims == nil || claims.UserUID == "" || !ok || bearer == "" || strings.HasPrefix(bearer, "vk_") {
		s.writeJSONError(w, http.StatusUnauthorized, "not a local account session")
		return
	}
	groups := claims.Groups
	if groups == nil {
		groups = []string{}
	}
	s.writeJSON(w, http.StatusOK, localSessionCheckResponse{Subject: claims.Subject, Groups: groups})
}
