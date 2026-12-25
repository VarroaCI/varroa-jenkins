package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// TestFeatures checks the answer in both states of each feature signal, for a
// caller that holds no grant, and the refusal of a caller with no session.
func TestFeatures(t *testing.T) {
	cases := []struct {
		name       string
		tasks      bool
		engine     bool
		claims     *auth.Claims
		wantStatus int
		wantBody   string
	}{
		{"features off", false, false, &auth.Claims{Subject: "alice"}, http.StatusOK, `{"agentTasks":false,"secretsEngine":false}`},
		{"only agent tasks", true, false, &auth.Claims{Subject: "alice"}, http.StatusOK, `{"agentTasks":true,"secretsEngine":false}`},
		{"only the secrets engine", false, true, &auth.Claims{Subject: "alice"}, http.StatusOK, `{"agentTasks":false,"secretsEngine":true}`},
		{"anonymous caller", true, true, nil, http.StatusUnauthorized, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := NewRouter(&Dependencies{AgentTasks: c.tasks, SecretsEngine: c.engine, Authorizer: NewAuthorizer(testResolver(nil, nil), false)})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/features", nil)
			if c.claims != nil {
				req = req.WithContext(contextWithClaims(req.Context(), c.claims))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, c.wantStatus, rec.Body)
			}
			if c.wantBody != "" && strings.TrimSpace(rec.Body.String()) != c.wantBody {
				t.Errorf("body = %s, want %s", rec.Body, c.wantBody)
			}
		})
	}
}
