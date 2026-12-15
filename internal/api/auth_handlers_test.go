package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuthConfigMCPOAuth(t *testing.T) {
	read := func(t *testing.T, deps *Dependencies) (map[string]any, string) {
		t.Helper()
		w := httptest.NewRecorder()
		NewServer(deps).HandleAuthConfig(w, httptest.NewRequest(http.MethodGet, "/auth-config", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got, w.Body.String()
	}

	t.Run("default dependencies", func(t *testing.T) {
		got, body := read(t, &Dependencies{Auth: &mockOIDCProvider{}})
		if v, ok := got["mcpOAuth"].(bool); !ok || v {
			t.Fatalf("body = %s, want mcpOAuth false", body)
		}
		if !strings.Contains(body, `"mcpOAuth":false`) {
			t.Fatalf("body = %s, want the field written", body)
		}
	})

	t.Run("on", func(t *testing.T) {
		got, body := read(t, &Dependencies{Auth: &mockOIDCProvider{}, MCPOAuth: true})
		if v, ok := got["mcpOAuth"].(bool); !ok || !v {
			t.Fatalf("body = %s, want mcpOAuth true", body)
		}
	})
}
