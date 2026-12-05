package api

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/hibernation"
)

// Refusal messages. Each one names the cause and the next step.
const (
	refusedSessionMessage   = "You are signed in, but this Jenkins controller did not accept your session. Ask an administrator to check the cookie domain and the issuer of the controller."
	refusedLocalSSOMessage  = "You are signed in with a local account. This Jenkins controller does not accept local accounts. Sign in with single sign-on to open it."
	refusedLocalOnlyMessage = "You are signed in with a local account. This Jenkins controller does not accept local accounts. Ask an administrator to check the local accounts setting of the controller."
)

// refusedLayoutCSS is the layout of the refusal page. Its colours come from
// hibernation.ThemeCSS, the dashboard palette.
const refusedLayoutCSS = `*, *::before, *::after { box-sizing: border-box; }
html, body { margin: 0; }
body {
  font-family: var(--sans); font-size: 14px; line-height: 1.5;
  background: var(--bg); color: var(--text);
  -webkit-font-smoothing: antialiased;
  min-height: 100vh; min-height: 100dvh;
  display: grid; place-items: center; padding: 32px 16px;
}
.card {
  width: 100%; max-width: 440px; text-align: center;
  background: var(--surface); border: 1px solid var(--border);
  border-radius: var(--radius); box-shadow: var(--shadow-lg);
  padding: 32px;
}
.mark {
  width: 48px; height: 48px; margin: 0 auto 18px;
  border-radius: 13px; background: var(--accent-soft);
  display: grid; place-items: center;
}
.mark svg { width: 28px; height: 28px; color: var(--accent); display: block; }
h1 { font-size: 20px; font-weight: 700; letter-spacing: -.02em; margin: 0 0 10px; }
p { color: var(--text-2); margin: 0 0 22px; }
.actions { display: flex; flex-wrap: wrap; justify-content: center; gap: 8px; }
a {
  display: inline-flex; align-items: center;
  padding: 8px 14px; border-radius: var(--radius-sm);
  border: 1px solid var(--border-strong); color: var(--text);
  font-size: 13.5px; font-weight: 600; text-decoration: none;
}
a:hover { border-color: var(--text-2); }
a.primary { background: var(--accent-fill); border-color: var(--accent-fill); color: var(--on-accent); }
a.primary:hover { background: var(--accent-fill-hover); border-color: var(--accent-fill-hover); }
a:focus-visible {
  outline: 2px solid transparent; outline-offset: 2px;
  box-shadow: 0 0 0 2px var(--surface), 0 0 0 4px var(--text);
}
@media (max-width: 520px) { .card { padding: 26px 20px; } }`

// refusedTemplate renders the page for a session that the dashboard
// accepts and a Jenkins controller refused. The page takes the dashboard
// palette and follows the theme cookies, as the wake page does. It holds no
// script and loads no other file.
var refusedTemplate = template.Must(template.New("refused").Parse(`<!DOCTYPE html>
<html lang="en"{{if .Theme}} data-theme="{{.Theme}}"{{end}}{{if .Accent}} data-accent="{{.Accent}}"{{end}}><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Jenkins did not accept your session · Varroa</title>
<style>{{.CSS}}</style></head><body><main class="card">
<div class="mark" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7"><path d="M12 2.5 L20.5 7.25 L20.5 16.75 L12 21.5 L3.5 16.75 L3.5 7.25 Z"/><path d="M12 8 L15.5 10 L15.5 14 L12 16 L8.5 14 L8.5 10 Z"/></svg></div>
<h1>Jenkins did not accept your session</h1>
<p>{{.Message}}</p>
<div class="actions">{{if .SSOHref}}<a class="primary" href="{{.SSOHref}}">Sign in with single sign-on</a>{{end}}
<a href="/">Open the dashboard</a></div>
</main></body></html>`))

// refusedData holds the values of the refusal page. An empty SSOHref
// hides the single sign-on link. An empty Theme follows the browser setting.
type refusedData struct {
	Message string
	SSOHref string
	Theme   string
	Accent  string
	CSS     template.CSS
}

// HandleBrowserLogin is the sign-in entry of the Jenkins security realm,
// the VARROA_LOGIN_URL of every controller. The middleware adds the claims
// of a valid session and never answers 401 here. Without a session, OIDC
// mode starts the sign-in through /api/v1/auth/login, so the logout marker
// at that path applies. A session here means that the controller refused a
// session that the dashboard accepts, so the handler shows a page and does
// not redirect: a redirect would loop.
// GET /api/v1/login?state=<Jenkins URL>
func (s *Server) HandleBrowserLogin(w http.ResponseWriter, r *http.Request) {
	target := s.returnTarget(r.URL.Query().Get("state"))
	_, oidc := s.validator()
	if claims := auth.ClaimsFromContext(r.Context()); claims != nil {
		s.writeRefusedPage(w, r, claims, target, oidc)
		return
	}
	if oidc {
		http.Redirect(w, r, "/api/v1/auth/login?return="+url.QueryEscape(target), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

// writeRefusedPage answers 403 with the refusal page. The single sign-on
// link starts a new identity provider sign-in that returns to target. The
// theme cookies of the request set the colour scheme and the accent.
func (s *Server) writeRefusedPage(w http.ResponseWriter, r *http.Request, claims *auth.Claims, target string, oidc bool) {
	local := auth.IsLocalSession(claims)
	pref := hibernation.PreferenceFromRequest(r)
	data := refusedData{
		Message: refusedSessionMessage,
		Theme:   pref.Theme,
		Accent:  pref.Accent,
		CSS:     template.CSS(hibernation.ThemeCSS() + "\n" + refusedLayoutCSS),
	}
	switch {
	case local && oidc:
		data.Message = refusedLocalSSOMessage
	case local:
		data.Message = refusedLocalOnlyMessage
	}
	if oidc {
		data.SSOHref = "/api/v1/auth/login?return=" + url.QueryEscape(target)
	}
	s.deps.Logger.Info("jenkins controller refused a dashboard session", "user", loginLogName(claims), "local", local)
	var buf bytes.Buffer
	if err := refusedTemplate.Execute(&buf, data); err != nil {
		s.deps.Logger.Error("template execution failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.WriteHeader(http.StatusForbidden)
	if _, err := buf.WriteTo(w); err != nil {
		s.deps.Logger.Error("writing response failed", "error", err)
	}
}
