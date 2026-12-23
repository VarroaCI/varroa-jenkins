package auth

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stubAgentTask matches only the token "task-token".
type stubAgentTask struct{ err error }

func (s stubAgentTask) Verify(_ *http.Request, token string) (*Claims, string, bool, error) {
	if token != "task-token" {
		return nil, "", false, nil
	}
	if s.err != nil {
		return nil, "", true, s.err
	}
	return &Claims{Subject: "agent:ns/tenant-a/tasks/review"}, "run-1", true, nil
}

// TestAuthMiddleware_AgentTaskToken checks the session token of a run on the MCP
// endpoint and on another route: accepted, refused, not checked, and off.
func TestAuthMiddleware_AgentTaskToken(t *testing.T) {
	const (
		mcp    = "/api/v1/mcp"
		report = "/api/v1/task-runs/run-1/report"
		rmu    = "https://dash.example/.well-known/oauth-protected-resource/api/v1/mcp"
	)
	down := fmt.Errorf("%w: no connection", ErrUnavailable)
	for _, tc := range []struct {
		name, path, token string
		verifier          TenantAgentVerifier
		oauth             bool
		code              int
		body              string
	}{
		{"accepted", mcp, "task-token", stubAgentTask{}, true, 200, ""},
		{"accepted", report, "task-token", stubAgentTask{}, true, 200, ""},
		{"refused", mcp, "task-token", stubAgentTask{err: errors.New("the run ended")}, true, 401, `{"error":"invalid token"}`},
		{"refused with OAuth off", mcp, "task-token", stubAgentTask{err: errors.New("the run ended")}, false, 401, `{"error":"invalid token"}`},
		{"refused", report, "task-token", stubAgentTask{err: errors.New("other run")}, true, 401, `{"error":"invalid token"}`},
		{"store down", mcp, "task-token", stubAgentTask{err: down}, true, 503, `{"error":"authorization store unavailable"}`},
		{"store down", report, "task-token", stubAgentTask{err: down}, true, 503, `{"error":"authorization store unavailable"}`},
		{"feature off", mcp, "task-token", nil, true, 401, `{"error":"invalid token"}`},
		{"feature off", report, "task-token", nil, true, 401, `{"error":"invalid token"}`},
	} {
		t.Run(tc.name+" "+tc.path, func(t *testing.T) {
			cfg := MiddlewareConfig{
				Provider: &mockProvider{}, TenantAgentVerifier: stubTenantAgent{},
				AgentTaskVerifier: tc.verifier, OAuthEnabled: tc.oauth, ResourceMetadataURL: rmu,
			}
			var cred Credential
			var sid, subject string
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				cred, _ = CredentialFrom(r.Context())
				sid, _ = AgentSessionFrom(r.Context())
				subject = ClaimsFromContext(r.Context()).Subject
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			AuthMiddlewareWith(cfg, next, slog.New(slog.DiscardHandler)).ServeHTTP(rec, req)
			if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.body {
				t.Fatalf("answer = %d %s, want %d %s", rec.Code, rec.Body.String(), tc.code, tc.body)
			}
			if ok := cred.Kind == CredentialAgentTask && sid == "run-1" && subject == "agent:ns/tenant-a/tasks/review"; ok != (tc.code == 200) {
				t.Errorf("credential %+v, session %q, subject %q", cred, sid, subject)
			}
			challenge := rec.Header().Get("WWW-Authenticate")
			if want := tc.path == mcp && tc.code == 401 && tc.oauth; strings.Contains(challenge, `error="invalid_token"`) != want {
				t.Errorf("challenge = %q", challenge)
			}
			if (rec.Header().Get("Retry-After") != "") != (tc.code == 503) {
				t.Errorf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}
		})
	}
}
