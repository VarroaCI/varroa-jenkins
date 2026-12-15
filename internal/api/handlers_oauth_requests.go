package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// oauthRequestsPath is the router path of the consent request routes.
const oauthRequestsPath = "/oauth/requests/"

// oauthCallbackPath starts the next value of a decision: the callback route
// of the OAuth server, one segment below its authorize route.
const oauthCallbackPath = "/api/v1/oauth/authorize/"

// oauthGrantLimit is the most live grants of one owner. The callback counts
// again under the admission mutex of the grants bucket.
const oauthGrantLimit = 50

// oauthDecisionBodyMax is the largest body of an approve or a deny.
const oauthDecisionBodyMax = 4 << 10

// The scopes that an approval names.
const (
	oauthScopeRead  = "mcp:read"
	oauthScopeWrite = "mcp:write"
)

// oauthRequestClient is the client snapshot of a consent request read.
type oauthRequestClient struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Verified     bool   `json:"verified"`
	IDHost       string `json:"idHost"`
	LoopbackOnly bool   `json:"loopbackOnly"`
}

// oauthRequestAnswer is the answer of GET /oauth/requests/{id}.
type oauthRequestAnswer struct {
	ID           string             `json:"id"`
	State        string             `json:"state"`
	ExpiresAt    string             `json:"expiresAt"`
	Nonce        string             `json:"nonce"`
	SignedInAs   string             `json:"signedInAs"`
	Client       oauthRequestClient `json:"client"`
	RedirectURI  string             `json:"redirectUri"`
	RedirectHost string             `json:"redirectHost"`
	Ceiling      string             `json:"ceiling"`
}

// handleOAuthRequestDispatch serves GET /oauth/requests/{id} and
// POST /oauth/requests/{id}/approve and /deny. With OAuth off it answers 404
// before any other step: the authentication middleware then passes each
// path below /api/v1/oauth/ with no credential.
func (s *Server) handleOAuthRequestDispatch(w http.ResponseWriter, r *http.Request) {
	admin := s.deps.OAuthAdmin
	if admin == nil {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, oauthRequestsPath), "/")
	method := http.MethodPost
	switch {
	case id == "":
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	case action == "":
		method = http.MethodGet
	case action != "approve" && action != "deny":
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if action == "" {
		s.handleGetOAuthRequest(w, r, admin, id)
		return
	}
	s.handleDecideOAuthRequest(w, r, admin, id, action == "approve")
}

// handleGetOAuthRequest answers the snapshot and the state of a request.
// The first reader in the bound browser binds the request to its account
// with a write at the read revision. It checks no Origin: a top-level read
// of the dashboard sends none.
func (s *Server) handleGetOAuthRequest(w http.ResponseWriter, r *http.Request, admin OAuthAdmin, id string) {
	ctx := r.Context()
	claims, ok := oauthSessionClaims(r)
	if !ok {
		s.writeJSONError(w, http.StatusForbidden, "a session is required")
		return
	}
	view, rev, err := admin.GetRequest(ctx, id)
	if !s.oauthReadOK(w, err) {
		return
	}
	if !oauthBrowserMatches(r, id, view.Varroa.BrowserHash) {
		oauthRefusal(s, w, http.StatusForbidden, "wrong_browser", "the sign-in request started in another browser")
		return
	}
	owner := oauthOwner(claims)
	expired := !time.Now().Before(view.ExpiresAt)
	if view.Varroa.BoundTo == "" && !expired {
		_, err := admin.BindRequest(ctx, id, owner, rev)
		switch {
		case err == nil:
			view.Varroa.BoundTo = owner
		case errors.Is(err, store.ErrConflict):
			// Another reader bound it first. Read the binding it wrote.
			view, _, err = admin.GetRequest(ctx, id)
			if !s.oauthReadOK(w, err) {
				return
			}
		default:
			s.deps.Logger.Warn("oauth request bind failed", "error", err)
			s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
	}
	if view.Varroa.BoundTo != "" && view.Varroa.BoundTo != owner {
		oauthRefusal(s, w, http.StatusForbidden, "wrong_account", "another account opened the sign-in request")
		return
	}
	state := view.Varroa.State
	if expired {
		state = "expired"
	}
	c := view.Varroa.Client
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, oauthRequestAnswer{
		ID:         id,
		State:      state,
		ExpiresAt:  view.ExpiresAt.UTC().Format(time.RFC3339),
		Nonce:      view.Varroa.Nonce,
		SignedInAs: owner,
		Client: oauthRequestClient{
			ID:           c.ID,
			Name:         c.Name,
			Kind:         c.Kind,
			Verified:     c.Verified,
			IDHost:       c.IDHost,
			LoopbackOnly: c.LoopbackOnly,
		},
		RedirectURI:  c.RedirectURI,
		RedirectHost: oauthRedirectHost(c.RedirectURI),
		Ceiling:      view.Varroa.Ceiling,
	})
}

// handleDecideOAuthRequest writes an approval or a denial at the read
// revision and answers the callback route as next.
func (s *Server) handleDecideOAuthRequest(w http.ResponseWriter, r *http.Request, admin OAuthAdmin, id string, approve bool) {
	ctx := r.Context()
	claims, ok := oauthSessionClaims(r)
	if !ok {
		s.writeJSONError(w, http.StatusForbidden, "a session is required")
		return
	}
	if !s.oauthOriginMatches(r) {
		s.writeJSONError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	var body struct {
		Nonce string `json:"nonce"`
		Scope string `json:"scope"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, oauthDecisionBodyMax))
	if err := dec.Decode(&body); err != nil || body.Nonce == "" || dec.Decode(&json.RawMessage{}) != io.EOF {
		s.writeJSONError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if approve && body.Scope != oauthScopeRead && body.Scope != oauthScopeWrite {
		s.writeJSONError(w, http.StatusBadRequest, "invalid scope")
		return
	}
	view, rev, err := admin.GetRequest(ctx, id)
	if !s.oauthReadOK(w, err) {
		return
	}
	if !oauthBrowserMatches(r, id, view.Varroa.BrowserHash) {
		oauthRefusal(s, w, http.StatusForbidden, "wrong_browser", "the sign-in request started in another browser")
		return
	}
	owner := oauthOwner(claims)
	if view.Varroa.BoundTo != owner {
		oauthRefusal(s, w, http.StatusForbidden, "wrong_account", "another account opened the sign-in request")
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Nonce), []byte(view.Varroa.Nonce)) != 1 {
		s.writeJSONError(w, http.StatusBadRequest, "invalid nonce")
		return
	}
	if approve && body.Scope == oauthScopeWrite && view.Varroa.Ceiling != oauthScopeWrite {
		s.writeJSONError(w, http.StatusBadRequest, "the scope is above the ceiling of the request")
		return
	}
	now := time.Now()
	if !now.Before(view.ExpiresAt) {
		s.writeJSONError(w, http.StatusConflict, "the sign-in request expired")
		return
	}
	if view.Varroa.State != "pending" {
		s.writeJSONError(w, http.StatusConflict, "the sign-in request is not pending")
		return
	}
	d := store.Decision{Decision: "denied", DecidedAt: now, Decider: oauthDecider(claims, owner)}
	if approve {
		d.Decision = "approved"
		d.Scope = body.Scope
		if !s.oauthApprovalOwner(w, r, claims, &d.Decider) {
			return
		}
		if !s.oauthGrantRoom(w, r, admin, owner, d.Decider, now) {
			return
		}
	}
	err = admin.Decide(ctx, id, d, rev)
	if errors.Is(err, store.ErrConflict) {
		s.writeJSONError(w, http.StatusConflict, "the sign-in request changed")
		return
	}
	if err != nil {
		s.deps.Logger.Warn("oauth request decision failed", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"next": oauthCallbackPath + url.PathEscape(id)})
}

// oauthApprovalOwner sets the owner kind and the User object of an
// approval, as API key creation does. An ldap session approves with no User
// object. Each other session needs its User object, and a local account
// session also needs the UID of its login. It writes each refusal and then
// answers false.
func (s *Server) oauthApprovalOwner(w http.ResponseWriter, r *http.Request, claims *auth.Claims, d *store.Decider) bool {
	if s.oauthLDAPSession(r, claims) {
		d.OwnerKind = "ldap"
		return true
	}
	mode := auth.AuthMode(s.deps.IdentityConfig.Mode)
	name := identity.UserResourceName(claims, mode)
	user, err := crdstore.Get[v1alpha1.User](r.Context(), s.deps.Store, name, s.deps.OperatorNamespace)
	if apierrors.IsNotFound(err) {
		oauthRefusal(s, w, http.StatusConflict, "no_user_object", noOwnerMessage)
		return false
	}
	if err != nil {
		s.deps.Logger.Error("oauth approval could not read the User object", "user", name, "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to read the account")
		return false
	}
	if (auth.IsLocalSession(claims) || mode == auth.AuthModeLocal) && claims.UserUID != string(user.UID) {
		oauthRefusal(s, w, http.StatusForbidden, "session_stale", "the session does not match the account; sign in again")
		return false
	}
	d.OwnerKind = "user"
	d.UserRef = user.Name
	d.UserUID = string(user.UID)
	return true
}

// oauthGrantRoom counts the live grants of the approving owner: not revoked,
// before their absolute expiry, and of the same User UID, or of the ldap
// owner kind for an ldap session. At oauthGrantLimit it writes 409
// grant_limit and answers false.
func (s *Server) oauthGrantRoom(w http.ResponseWriter, r *http.Request, admin OAuthAdmin, owner string, d store.Decider, now time.Time) bool {
	grants, err := admin.ListGrantsByOwner(r.Context(), owner)
	if err != nil {
		s.deps.Logger.Warn("oauth approval could not list the grants", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return false
	}
	n := 0
	for _, g := range grants {
		if g.Grant.RevokedAt != 0 || !now.Before(g.AbsoluteExpiresAt) {
			continue
		}
		switch {
		case d.OwnerKind == "ldap" && g.OwnerKind == "ldap":
			n++
		case d.OwnerKind == "user" && g.OwnerKind == "user" && g.UserUID == d.UserUID:
			n++
		}
	}
	if n >= oauthGrantLimit {
		oauthRefusal(s, w, http.StatusConflict, "grant_limit", "the account has 50 connected apps")
		return false
	}
	return true
}

// oauthLDAPSession reports whether the session of r is an ldap session: the
// mode is ldap, and the ldap provider verifies the token of the request with
// the subject of claims. The ldap provider refuses a token that holds the
// claim varroa_uid, so a local session is never an ldap session. The bearer
// header decides before the cookie, as the middleware reads it.
func (s *Server) oauthLDAPSession(r *http.Request, claims *auth.Claims) bool {
	if claims == nil || s.deps.LDAP == nil || auth.AuthMode(s.deps.IdentityConfig.Mode) != auth.AuthModeLDAP {
		return false
	}
	token := auth.RequestToken(r)
	if token == "" || strings.HasPrefix(token, "vk_") {
		return false
	}
	session, err := s.deps.LDAP.Verify(r.Context(), token)
	return err == nil && session.Subject == claims.Subject
}

// oauthOriginMatches reports whether r carries exactly one Origin header and
// it equals the dashboard origin. A missing Origin is refused.
func (s *Server) oauthOriginMatches(r *http.Request) bool {
	want, ok := auth.NormalizeOrigin(s.deps.DashboardURL)
	vals := r.Header.Values("Origin")
	if !ok || len(vals) != 1 {
		return false
	}
	got, ok := auth.OriginHeader(vals[0])
	return ok && got == want
}

// oauthReadOK writes the answer of a failed request read and answers false:
// 404 for a missing request, else 503.
func (s *Server) oauthReadOK(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotFound):
		s.writeJSONError(w, http.StatusNotFound, "not found")
	default:
		s.deps.Logger.Warn("oauth request read failed", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
	return false
}

// oauthRefusal writes an error with its code.
func oauthRefusal(s *Server, w http.ResponseWriter, status int, code, msg string) {
	s.writeJSONErrorStatus(w, status, msg, map[string]any{"code": code})
}

// oauthSessionClaims answers the claims of r when its credential is a
// session. Each other credential kind answers false.
func oauthSessionClaims(r *http.Request) (*auth.Claims, bool) {
	claims := auth.ClaimsFromContext(r.Context())
	cred, ok := auth.CredentialFrom(r.Context())
	if claims == nil || !ok || cred.Kind != auth.CredentialSession {
		return nil, false
	}
	return claims, true
}

// oauthBrowserMatches reports whether r carries the binding cookie of the
// request id and its value hashes to hash.
func oauthBrowserMatches(r *http.Request, id, hash string) bool {
	c, err := r.Cookie(store.BindingCookiePrefix + id)
	return err == nil && store.BrowserMatches(c.Value, hash)
}

// oauthOwner is the owner key of a session: preferred_username, else sub, as
// the API key routes read it.
func oauthOwner(c *auth.Claims) string {
	if c.PreferredUsername != "" {
		return c.PreferredUsername
	}
	return c.Subject
}

// oauthDecider holds the identity of the session that decides. The owner
// kind and the User object come from oauthApprovalOwner.
func oauthDecider(c *auth.Claims, owner string) store.Decider {
	return store.Decider{
		Sub:               c.Subject,
		PreferredUsername: c.PreferredUsername,
		Email:             c.Email,
		Name:              c.Name,
		Owner:             owner,
		Extra:             maps.Clone(c.Extra),
	}
}

// oauthRedirectHost is the place of a redirect URI that the consent page
// names: the host and port of an http or https URI, else the scheme with
// its host, so a custom scheme never reads as a web host.
func oauthRedirectHost(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	switch {
	case scheme == "http" || scheme == "https":
		return host
	case host != "":
		return scheme + "://" + host
	default:
		return scheme + ":"
	}
}
