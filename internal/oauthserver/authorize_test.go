package oauthserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// authorizeServer builds a Server over a new store with the static clients
// static1 (loopback only) and mixed (https and loopback).
func authorizeServer(t *testing.T) *Server {
	t.Helper()
	return authorizeServerOn(t, newTestStore(t, store.Config{}))
}

// authorizeServerOn builds the server of the authorize tests over st.
func authorizeServerOn(t *testing.T, st *store.Store) *Server {
	t.Helper()
	srvCfg := testConfig()
	srvCfg.StaticClients = []StaticClient{
		{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}},
		{ClientID: "mixed", ClientName: "Mixed", RedirectURIs: []string{"https://c.example/cb", "http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}},
	}
	s, err := NewServer(srvCfg, "https://app.example.com", st, newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

// validAuthorizeQuery gives a query that the authorize route admits.
func validAuthorizeQuery() url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {"static1"},
		"redirect_uri":          {"http://127.0.0.1:5/cb"},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
		"scope":                 {"mcp:write"},
		"state":                 {"s"},
	}
}

// authorizeAnswer sends q to the authorize route of s and gives the answer.
func authorizeAnswer(t *testing.T, s *Server, q url.Values) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	s.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	return rec
}

// testClock gives one fixed instant for the limiter tests.
func testClock() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }

// requestIDOf reads the consent request ID of a successful authorize answer.
func requestIDOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	loc := rec.Header().Get("Location")
	id, ok := strings.CutPrefix(loc, "/oauth/consent?request=")
	if !ok || id == "" {
		t.Fatalf("code %d, Location %q; want the consent page", rec.Code, loc)
	}
	return id
}

// requestView reads a stored request and its Varroa part.
func requestView(t *testing.T, st *store.Store, id string) store.VarroaRequest {
	t.Helper()
	_, raw, _, err := st.ReadRequest(context.Background(), id)
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	v, err := store.DecodeVarroa(as.Store["varroa"])
	if err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return v
}

func TestAuthorize(t *testing.T) {
	errorPageOf := func(t *testing.T, rec *httptest.ResponseRecorder, code string) {
		t.Helper()
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/oauth/error?code="+code {
			t.Fatalf("code %d, Location %q; want the error page %s", rec.Code, rec.Header().Get("Location"), code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatal("a failed check set a cookie")
		}
	}

	t.Run("query over 4 KiB is invalid_request", func(t *testing.T) {
		s := authorizeServer(t)
		q := validAuthorizeQuery()
		q.Set("state", strings.Repeat("a", maxAuthorizeQuery))
		errorPageOf(t, authorizeAnswer(t, s, q), "invalid_request")
	})

	t.Run("the 61st new request in one minute is temporarily_unavailable", func(t *testing.T) {
		s := authorizeServer(t)
		now := testClock()
		s.authorizeWindow = newFixedWindow(func() time.Time { return now })
		for i := range authorizeLimit {
			if !s.authorizeWindow.allow() {
				t.Fatalf("call %d refused", i+1)
			}
		}
		errorPageOf(t, authorizeAnswer(t, s, validAuthorizeQuery()), "temporarily_unavailable")
	})

	t.Run("the request share of the flows count is temporarily_unavailable", func(t *testing.T) {
		st := newTestStore(t, store.Config{Counts: store.Counts{Flows: 2}})
		s := authorizeServerOn(t, st)
		if err := st.CreateRequest(context.Background(), "filler", []byte(`{"id":"filler"}`)); err != nil {
			t.Fatalf("create filler: %v", err)
		}
		full, err := st.RequestShareFull(context.Background())
		if err != nil || !full {
			t.Fatalf("request share full %v, err %v; want full", full, err)
		}
		errorPageOf(t, authorizeAnswer(t, s, validAuthorizeQuery()), "temporarily_unavailable")
		if err := st.CreateReplay(context.Background(), strings.Repeat("0", 16), store.Replay{}); err != nil {
			t.Fatalf("a replay create was refused: %v", err)
		}
	})

	t.Run("response_mode fragment is invalid_request", func(t *testing.T) {
		s := authorizeServer(t)
		q := validAuthorizeQuery()
		q.Set("response_mode", "fragment")
		errorPageOf(t, authorizeAnswer(t, s, q), "invalid_request")
	})

	t.Run("unknown client is invalid_client", func(t *testing.T) {
		s := authorizeServer(t)
		q := validAuthorizeQuery()
		q.Set("client_id", "nobody")
		errorPageOf(t, authorizeAnswer(t, s, q), "invalid_client")
	})

	t.Run("busy metadata fetcher is temporarily_unavailable", func(t *testing.T) {
		s := authorizeServer(t)
		s.lookup.fetcher = &fakeFetcher{err: store.ErrFetchBusy}
		q := validAuthorizeQuery()
		q.Set("client_id", "https://client.example/meta.json")
		errorPageOf(t, authorizeAnswer(t, s, q), "temporarily_unavailable")
	})

	t.Run("unmatched redirect URI is invalid_redirect_uri", func(t *testing.T) {
		s := authorizeServer(t)
		q := validAuthorizeQuery()
		q.Set("redirect_uri", "http://127.0.0.1:5/other")
		errorPageOf(t, authorizeAnswer(t, s, q), "invalid_redirect_uri")
	})

	t.Run("a valid request stores its snapshot before the redirect", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		rec := authorizeAnswer(t, s, validAuthorizeQuery())
		id := requestIDOf(t, rec)
		if rec.Code != http.StatusFound {
			t.Fatalf("code %d, want 302", rec.Code)
		}
		if len(rec.Result().Cookies()) != 1 {
			t.Fatalf("%d cookies, want 1 binding cookie", len(rec.Result().Cookies()))
		}
		v := requestView(t, st, id)
		if v.State != "pending" || v.Client.ID != "static1" || v.Client.RedirectURI != "http://127.0.0.1:5/cb" {
			t.Fatalf("stored request %+v", v)
		}
	})

	t.Run("a resource with an upper-case host reaches the consent page", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		q := validAuthorizeQuery()
		q.Set("resource", "https://APP.example.com/api/v1/mcp/")
		rec := authorizeAnswer(t, s, q)
		requestIDOf(t, rec)
	})

	t.Run("another resource goes back to the client as invalid_target", func(t *testing.T) {
		s := authorizeServer(t)
		q := validAuthorizeQuery()
		q.Set("resource", "https://other.example/api/v1/mcp")
		rec := authorizeAnswer(t, s, q)
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "http://127.0.0.1:5/cb") {
			t.Fatalf("code %d, Location %q; want 303 to the client", rec.Code, loc)
		}
		parsed, err := url.Parse(loc)
		if err != nil || parsed.Query().Get("error") != "invalid_target" {
			t.Fatalf("Location %q; want error=invalid_target", loc)
		}
	})

	t.Run("loopbackOnly is true for a loopback client and false for a mixed one", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		loop := requestIDOf(t, authorizeAnswer(t, s, validAuthorizeQuery()))
		if !requestView(t, st, loop).Client.LoopbackOnly {
			t.Fatal("loopback client: LoopbackOnly false")
		}
		q := validAuthorizeQuery()
		q.Set("client_id", "mixed")
		mixed := requestIDOf(t, authorizeAnswer(t, s, q))
		if requestView(t, st, mixed).Client.LoopbackOnly {
			t.Fatal("mixed client: LoopbackOnly true")
		}
	})

	t.Run("a failed session save drops the answer", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		s := authorizeServerOn(t, st)
		s.lookup.fetcher = &closeOnFetch{conn: conn}
		q := validAuthorizeQuery()
		q.Set("client_id", "https://client.example/meta.json")
		rec := authorizeAnswer(t, s, q)
		errorPageOf(t, rec, "temporarily_unavailable")
	})
}

// closeOnFetch closes the store connection on its first fetch, so the
// session save of the request fails at once. It then gives a valid metadata
// document.
type closeOnFetch struct {
	conn *bus.Conn
	once bool
}

func (f *closeOnFetch) Fetch(context.Context, string) (*store.ClientInfo, error) {
	if !f.once {
		f.once = true
		f.conn.Close()
	}
	return &store.ClientInfo{Name: "Doc", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}}, nil
}
