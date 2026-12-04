package api

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// Refusal messages. Each one names the cause and the next step.
const (
	refusedSessionMessage   = "You are signed in, but this Jenkins controller did not accept your session. Ask an administrator to check the cookie domain and the issuer of the controller."
	refusedLocalSSOMessage  = "You are signed in with a local account. This Jenkins controller does not accept local accounts. Sign in with single sign-on to open it."
	refusedLocalOnlyMessage = "You are signed in with a local account. This Jenkins controller does not accept local accounts. Ask an administrator to check the local accounts setting of the controller."
)

// refusedTemplate renders the page for a session that the dashboard
// accepts and a Jenkins controller refused. The styling follows callbackTemplate.
var refusedTemplate = template.Must(template.New("refused").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>Jenkins did not accept your session · Varroa</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; background: #1a1a2e; color: #e0e0e0; display: flex; justify-content: center; align-items: center; min-height: 100vh; margin: 0; }
  .card { text-align: center; padding: 2rem; max-width: 420px; }
  h1 { font-size: 1.25rem; font-weight: 500; margin: 0 0 0.75rem; }
  p { font-size: 0.875rem; color: #a0a0a0; margin: 0 0 1.25rem; line-height: 1.5; }
  a { display: inline-block; margin: 0.25rem; padding: 0.5rem 1rem; border-radius: 6px; color: #e0e0e0; text-decoration: none; border: 1px solid rgba(255,255,255,0.2); }
  a.primary { background: #c2612c; border-color: #c2612c; color: #fff; }
  a:focus-visible { outline: 2px solid #fff; outline-offset: 2px; }
</style></head><body><main class="card">
<h1>Jenkins did not accept your session</h1>
<p>{{.Message}}</p>
{{if .SSOHref}}<a class="primary" href="{{.SSOHref}}">Sign in with single sign-on</a>{{end}}
<a href="/">Open the dashboard</a>
</main></body></html>`))

// refusedData holds the values of the refusal page. An empty SSOHref
// hides the single sign-on link.
type refusedData struct {
	Message string
	SSOHref string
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
		s.writeRefusedPage(w, claims, target, oidc)
		return
	}
	if oidc {
		http.Redirect(w, r, "/api/v1/auth/login?return="+url.QueryEscape(target), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

// writeRefusedPage answers 403 with the refusal page. The single sign-on
// link starts a new identity provider sign-in that returns to target.
func (s *Server) writeRefusedPage(w http.ResponseWriter, claims *auth.Claims, target string, oidc bool) {
	local := auth.IsLocalSession(claims)
	data := refusedData{Message: refusedSessionMessage}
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
