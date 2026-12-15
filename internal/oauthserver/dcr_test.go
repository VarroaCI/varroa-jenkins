package oauthserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// validRegistration is a registration body that the registrar accepts.
const validRegistration = `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":["authorization_code","refresh_token"]}`

// dynamicClientID is the form of a dynamic client ID.
var dynamicClientID = regexp.MustCompile(`^dcr_[a-z2-7]{26}$`)

// dcrConfig gives the configuration of the registration tests: DCR on with
// perMinute registrations a minute.
func dcrConfig(perMinute int) Config {
	cfg := testConfig()
	cfg.DCREnabled = true
	cfg.DCRRate = perMinute
	return cfg
}

// dcrServer builds a Server over st with the fixed clock testClock, and
// mounts its routes and its metadata documents on a new mux.
func dcrServer(t *testing.T, cfg Config, st *store.Store) (*Server, *http.ServeMux) {
	t.Helper()
	s, err := NewServer(cfg, "https://app.example.com", st, newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.now = testClock
	mux := http.NewServeMux()
	s.Register(mux)
	s.RegisterMetadata(mux)
	return s, mux
}

// postRegistration sends body to the registration route. mod, when not nil,
// changes the request before it is sent.
func postRegistration(h http.Handler, body string, mod func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/register", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if mod != nil {
		mod(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// pendingValues gives each live value of the pending bucket, by key.
func pendingValues(t *testing.T, conn *bus.Conn) map[string][]byte {
	t.Helper()
	kv, err := conn.EnsureKVWithLimits(bus.OAuthPendingClientsBucket, 24*time.Hour, 64<<20, 24<<10)
	if err != nil {
		t.Fatalf("open the pending bucket: %v", err)
	}
	entries, err := kv.EntriesMatching(context.Background(), "client.*")
	if err != nil {
		t.Fatalf("scan the pending bucket: %v", err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		out[e.Key] = e.Value
	}
	return out
}

// registrationAnswer decodes a 201 answer. It fails the test for another
// status.
func registrationAnswer(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("code %d, body %s; want 201", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}
	return got
}

// wantRegistrationError checks a registration error answer: its status, its
// code, a description, and no stored record.
func wantRegistrationError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("code %d, body %s; want %d %s", rec.Code, rec.Body.String(), status, code)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode the error: %v (%s)", err, rec.Body.String())
	}
	if got["error"] != code || got["error_description"] == "" || len(got) != 2 {
		t.Fatalf("body %s; want error %s with a description", rec.Body.String(), code)
	}
	if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers %v; want JSON with Cache-Control no-store", rec.Header())
	}
}

func TestDCR(t *testing.T) {
	t.Run("validate", dcrValidate)
	t.Run("limits", dcrLimits)
}

// dcrValidate covers the checks of a registration and the record that it
// stores (R21).
func dcrValidate(t *testing.T) {
	ctx := context.Background()

	t.Run("a public client registers", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		rec := postRegistration(mux, validRegistration, nil)
		got := registrationAnswer(t, rec)
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := []string{"client_id", "client_id_issued_at", "client_name", "grant_types", "redirect_uris", "response_types", "token_endpoint_auth_method"}
		if !slices.Equal(keys, want) {
			t.Fatalf("answer fields %v, want %v: no registration_access_token and no client_secret", keys, want)
		}
		id, _ := got["client_id"].(string)
		if !dynamicClientID.MatchString(id) {
			t.Fatalf("client_id %q, want dcr_ and 26 lowercase base32 characters", id)
		}
		if got["client_id_issued_at"] != float64(testClock().Unix()) || got["client_name"] != "Tool" ||
			got["token_endpoint_auth_method"] != "none" {
			t.Fatalf("answer %v", got)
		}
		if b, _ := json.Marshal(got["response_types"]); string(b) != `["code"]` {
			t.Fatalf("response_types %s, want [\"code\"]", b)
		}
		if b, _ := json.Marshal(got["grant_types"]); string(b) != `["authorization_code","refresh_token"]` {
			t.Fatalf("grant_types %s", b)
		}
		if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("headers %v; want JSON with Cache-Control no-store", rec.Header())
		}
		stored, pending, err := st.Client(ctx, id)
		if err != nil || !pending {
			t.Fatalf("lookup: pending %v, err %v; want a pending record", pending, err)
		}
		if stored.ClientName != "Tool" || !slices.Equal(stored.RedirectURIs, []string{"http://127.0.0.1/cb"}) ||
			!slices.Equal(stored.GrantTypes, []string{"authorization_code", "refresh_token"}) || !stored.CreatedAt.Equal(testClock()) {
			t.Fatalf("stored record %+v", stored)
		}
		if n := len(pendingValues(t, conn)); n != 1 {
			t.Fatalf("pending records %d, want 1", n)
		}
	})

	t.Run("each registration gets a new ID", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{}))
		a := registrationAnswer(t, postRegistration(mux, validRegistration, nil))["client_id"]
		b := registrationAnswer(t, postRegistration(mux, validRegistration, nil))["client_id"]
		if a == b {
			t.Fatalf("two registrations got the ID %v", a)
		}
	})

	t.Run("absent or empty grant_types gives authorization_code only", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		for _, body := range []string{
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]}`,
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":[]}`,
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":null}`,
		} {
			got := registrationAnswer(t, postRegistration(mux, body, nil))
			if b, _ := json.Marshal(got["grant_types"]); string(b) != `["authorization_code"]` {
				t.Fatalf("%s: grant_types %s, want [\"authorization_code\"]", body, b)
			}
			stored, _, err := st.Client(ctx, got["client_id"].(string))
			if err != nil || !slices.Equal(stored.GrantTypes, []string{"authorization_code"}) {
				t.Fatalf("%s: stored grant types %v, err %v", body, stored, err)
			}
		}
	})

	t.Run("a repeated grant type is kept once", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{}))
		got := registrationAnswer(t, postRegistration(mux,
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":["refresh_token","authorization_code","refresh_token"]}`, nil))
		if b, _ := json.Marshal(got["grant_types"]); string(b) != `["refresh_token","authorization_code"]` {
			t.Fatalf("grant_types %s", b)
		}
	})

	t.Run("the accepted optional values pass", func(t *testing.T) {
		cfg := dcrConfig(30)
		cfg.RedirectSchemes = []string{"myapp"}
		_, mux := dcrServer(t, cfg, newTestStore(t, store.Config{}))
		ten := make([]string, 10)
		for i := range ten {
			ten[i] = `"https://a.example/cb` + string(rune('a'+i)) + `"`
		}
		for name, body := range map[string]string{
			"method none":                 `{"client_name":"Tool","redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"none"}`,
			"response_types code":         `{"client_name":"Tool","redirect_uris":["https://a.example/cb"],"response_types":["code"]}`,
			"a listed custom scheme":      `{"client_name":"Tool","redirect_uris":["myapp://cb"]}`,
			"ten redirect URIs":           `{"client_name":"Tool","redirect_uris":[` + strings.Join(ten, ",") + `]}`,
			"100 characters of two bytes": `{"client_name":"` + strings.Repeat("é", 100) + `","redirect_uris":["https://a.example/cb"]}`,
		} {
			if rec := postRegistration(mux, body, nil); rec.Code != http.StatusCreated {
				t.Fatalf("%s: code %d, body %s; want 201", name, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("other fields are not stored and not answered", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		got := registrationAnswer(t, postRegistration(mux,
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"logo_uri":"https://evil.example/l.png","scope":"admin","client_secret":"s","jwks_uri":"https://evil.example/k","software_statement":"x"}`, nil))
		for _, k := range []string{"logo_uri", "scope", "client_secret", "jwks_uri", "software_statement", "registration_access_token", "registration_client_uri"} {
			if _, ok := got[k]; ok {
				t.Fatalf("the answer holds %s", k)
			}
		}
		values := pendingValues(t, conn)
		raw, ok := values["client."+got["client_id"].(string)]
		if !ok || len(values) != 1 {
			t.Fatalf("pending values %v; want the one new record", values)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("decode the stored record: %v", err)
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if want := []string{"clientId", "clientName", "createdAt", "grantTypes", "redirectUris"}; !slices.Equal(keys, want) {
			t.Fatalf("stored fields %v, want %v", keys, want)
		}
	})

	t.Run("a body of 32 KiB passes and one more byte is refused", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{}))
		head := `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"pad":"`
		pad := strings.Repeat("x", maxRegistrationBody-len(head)-len(`"}`))
		exact := head + pad + `"}`
		if len(exact) != 32<<10 {
			t.Fatalf("body of %d bytes, want 32 KiB", len(exact))
		}
		if rec := postRegistration(mux, exact, nil); rec.Code != http.StatusCreated {
			t.Fatalf("32 KiB: code %d, body %s; want 201", rec.Code, rec.Body.String())
		}
		over := head + pad + `x"}`
		wantRegistrationError(t, postRegistration(mux, over, nil), http.StatusBadRequest, "invalid_client_metadata")
	})

	t.Run("each refusal answers 400 and stores nothing", func(t *testing.T) {
		long := "https://a.example/" + strings.Repeat("a", 2049-len("https://a.example/"))
		eleven := make([]string, 11)
		for i := range eleven {
			eleven[i] = `"https://a.example/cb` + string(rune('a'+i)) + `"`
		}
		amp := `"https://a.example/` + strings.Repeat("&", 2000) + `"`
		heavy := strings.TrimSuffix(strings.Repeat(amp+",", 10), ",")
		for _, c := range []struct {
			name, body, code string
		}{
			{"not JSON", `client_name=Tool`, "invalid_client_metadata"},
			{"a JSON array", `[]`, "invalid_client_metadata"},
			{"JSON null", `null`, "invalid_client_metadata"},
			{"an empty body", ``, "invalid_client_metadata"},
			{"text after the object", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]} x`, "invalid_client_metadata"},
			{"a field of the wrong type", `{"client_name":7,"redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a secret method", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"client_secret_basic"}`, "invalid_client_metadata"},
			{"an empty method", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":""}`, "invalid_client_metadata"},
			{"an unknown grant type", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":["client_credentials"]}`, "invalid_client_metadata"},
			{"a refresh token without the code grant", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":["refresh_token"]}`, "invalid_client_metadata"},
			{"an implicit grant type", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"grant_types":["authorization_code","implicit"]}`, "invalid_client_metadata"},
			{"a token response type", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"response_types":["token"]}`, "invalid_client_metadata"},
			{"two response types", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"response_types":["code","token"]}`, "invalid_client_metadata"},
			{"an empty response type list", `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"],"response_types":[]}`, "invalid_client_metadata"},
			{"no redirect URI", `{"client_name":"Tool"}`, "invalid_redirect_uri"},
			{"an empty redirect URI list", `{"client_name":"Tool","redirect_uris":[]}`, "invalid_redirect_uri"},
			{"eleven redirect URIs", `{"client_name":"Tool","redirect_uris":[` + strings.Join(eleven, ",") + `]}`, "invalid_redirect_uri"},
			{"http to another host", `{"client_name":"Tool","redirect_uris":["http://app.example/cb"]}`, "invalid_redirect_uri"},
			{"an unlisted custom scheme", `{"client_name":"Tool","redirect_uris":["myapp://cb"]}`, "invalid_redirect_uri"},
			{"a fragment", `{"client_name":"Tool","redirect_uris":["https://a.example/cb#f"]}`, "invalid_redirect_uri"},
			{"userinfo", `{"client_name":"Tool","redirect_uris":["https://u@a.example/cb"]}`, "invalid_redirect_uri"},
			{"an upper-case scheme", `{"client_name":"Tool","redirect_uris":["HTTPS://a.example/cb"]}`, "invalid_redirect_uri"},
			{"https with no host", `{"client_name":"Tool","redirect_uris":["https:///cb"]}`, "invalid_redirect_uri"},
			{"port 0", `{"client_name":"Tool","redirect_uris":["https://a.example:0/cb"]}`, "invalid_redirect_uri"},
			{"port 65536", `{"client_name":"Tool","redirect_uris":["https://a.example:65536/cb"]}`, "invalid_redirect_uri"},
			{"an IPv6 literal with a zone", `{"client_name":"Tool","redirect_uris":["https://[fe80::1%25eth0]/cb"]}`, "invalid_redirect_uri"},
			{"a host that is not ASCII", `{"client_name":"Tool","redirect_uris":["https://bücher.example/cb"]}`, "invalid_redirect_uri"},
			{"a redirect URI of 2049 bytes", `{"client_name":"Tool","redirect_uris":["` + long + `"]}`, "invalid_redirect_uri"},
			{"one bad URI among good ones", `{"client_name":"Tool","redirect_uris":["https://a.example/cb","http://app.example/cb"]}`, "invalid_redirect_uri"},
			{"no name", `{"redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"an empty name", `{"client_name":"","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a name of 101 characters", `{"client_name":"` + strings.Repeat("a", 101) + `","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a NUL in the name", `{"client_name":"a\u0000b","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a line feed in the name", `{"client_name":"a\nb","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a C1 control in the name", `{"client_name":"a\u0085b","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a bidi override in the name", `{"client_name":"a\u202eb","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a zero-width joiner in the name", `{"client_name":"a\u200db","redirect_uris":["http://127.0.0.1/cb"]}`, "invalid_client_metadata"},
			{"a record above 22 KiB", `{"client_name":"Tool","redirect_uris":[` + heavy + `]}`, "invalid_client_metadata"},
		} {
			t.Run(c.name, func(t *testing.T) {
				st, conn := newTestStoreConn(t, store.Config{})
				_, mux := dcrServer(t, dcrConfig(60), st)
				wantRegistrationError(t, postRegistration(mux, c.body, nil), http.StatusBadRequest, c.code)
				if n := len(pendingValues(t, conn)); n != 0 {
					t.Fatalf("a refused registration stored %d records", n)
				}
			})
		}
	})

	t.Run("the wrapper rules run before the registrar", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(1), newTestStore(t, store.Config{}))
		rec := postRegistration(mux, validRegistration, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"origin not allowed"}` {
			t.Fatalf("foreign origin: code %d, body %s; want 403", rec.Code, rec.Body.String())
		}
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodHead} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(m, "/api/v1/oauth/register", nil))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
				t.Fatalf("%s: code %d, Allow %q; want 405 with Allow POST", m, rec.Code, rec.Header().Get("Allow"))
			}
		}
		// The burst is 1: the refused requests used no token.
		registrationAnswer(t, postRegistration(mux, validRegistration, nil))
	})
}
