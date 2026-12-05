package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/hibernation"
)

// browserLoginServer returns an OIDC server whose dashboard is
// varroa.example.com and whose session cookie domain is .example.com.
func browserLoginServer(t *testing.T) *Server {
	t.Helper()
	s := oidcTestServer(t)
	s.deps.DashboardURL = "https://varroa.example.com"
	s.deps.IdentityConfig.CookieDomain = ".example.com"
	return s
}

// browserLoginRequest builds GET /api/v1/login?state=<state>. Claims are
// attached when subject is not empty, as the middleware does for a valid session.
func browserLoginRequest(state, subject string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/login?state="+url.QueryEscape(state), nil)
	if subject != "" {
		r = r.WithContext(auth.ContextWithClaims(r.Context(), &auth.Claims{Subject: subject}))
	}
	return r
}

func TestHandleBrowserLogin_NoSessionStartsOIDCSignIn(t *testing.T) {
	s := browserLoginServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", ""))

	if w.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", w.Code)
	}
	want := "/api/v1/auth/login?return=" + url.QueryEscape("https://ci.example.com/job/x/")
	if got := w.Header().Get("Location"); got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestHandleBrowserLogin_PathModeStateBecomesRelative(t *testing.T) {
	s := browserLoginServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://varroa.example.com/jenkins/ns/ci/job/x/", ""))

	want := "/api/v1/auth/login?return=" + url.QueryEscape("/jenkins/ns/ci/job/x")
	if got := w.Header().Get("Location"); got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestHandleBrowserLogin_ForeignStateReturnsHome(t *testing.T) {
	s := browserLoginServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://evil.com/", ""))

	if got := w.Header().Get("Location"); got != "/api/v1/auth/login?return=%2F" {
		t.Errorf("Location = %q, want the sign-in with return /", got)
	}
}

func TestHandleBrowserLogin_LocalSessionShowsRefusal(t *testing.T) {
	s := browserLoginServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", "local:rescue"))

	assertRefusalPage(t, w)
	body := w.Body.String()
	if !strings.Contains(body, "does not accept local accounts") {
		t.Error("refusal page does not name local accounts")
	}
	if !strings.Contains(body, "/api/v1/auth/login?return=") {
		t.Error("refusal page lacks the single sign-on link")
	}
}

func TestHandleBrowserLogin_OIDCSessionShowsRefusal(t *testing.T) {
	s := browserLoginServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", "alice"))

	assertRefusalPage(t, w)
	body := w.Body.String()
	if !strings.Contains(body, "did not accept your session") {
		t.Error("refusal page does not name the refused session")
	}
	if strings.Contains(body, "local accounts") {
		t.Error("OIDC refusal page names local accounts")
	}
}

func TestHandleBrowserLogin_LocalModeGoesToLoginPage(t *testing.T) {
	s := localTestServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", ""))

	if w.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", w.Code)
	}
	if got := w.Header().Get("Location"); got != "/login" {
		t.Errorf("Location = %q, want /login", got)
	}
}

func TestHandleBrowserLogin_LocalModeSessionHasNoSSOLink(t *testing.T) {
	s := localTestServer(t)
	w := httptest.NewRecorder()
	s.HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", "admin"))

	assertRefusalPage(t, w)
	if strings.Contains(w.Body.String(), "/api/v1/auth/login") {
		t.Error("local-mode refusal page links to the OIDC sign-in")
	}
}

// TestHandleBrowserLogin_AcceptedSessionNeverRedirects proves that a session
// the dashboard accepts never answers with a redirect back to the controller.
// A redirect would loop, because the controller refuses that session again.
func TestHandleBrowserLogin_AcceptedSessionNeverRedirects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		server  func(*testing.T) *Server
		subject string
	}{
		{"OIDC session", browserLoginServer, "alice"},
		{"local session beside OIDC", browserLoginServer, "local:rescue"},
		{"local session in local mode", localTestServer, "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.server(t).HandleBrowserLogin(w, browserLoginRequest("https://ci.example.com/job/x/", tc.subject))
			if w.Code == http.StatusFound || w.Header().Get("Location") != "" {
				t.Errorf("status %d with Location %q, want no redirect", w.Code, w.Header().Get("Location"))
			}
		})
	}
}

// TestHandleBrowserLogin_RefusalFollowsThemeCookies proves that the refusal
// page takes the dashboard palette and the theme and accent of the cookies.
// A missing or unknown value leaves the attribute out, so the page follows
// the browser setting.
func TestHandleBrowserLogin_RefusalFollowsThemeCookies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cookies []*http.Cookie
		html    string
	}{
		{"no cookie", nil, `<html lang="en">`},
		{"dark", []*http.Cookie{{Name: hibernation.ThemeCookie, Value: "dark"}}, `<html lang="en" data-theme="dark">`},
		{"light and rust", []*http.Cookie{
			{Name: hibernation.ThemeCookie, Value: "light"},
			{Name: hibernation.AccentCookie, Value: "rust"},
		}, `<html lang="en" data-theme="light" data-accent="rust">`},
		{"unknown values", []*http.Cookie{
			{Name: hibernation.ThemeCookie, Value: `dark"><x`},
			{Name: hibernation.AccentCookie, Value: "teal"},
		}, `<html lang="en">`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := browserLoginRequest("https://ci.example.com/job/x/", "alice")
			for _, c := range tc.cookies {
				r.AddCookie(c)
			}
			w := httptest.NewRecorder()
			browserLoginServer(t).HandleBrowserLogin(w, r)

			assertRefusalPage(t, w)
			body := w.Body.String()
			if !strings.Contains(body, tc.html) {
				t.Errorf("refusal page lacks %q", tc.html)
			}
			if !strings.Contains(body, hibernation.ThemeCSS()) {
				t.Error("refusal page lacks the dashboard palette")
			}
		})
	}
}

// assertRefusalPage checks the shape of the 403 refusal page. The page
// holds no script and loads no other file.
func assertRefusalPage(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	body := w.Body.String()
	for _, forbidden := range []string{"<script", "<link", "src=", "url(", "@import"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("refusal page holds %q", forbidden)
		}
	}
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, want none", loc)
	}
	if xfo := w.Header().Get("X-Frame-Options"); xfo != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", xfo)
	}
	if csp := w.Header().Get("Content-Security-Policy"); csp != "frame-ancestors 'none'" {
		t.Errorf("Content-Security-Policy = %q, want frame-ancestors 'none'", csp)
	}
}

// TestRouter_GetLoginReachesBrowserLogin proves that GET /api/v1/login reaches
// the realm entry while POST and other methods keep the local sign-in handler.
func TestRouter_GetLoginReachesBrowserLogin(t *testing.T) {
	h := NewRouter(browserLoginServer(t).deps)

	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/v1/login?state="+url.QueryEscape("https://ci.example.com/job/x/"), nil))
	if get.Code != http.StatusFound {
		t.Errorf("GET /api/v1/login: expected 302, got %d", get.Code)
	}

	put := httptest.NewRecorder()
	h.ServeHTTP(put, httptest.NewRequest(http.MethodPut, "/api/v1/login", nil))
	if put.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT /api/v1/login: expected 405, got %d", put.Code)
	}
}
