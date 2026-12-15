package oauthserver

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// testServer builds a Server over a new store, with the static clients and
// the users of each test.
func testServer(t *testing.T, cfg Config, users *fakeUsers) *Server {
	t.Helper()
	st := newTestStore(t, store.Config{})
	s, err := NewServer(cfg, "https://app.example.com", st, users, "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

func TestNewServer(t *testing.T) {
	t.Run("provider builds and the scope openid is not known", func(t *testing.T) {
		cfg := testConfig()
		cfg.StaticClients = []StaticClient{{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}}}
		s := testServer(t, cfg, newFakeUsers())
		mux := http.NewServeMux()
		s.Register(mux)
		q := url.Values{
			"response_type": {"code"}, "client_id": {"static1"}, "redirect_uri": {"http://127.0.0.1:5/cb"},
			"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
			"scope": {"openid mcp:write"}, "state": {"s"},
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "http://127.0.0.1:5/cb") {
			t.Fatalf("code %d, Location %q; want 303 to the client", rec.Code, loc)
		}
		parsed, err := url.Parse(loc)
		if err != nil || parsed.Query().Get("error") != "invalid_scope" {
			t.Fatalf("Location %q; want error=invalid_scope", loc)
		}
	})

	t.Run("token lifetime is the access lifetime, opaque", func(t *testing.T) {
		cfg := testConfig()
		s := testServer(t, cfg, newFakeUsers())
		opts := s.tokenOptions(context.Background(), nil, nil)
		if opts.Format != goidc.TokenFormatOpaque || opts.LifetimeSecs != int(cfg.AccessTTL.Seconds()) {
			t.Fatalf("token options %+v", opts)
		}
	})

	t.Run("token forms", func(t *testing.T) {
		ctx := context.Background()
		id := strings.Repeat("ab", 16)
		access := accessToken(ctx, &goidc.Grant{ID: id})
		refresh := newRefreshToken(ctx, id)
		if !regexp.MustCompile(`^vma_[0-9a-f]{32}_[A-Za-z0-9_-]{43}$`).MatchString(access) {
			t.Fatal("access token form is wrong")
		}
		if !regexp.MustCompile(`^vmr_[0-9a-f]{32}_[A-Za-z0-9_-]{43}$`).MatchString(refresh) {
			t.Fatal("refresh token form is wrong")
		}
	})

	t.Run("the library client refuses each dial", func(t *testing.T) {
		s := testServer(t, testConfig(), newFakeUsers())
		_, err := s.client.Get("https://example.com/")
		if err == nil || !strings.Contains(err.Error(), "outbound") {
			t.Fatalf("dial error %v, want one that holds outbound", err)
		}
	})

	t.Run("a bad static client stops the start with its name", func(t *testing.T) {
		cfg := testConfig()
		cfg.StaticClients = []StaticClient{{ClientID: "broken-client", ClientName: "B", RedirectURIs: []string{"https://evil.example/cb", "http://evil.example/cb"}}}
		_, err := NewServer(cfg, "https://app.example.com", newTestStore(t, store.Config{}), newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default())
		if err == nil || !strings.Contains(err.Error(), "broken-client") {
			t.Fatalf("NewServer error %v, want one that names the client", err)
		}
	})
}

func TestGrantID(t *testing.T) {
	tx := &store.Tx{Route: "callback", Decider: &store.Decider{Owner: "alice", OwnerKind: "user"}}
	ctx := store.ContextWithTx(context.Background(), tx)
	id := grantID(ctx)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("grant ID %q is not 32 hex characters", id)
	}
	if id[:16] != store.Owner16("alice") {
		t.Fatalf("owner prefix %q, want %q", id[:16], store.Owner16("alice"))
	}
	key, ok := store.GrantKey(id)
	if !ok || tx.GrantKey != key {
		t.Fatalf("tx.GrantKey = %q, want %q", tx.GrantKey, key)
	}
	if other := grantID(ctx); other == id || other[:16] != id[:16] {
		t.Fatalf("second grant ID %q: want the same owner prefix and new random part", other)
	}
}
