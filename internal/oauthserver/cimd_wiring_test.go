package oauthserver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/cimd"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// cimdClientID is the client ID of the wiring tests. The certificate of
// httptest names example.com.
const cimdClientID = "https://example.com/meta.json"

// busyFetcher refuses each fetch for load, as a fetcher with 8 running
// and 32 waiting fetches does. TestCIMD/fetch proves that count.
type busyFetcher struct{}

func (busyFetcher) Fetch(context.Context, string) (*store.ClientInfo, error) {
	return nil, fmt.Errorf("test: %w", store.ErrFetchBusy)
}

// cimdDocServer starts a TLS test server and gives a transport that sends
// each request to it.
func cimdDocServer(t *testing.T, h http.Handler) http.RoundTripper {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	base := srv.Client().Transport.(*http.Transport)
	return &http.Transport{
		TLSClientConfig: base.TLSClientConfig.Clone(),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
		DisableKeepAlives: true,
	}
}

// cimdDoc answers the document of the client ID of the request path.
func cimdDoc(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"client_id":"https://example.com%s","client_name":"Doc tool","redirect_uris":["http://127.0.0.1/cb"]}`, r.URL.Path)
}

// cimdServer builds a server over a new store with CIMD on or off. With
// CIMD on, the fetcher sends each request through rt.
func cimdServer(t *testing.T, on bool, rt http.RoundTripper) (*Server, *http.ServeMux, *store.Store) {
	t.Helper()
	cfg := testConfig()
	cfg.CIMDEnabled = on
	st := newTestStore(t, store.Config{})
	s, err := NewServer(cfg, "https://app.example.com", st, newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if on {
		if s.lookup.fetcher == nil {
			t.Fatal("CIMD on built no fetcher")
		}
		s.lookup.fetcher = cimd.New(nil, nil, nil, cimd.WithTransport(rt))
	} else if s.lookup.fetcher != nil {
		t.Fatal("CIMD off built a fetcher")
	}
	mux := http.NewServeMux()
	s.Register(mux)
	s.RegisterMetadata(mux)
	return s, mux, st
}

// cimdAuthorize sends an authorize request of clientID through mux.
func cimdAuthorize(mux http.Handler, clientID string) *httptest.ResponseRecorder {
	q := validAuthorizeQuery()
	q.Set("client_id", clientID)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	return rec
}

// serverDocument gives the body of the authorization server metadata.
func serverDocument(t *testing.T, mux http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("server document: code %d", rec.Code)
	}
	return rec.Body.String()
}

// TestCIMDWiring checks that the fetcher and the metadata field switch
// together, and the error page of each fetch result (R19, R25, R3).
func TestCIMDWiring(t *testing.T) {
	t.Run("CIMD on: the client reaches the consent page and the document names the method", func(t *testing.T) {
		_, mux, st := cimdServer(t, true, cimdDocServer(t, http.HandlerFunc(cimdDoc)))
		rec := cimdAuthorize(mux, cimdClientID)
		id := requestIDOf(t, rec)
		v := requestView(t, st, id)
		if v.Client.ID != cimdClientID || v.Client.Kind != "metadataDocument" || !v.Client.Verified ||
			v.Client.IDHost != "example.com" || v.Client.Name != "Doc tool" {
			t.Fatalf("snapshot %+v", v.Client)
		}
		if doc := serverDocument(t, mux); !strings.HasSuffix(doc, `,"client_id_metadata_document_supported":true}`) {
			t.Fatalf("document %s; want client_id_metadata_document_supported", doc)
		}
	})

	t.Run("CIMD off: the client is unknown and the document names no method", func(t *testing.T) {
		_, mux, _ := cimdServer(t, false, nil)
		rec := cimdAuthorize(mux, cimdClientID)
		if got := errorCode(rec); got != "invalid_client" {
			t.Fatalf("code %d, Location %q; want invalid_client", rec.Code, rec.Header().Get("Location"))
		}
		if doc := serverDocument(t, mux); strings.Contains(doc, "client_id_metadata_document_supported") {
			t.Fatalf("document %s; want no client_id_metadata_document_supported", doc)
		}
	})

	t.Run("a document behind a redirect is an unknown client", func(t *testing.T) {
		var target atomic.Int32
		h := http.NewServeMux()
		h.HandleFunc("/meta.json", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other.json", http.StatusFound)
		})
		h.HandleFunc("/other.json", func(w http.ResponseWriter, r *http.Request) {
			target.Add(1)
			cimdDoc(w, r)
		})
		_, mux, _ := cimdServer(t, true, cimdDocServer(t, h))
		if got := errorCode(cimdAuthorize(mux, cimdClientID)); got != "invalid_client" || target.Load() != 0 {
			t.Fatalf("code %q, %d requests to the target; want invalid_client and none", got, target.Load())
		}
	})

	t.Run("a URL that fails the rules is an unknown client", func(t *testing.T) {
		_, mux, _ := cimdServer(t, true, cimdDocServer(t, http.HandlerFunc(cimdDoc)))
		for _, id := range []string{"https://127.0.0.1/meta.json", "https://example.com/", "https://example.com:8443/meta.json"} {
			if got := errorCode(cimdAuthorize(mux, id)); got != "invalid_client" {
				t.Fatalf("%s: code %q, want invalid_client", id, got)
			}
		}
	})

	t.Run("a busy fetcher sends the request to temporarily_unavailable", func(t *testing.T) {
		s, mux, _ := cimdServer(t, true, nil)
		s.lookup.fetcher = busyFetcher{}
		if got := errorCode(cimdAuthorize(mux, cimdClientID)); got != "temporarily_unavailable" {
			t.Fatalf("authorize: code %q, want temporarily_unavailable", got)
		}
		form := url.Values{"grant_type": {"authorization_code"}, "code": {"x"}, "client_id": {cimdClientID},
			"redirect_uri": {"http://127.0.0.1/cb"}, "code_verifier": {strings.Repeat("v", 43)}}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("token: code %d, body %s; want 503 temporarily_unavailable", rec.Code, rec.Body.String())
		}
	})

	t.Run("s.client still refuses each dial", func(t *testing.T) {
		s, _, _ := cimdServer(t, true, cimdDocServer(t, http.HandlerFunc(cimdDoc)))
		_, err := s.client.Get("https://example.com/")
		if err == nil || !strings.Contains(err.Error(), "outbound") {
			t.Fatalf("err %v; want the refusal of the library client", err)
		}
	})
}
