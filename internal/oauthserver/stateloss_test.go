package oauthserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/cimd"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// lossResourceMetadata is the resource metadata URL of the challenge in the
// state-loss test.
const lossResourceMetadata = "https://app.example.com/.well-known/oauth-protected-resource/api/v1/mcp"

// lossKeys accepts the API key lossKey and refuses each other key.
type lossKeys struct{}

const lossKey = "vk_loss.secret"

func (lossKeys) Verify(_ context.Context, tok string) (*auth.Claims, error) {
	if tok != lossKey {
		return nil, errors.New("refused")
	}
	return &auth.Claims{Subject: "alice", PreferredUsername: "alice"}, nil
}

func (lossKeys) CheckKey(_ context.Context, prefix string) (*auth.Claims, error) {
	if prefix != "loss" {
		return nil, errors.New("refused")
	}
	return &auth.Claims{Subject: "alice", PreferredUsername: "alice"}, nil
}

// lossAgents accepts the Tenant agent token lossAgentToken. It does not
// match each other token.
type lossAgents struct{}

const lossAgentToken = "loss-agent-token"

func (lossAgents) Verify(_ *http.Request, tok string) (*auth.Claims, string, bool, error) {
	if tok != lossAgentToken {
		return nil, "", false, nil
	}
	return &auth.Claims{Subject: "agent:ns/t/a"}, "session-1", true, nil
}

// lossConnect opens a bus connection to srv. The connection closes at the end
// of the test.
func lossConnect(t *testing.T, srv *server.Server) *bus.Conn {
	t.Helper()
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// lossFlow builds one BFF replica over a new store on its own connection to
// srv: the static client refresh1, registration on, and the metadata document
// fetch through rt.
func lossFlow(t *testing.T, srv *server.Server, rt http.RoundTripper) *flow {
	t.Helper()
	st, err := store.New(lossConnect(t, srv), store.Config{})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	cfg := testConfig()
	cfg.StaticClients = []StaticClient{
		{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}},
		refreshClient,
	}
	cfg.DCREnabled = true
	cfg.DCRRate = 30
	cfg.CIMDEnabled = true
	users := newFakeUsers()
	s, err := NewServer(cfg, "https://app.example.com", st, users, "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.lookup.fetcher = cimd.New(nil, nil, nil, cimd.WithTransport(rt))
	mux := http.NewServeMux()
	s.Register(mux)
	h := auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: flowProvider{mode: auth.AuthModeLocal, tokens: flowTokens()}, OAuthEnabled: true}, mux, slog.Default())
	return &flow{t: t, st: st, s: s, users: users, h: h}
}

// lossTokens redeems code of client and gives the access token and the
// refresh token of the answer.
func lossTokens(t *testing.T, f *flow, code, client string) (access, refresh string) {
	t.Helper()
	form := codeForm(code, testVerifier)
	form.Set("client_id", client)
	rec := f.token(form)
	if rec.Code != http.StatusOK {
		t.Fatalf("redeem a code of %s: code %d; want 200", client, rec.Code)
	}
	a := decodeAnswer(t, rec)
	return a.AccessToken, a.RefreshToken
}

// lossAuthorize sends an authorize request of client through f.
func lossAuthorize(f *flow, client string) *httptest.ResponseRecorder {
	q := validAuthorizeQuery()
	q.Set("client_id", client)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	return rec
}

// lossRegister registers a dynamic client through f and gives its client ID.
func lossRegister(t *testing.T, f *flow) string {
	t.Helper()
	id, _ := registrationAnswer(t, postRegistration(f.h, validRegistration, nil))["client_id"].(string)
	if !dynamicClientID.MatchString(id) {
		t.Fatalf("client ID %q is not a dynamic client ID", id)
	}
	return id
}

// lossCode runs a sign-in of client through f with the approval of alice and
// gives its code.
func lossCode(f *flow, client string) string {
	q := validAuthorizeQuery()
	q.Set("client_id", client)
	return f.codeFor(q)
}

// TestStateLoss deletes the four OAuth streams and starts a new replica, as a
// loss of the JetStream state and a BFF restart do. No old token, client, or
// request is valid after it, and each client kind can sign in again (R50,
// D18). The API key, the Tenant agent token, and the session read no OAuth
// bucket.
func TestStateLoss(t *testing.T) {
	ctx := context.Background()
	srv := startNATS(t)
	rt := cimdDocServer(t, http.HandlerFunc(cimdDoc))
	old := lossFlow(t, srv, rt)

	// A static client grant with an access token and a refresh token.
	q := validAuthorizeQuery()
	q.Set("client_id", "refresh1")
	q.Set("scope", "mcp:write offline_access")
	liveAccess, liveRefresh := lossTokens(t, old, old.codeFor(q), "refresh1")
	if liveRefresh == "" {
		t.Fatal("the static client got no refresh token")
	}
	oldVerifier := old.s.Verifier()
	if _, _, err := oldVerifier.Verify(ctx, liveAccess); err != nil {
		t.Fatalf("the access token before the loss: %v", err)
	}

	// A grant that its user revoked, with its access token.
	revokedAccess, _ := lossTokens(t, old, old.codeFor(validAuthorizeQuery()), "static1")
	revokedKey := grantKeyOf(t, "vma_", revokedAccess)
	if err := old.s.RevokeGrant(ctx, revokedKey, "user", "alice"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !revokedWith(t, old.st, revokedKey, "user") {
		t.Fatal("the grant is not revoked by its user")
	}

	// A pending dynamic client and an active one.
	pending := lossRegister(t, old)
	active := lossRegister(t, old)
	lossCode(old, active)
	if _, isPending, err := old.st.Client(ctx, active); err != nil || isPending {
		t.Fatalf("the approved dynamic client: pending %v, error %v; want active", isPending, err)
	}
	if _, isPending, err := old.st.Client(ctx, pending); err != nil || !isPending {
		t.Fatalf("the new dynamic client: pending %v, error %v; want pending", isPending, err)
	}

	// An open consent request.
	requestID, _ := old.consent()
	if _, _, err := old.s.GetRequest(ctx, requestID); err != nil {
		t.Fatalf("the consent request before the loss: %v", err)
	}

	// The loss: an administrator deletes the four streams.
	admin := lossConnect(t, srv)
	for _, b := range []string{bus.OAuthFlowsBucket, bus.OAuthGrantsBucket, bus.OAuthClientsBucket, bus.OAuthPendingClientsBucket} {
		if err := admin.JetStream().DeleteStream("KV_" + b); err != nil {
			t.Fatalf("delete the stream of %s: %v", b, err)
		}
	}

	// The restart: a new store creates the four buckets again.
	f := lossFlow(t, srv, rt)
	for _, b := range []string{bus.OAuthFlowsBucket, bus.OAuthGrantsBucket, bus.OAuthClientsBucket, bus.OAuthPendingClientsBucket} {
		if _, err := admin.JetStream().StreamInfo("KV_" + b); err != nil {
			t.Fatalf("the store did not create %s again: %v", b, err)
		}
	}
	v := f.s.Verifier()
	mw := auth.AuthMiddlewareWith(auth.MiddlewareConfig{
		Provider:            flowProvider{mode: auth.AuthModeLocal, tokens: flowTokens()},
		KeyVerifier:         lossKeys{},
		TenantAgentVerifier: lossAgents{},
		OAuthVerifier:       v,
		OAuthEnabled:        true,
		ResourceMetadataURL: lossResourceMetadata,
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }), slog.Default())
	call := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec
	}

	t.Run("the old access token is refused with the challenge", func(t *testing.T) {
		if _, _, err := v.Verify(ctx, liveAccess); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify: %v; want errInvalid", err)
		}
		rec := call(http.MethodPost, "/api/v1/mcp", liveAccess)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Fatalf("code %d, challenge %q; want 401 invalid_token", rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	})

	t.Run("the old refresh token gets invalid_grant", func(t *testing.T) {
		rec := f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {liveRefresh}, "client_id": {"refresh1"}})
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("the revoked grant stays refused", func(t *testing.T) {
		if _, _, err := v.Verify(ctx, revokedAccess); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify: %v; want errInvalid", err)
		}
		if rec := call(http.MethodPost, "/api/v1/mcp", revokedAccess); rec.Code != http.StatusUnauthorized {
			t.Fatalf("code %d; want 401", rec.Code)
		}
	})

	t.Run("the old dynamic clients are unknown", func(t *testing.T) {
		for _, id := range []string{active, pending} {
			if got := errorCode(lossAuthorize(f, id)); got != "invalid_client" {
				t.Fatalf("client %s: code %q; want invalid_client", id, got)
			}
		}
	})

	t.Run("the old consent request is gone", func(t *testing.T) {
		if _, _, err := f.s.GetRequest(ctx, requestID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetRequest: %v; want store.ErrNotFound", err)
		}
	})

	t.Run("each client kind signs in again", func(t *testing.T) {
		access, _ := lossTokens(t, f, lossCode(f, "static1"), "static1")
		if _, _, err := v.Verify(ctx, access); err != nil {
			t.Fatalf("the new access token of the static client: %v", err)
		}
		if rec := call(http.MethodPost, "/api/v1/mcp", access); rec.Code != http.StatusOK {
			t.Fatalf("the new access token on the MCP endpoint: code %d; want 200", rec.Code)
		}
		if lossCode(f, cimdClientID) == "" {
			t.Fatal("the metadata document client got no code")
		}
		again := lossRegister(t, f)
		if again == active || again == pending {
			t.Fatal("a new registration got an old client ID")
		}
		if lossCode(f, again) == "" {
			t.Fatal("the registered client got no code")
		}
	})

	t.Run("the API key, the Tenant agent token, and the session work", func(t *testing.T) {
		for _, c := range []struct{ method, path, token string }{
			{http.MethodPost, "/api/v1/mcp", lossKey},
			{http.MethodPost, "/api/v1/mcp", lossAgentToken},
			{http.MethodGet, "/api/v1/controllers", "alice-token"},
		} {
			if rec := call(c.method, c.path, c.token); rec.Code != http.StatusOK {
				t.Fatalf("%s %s: code %d; want 200", c.method, c.path, rec.Code)
			}
		}
	})
}
