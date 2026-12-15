package oauthserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/mcp"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/redirect"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// The OAuth routes. The callback is one more segment below pathAuthorize.
const (
	pathAuthorize = "/api/v1/oauth/authorize"
	pathToken     = "/api/v1/oauth/token"
	pathRevoke    = "/api/v1/oauth/revoke"
	pathRegister  = "/api/v1/oauth/register"
)

// maxAuthorizeQuery is the longest authorize query, in bytes.
const maxAuthorizeQuery = 4096

// route is one OAuth route of the wrapper. name is the first route kind of
// the Tx. A protocol route (token, register, revoke) has the Origin rule,
// the preflight, and the CORS headers; a browser route (authorize, callback)
// has none.
type route struct {
	name     string
	method   string
	protocol bool
}

// txHandler serves one OAuth route with the Tx of the request.
type txHandler func(w http.ResponseWriter, r *http.Request, tx *store.Tx)

// Register mounts the OAuth routes on mux. The BFF calls it only when OAuth
// is effective; with OAuth off nothing is mounted and each path answers 404.
// No path reaches another library route.
func (s *Server) Register(mux *http.ServeMux) {
	mux.Handle(pathAuthorize, s.wrap(route{name: "authorize", method: http.MethodGet}, s.authorize))
	mux.Handle(pathAuthorize+"/{callback}", s.wrap(route{name: "callback", method: http.MethodGet}, s.callback))
	mux.Handle(pathToken, s.wrap(route{name: "token", method: http.MethodPost, protocol: true}, s.token))
	mux.Handle(pathRevoke, s.wrap(route{name: "revoke", method: http.MethodPost, protocol: true}, s.revoke))
	mux.Handle(pathRegister, s.wrap(route{name: "register", method: http.MethodPost, protocol: true}, s.register))
}

// token parses the form and sends each grant type to its handler. The
// handler sets the route kind of the Tx before the library runs.
func (s *Server) token(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		tx.Route = "code"
		s.codeCommit(w, r, tx)
	case "refresh_token":
		tx.Route = "refresh"
		s.refreshGate(w, r, tx)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

// register serves dynamic client registration. The wrapper answers 404
// while s.registrar is nil, so this handler runs only with a registrar.
func (s *Server) register(w http.ResponseWriter, r *http.Request, _ *store.Tx) {
	s.registrar.ServeHTTP(w, r)
}

// oauthError writes the OAuth error form of RFC 6749 section 5.2 with no
// error_description: the headers first, then the status, then the body.
func oauthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, `{"error":"`+code+`"}`, true)
}

// canonicalForm replaces each accepted form of the canonical resource in
// the form values with the canonical value, because the library compares
// the exact string. Each other value stays, and the library answers
// invalid_target for it.
func canonicalForm(form url.Values, canonical string) {
	for i, v := range form["resource"] {
		if cv, ok := CanonicalResource(v, canonical); ok {
			form["resource"][i] = cv
		}
	}
}

// wrap applies the checks of each OAuth route before the handler: for a
// protocol route the Origin rule and the preflight, then the exact method.
// Another method makes, reads, and uses no request. The handler gets a new
// Tx in the request context.
func (s *Server) wrap(rt route, h txHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rt.protocol {
			origin, ok := mcp.CheckOrigin(r, s.allowed)
			if !ok {
				writeJSON(w, http.StatusForbidden, `{"error":"origin not allowed"}`, true)
				return
			}
			if r.Method == http.MethodOptions {
				if origin != "" && mcp.ValidPreflight(r) {
					mcp.WritePreflight(w, origin)
					return
				}
				methodNotAllowed(w, rt)
				return
			}
			if origin != "" {
				mcp.SetCORS(w.Header(), origin)
			}
		}
		if r.Method != rt.method {
			methodNotAllowed(w, rt)
			return
		}
		if rt.name == "register" && s.registrar == nil {
			writeJSON(w, http.StatusNotFound, `{"error":"not found"}`, true)
			return
		}
		tx := &store.Tx{Route: rt.name}
		h(w, r.WithContext(store.ContextWithTx(r.Context(), tx)), tx)
	})
}

func methodNotAllowed(w http.ResponseWriter, rt route) {
	w.Header().Set("Allow", rt.method)
	writeJSON(w, http.StatusMethodNotAllowed, `{"error":"method not allowed"}`, rt.protocol)
}

// writeJSON writes an answer of the wrapper: the headers first, then the
// status, then the body.
func writeJSON(w http.ResponseWriter, status int, body string, noStore bool) {
	w.Header().Set("Content-Type", "application/json")
	if noStore {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// authorize checks the request before the library starts a flow. A failed
// check redirects to the error page and creates no request.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	ctx := r.Context()
	if len(r.URL.RawQuery) > maxAuthorizeQuery {
		errorPage(w, "invalid_request")
		return
	}
	if !s.authorizeWindow.allow() {
		errorPage(w, "temporarily_unavailable")
		return
	}
	if full, err := s.st.RequestShareFull(ctx); err != nil || full {
		errorPage(w, "temporarily_unavailable")
		return
	}
	q := r.URL.Query()
	if modes, ok := q["response_mode"]; ok && (len(modes) != 1 || modes[0] != "query") {
		errorPage(w, "invalid_request")
		return
	}
	info, err := s.lookup.lookup(ctx, q.Get("client_id"))
	if err != nil {
		errorPage(w, lookupCode(err))
		return
	}
	uri, ok := redirect.Match(q.Get("redirect_uri"), info.RedirectURIs)
	if !ok {
		errorPage(w, "invalid_redirect_uri")
		return
	}
	tx.Snapshot = &store.Snapshot{
		ID:           info.ID,
		Name:         info.Name,
		Kind:         info.Kind,
		Verified:     info.Verified,
		IDHost:       info.IDHost,
		RedirectURI:  uri,
		GrantTypes:   slices.Clone(info.GrantTypes),
		LoopbackOnly: loopbackOnly(info.RedirectURIs),
	}
	tx.RedirectURI = uri
	if res, ok := q["resource"]; ok {
		for i, v := range res {
			if cv, ok := CanonicalResource(v, s.canonical); ok {
				res[i] = cv
			}
		}
		r.URL.RawQuery = q.Encode()
	}
	buf := newBufferedWriter()
	s.handler.ServeHTTP(buf, r)
	if tx.Fault {
		errorPage(w, "temporarily_unavailable")
		return
	}
	buf.copyTo(w)
}

// loopbackOnly reports whether each registered redirect URI is http on a
// loopback host. The consent warning reads the registered list, not the
// matched URI.
func loopbackOnly(uris []string) bool {
	if len(uris) == 0 {
		return false
	}
	for _, u := range uris {
		if !redirect.Loopback(u) {
			return false
		}
	}
	return true
}

// callback checks the request before the library runs, and writes the
// consuming state at the read revision. Only the winner of that write runs
// the library. A failed check changes nothing and keeps the binding cookie,
// so the right account can still finish.
func (s *Server) callback(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	ctx := r.Context()
	id := r.PathValue("callback")
	if !requestIDPattern.MatchString(id) {
		errorPage(w, "request_expired")
		return
	}
	view, raw, rev, err := s.st.ReadRequest(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		errorPage(w, "request_expired")
		return
	}
	if err != nil {
		errorPage(w, "temporarily_unavailable")
		return
	}
	if !time.Now().Before(view.ExpiresAt) {
		errorPage(w, "request_expired")
		return
	}
	cookie, err := r.Cookie(bindingCookiePrefix + id)
	if err != nil || !store.BrowserMatches(cookie.Value, view.Varroa.BrowserHash) {
		errorPage(w, "wrong_browser")
		return
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		errorPage(w, "temporarily_unavailable")
		return
	}
	v := view.Varroa
	switch {
	case v.State == "pending":
		w.Header().Set("Location", "/oauth/consent?request="+url.QueryEscape(id))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusFound)
		return
	case v.State == "consuming", as.Status == goidc.StatusSuccess, as.Status == goidc.StatusFailure,
		v.State != "approved" && v.State != "denied":
		errorPage(w, "request_used")
		return
	}
	claims := auth.ClaimsFromContext(ctx)
	cred, _ := auth.CredentialFrom(ctx)
	if claims == nil || cred.Kind != auth.CredentialSession ||
		sessionOwner(claims) != v.Decider.Owner || claims.Subject != v.Decider.Sub {
		errorPage(w, "wrong_account")
		return
	}
	v.State = "consuming"
	if as.Store == nil {
		as.Store = map[string]any{}
	}
	as.Store["varroa"] = v
	next, err := json.Marshal(&as)
	if err != nil {
		errorPage(w, "temporarily_unavailable")
		return
	}
	newRev, err := s.st.UpdateRequest(ctx, id, next, rev)
	if errors.Is(err, store.ErrConflict) {
		errorPage(w, "request_used")
		return
	}
	if err != nil {
		errorPage(w, "temporarily_unavailable")
		return
	}
	view.Varroa = v
	snap := v.Client
	snap.GrantTypes = slices.Clone(v.Client.GrantTypes)
	decider := v.Decider
	tx.Request = &view
	tx.Snapshot = &snap
	tx.RedirectURI = snap.RedirectURI
	tx.Decider = &decider
	tx.Revisions = map[string]uint64{"req." + id: newRev}
	s.afterCallback(w, r, tx, id)
}

// sessionOwner is the owner key of a session: preferred_username, else sub.
func sessionOwner(c *auth.Claims) string {
	if c.PreferredUsername != "" {
		return c.PreferredUsername
	}
	return c.Subject
}

// afterCallback runs the library and decides the answer. The binding cookie
// expires on each answer. A refusal or a store fault releases no code. An
// approval checks the owner of the new grant, read from the API server, and
// revokes the grant when the owner fails, so the code never leaves the BFF.
func (s *Server) afterCallback(w http.ResponseWriter, r *http.Request, tx *store.Tx, id string) {
	ctx := r.Context()
	buf := newBufferedWriter()
	func() {
		defer func() {
			if tx.Release != nil {
				tx.Release()
			}
		}()
		s.handler.ServeHTTP(buf, r)
	}()
	// MaxAge -1 writes "Max-Age=0". MaxAge 0 writes no attribute.
	http.SetCookie(w, &http.Cookie{
		Name:     bindingCookiePrefix + id,
		Value:    "",
		Path:     bindingCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !s.loopback,
		SameSite: http.SameSiteLaxMode,
	})
	switch {
	case tx.Refusal != "":
		errorPage(w, tx.Refusal)
		return
	case tx.Fault:
		errorPage(w, "temporarily_unavailable")
		return
	case tx.GrantKey == "":
		buf.copyTo(w)
		return
	}
	rec, _, err := s.st.ReadGrant(ctx, tx.GrantKey)
	if err != nil {
		errorPage(w, "temporarily_unavailable")
		return
	}
	_, err = ownerCheck(ctx, s.users, s.ns, rec)
	if err == nil {
		buf.copyTo(w)
		return
	}
	if rerr := s.st.Revoke(ctx, tx.GrantKey, "user-deleted", ""); rerr != nil {
		s.log.Error("oauth callback could not revoke a grant", "grant", rec.Grant.ID, "error", rerr)
	}
	if errors.Is(err, store.ErrOwnerGone) {
		errorPage(w, "account_removed")
		return
	}
	errorPage(w, "temporarily_unavailable")
}

// bufferedWriter holds the answer of the library until the wrapper decides.
type bufferedWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedWriter() *bufferedWriter {
	return &bufferedWriter{header: http.Header{}}
}

func (b *bufferedWriter) Header() http.Header { return b.header }

func (b *bufferedWriter) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// copyTo sends the buffered answer: the headers first, then the status, then
// the body. A redirect goes with no body and no Content-Type, so no answer
// below /api/v1 is HTML.
func (b *bufferedWriter) copyTo(w http.ResponseWriter) {
	status := b.status
	if status == 0 {
		status = http.StatusOK
	}
	isRedirect := status >= 300 && status < 400
	for k, vs := range b.header {
		if isRedirect && k == "Content-Type" {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	if !isRedirect {
		_, _ = w.Write(b.body.Bytes())
	}
}
