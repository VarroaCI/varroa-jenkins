package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// The router paths of the OAuth grant and client routes.
const (
	myOAuthGrantsPath  = "/me/oauth/grants"
	oauthClientsPath   = "/oauth/clients"
	staticClientRemove = "remove the client from auth.mcp.oauth.staticClients"
)

// oauthGrantAnswer is one grant of a grant list. It holds no token and no
// token hash.
type oauthGrantAnswer struct {
	ID         string     `json:"id"`
	OwnerKind  string     `json:"ownerKind"`
	ClientID   string     `json:"clientId"`
	ClientName string     `json:"clientName"`
	ClientKind string     `json:"clientKind"`
	Verified   bool       `json:"verified"`
	Scope      string     `json:"scope"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	ExpiresAt  time.Time  `json:"expiresAt"`
}

// oauthClientAnswer is one client of the client list.
type oauthClientAnswer struct {
	Key        string     `json:"key"`
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	State      string     `json:"state"`
	CreatedAt  *time.Time `json:"createdAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	GrantCount int        `json:"grantCount"`
}

// optionalTime gives nil for the zero time.
func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// oauthGrantLive reports whether a grant is neither revoked nor past its
// absolute expiry at now. The lists show only live grants, as ListClients counts them.
func oauthGrantLive(g store.GrantRecord, now time.Time) bool {
	return g.Grant.RevokedAt == 0 && now.Before(g.AbsoluteExpiresAt)
}

func grantAnswer(r store.GrantRecord) oauthGrantAnswer {
	return oauthGrantAnswer{
		ID:         r.Grant.ID,
		OwnerKind:  r.OwnerKind,
		ClientID:   r.Grant.ClientID,
		ClientName: r.Client.Name,
		ClientKind: r.Client.Kind,
		Verified:   r.Client.Verified,
		Scope:      r.Grant.Scopes,
		CreatedAt:  r.CreatedAt,
		LastUsedAt: optionalTime(r.LastUsedAt),
		ExpiresAt:  r.AbsoluteExpiresAt,
	}
}

// writeRevokeError answers a failed revocation: 404 for a missing grant or
// client, 503 for each other error. A fifth lost write leaves the grant
// unchanged, and the caller repeats the request.
func (s *Server) writeRevokeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.writeJSONError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrRevokeConflict):
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	default:
		s.deps.Logger.Warn("oauth revocation failed", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

// handleMyOAuthGrants serves GET /me/oauth/grants and DELETE
// /me/oauth/grants/{id}: the grants of the caller. With OAuth off each route
// answers 404 before any other step.
func (s *Server) handleMyOAuthGrants(w http.ResponseWriter, r *http.Request) {
	admin := s.deps.OAuthAdmin
	if admin == nil {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	id, item := strings.CutPrefix(r.URL.Path, myOAuthGrantsPath+"/")
	method := http.MethodGet
	if item {
		method = http.MethodDelete
		if id == "" || strings.Contains(id, "/") {
			s.writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	cred, _ := auth.CredentialFrom(r.Context())
	if claims == nil || (cred.Kind != auth.CredentialSession && cred.Kind != auth.CredentialAPIKey) {
		s.writeJSONError(w, http.StatusForbidden, "a session or an API key is required")
		return
	}
	grants, ok := s.ownOAuthGrants(w, r, admin, claims)
	if !ok {
		return
	}
	if !item {
		items := make([]oauthGrantAnswer, 0, len(grants))
		for _, g := range grants {
			items = append(items, grantAnswer(g))
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	for _, g := range grants {
		if g.Grant.ID != id {
			continue
		}
		key, _ := store.GrantKey(id)
		if err := admin.RevokeGrant(r.Context(), key, "user", ActorFrom(claims)); err != nil {
			s.writeRevokeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.writeJSONError(w, http.StatusNotFound, "not found")
}

// ownOAuthGrants answers the live grants that the caller owns, or writes the
// error and answers false. The owner key is preferred_username, else sub.
// A grant of the user kind belongs to a caller that is not an ldap caller
// and whose present User object carries the UID of the grant. A grant of the
// ldap kind belongs to an ldap caller with the subject of the grant. An ldap
// caller is an ldap session or an ldap API key. A caller whose claims carry a
// User UID owns a user grant only when the present User object carries that UID.
func (s *Server) ownOAuthGrants(w http.ResponseWriter, r *http.Request, admin OAuthAdmin, claims *auth.Claims) ([]store.GrantRecord, bool) {
	ctx := r.Context()
	owner := oauthOwner(claims)
	ldapCaller, err := s.oauthLDAPCaller(r, claims)
	if err != nil {
		s.deps.Logger.Warn("oauth grant list could not check the key", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return nil, false
	}
	all, err := admin.ListGrantsByOwner(ctx, owner)
	if err != nil {
		s.deps.Logger.Warn("oauth grant list failed", "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return nil, false
	}
	var uid string
	uidRead := false
	out := make([]store.GrantRecord, 0, len(all))
	for _, g := range all {
		if g.Owner != owner || !oauthGrantLive(g, time.Now()) {
			continue
		}
		switch g.OwnerKind {
		case "ldap":
			if ldapCaller && g.Identity.Sub == claims.Subject {
				out = append(out, g)
			}
		case "user":
			if ldapCaller {
				continue
			}
			if !uidRead {
				uidRead = true
				name := identity.UserResourceName(claims, auth.AuthMode(s.deps.IdentityConfig.Mode))
				user, err := crdstore.Get[v1alpha1.User](ctx, s.deps.Store, name, s.deps.OperatorNamespace)
				switch {
				case apierrors.IsNotFound(err):
				case err != nil:
					s.deps.Logger.Warn("oauth grant list could not read the User object", "user", name, "error", err)
					s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
					return nil, false
				default:
					uid = string(user.UID)
					if claims.UserUID != "" && claims.UserUID != uid {
						uid = ""
					}
				}
			}
			if uid != "" && g.UserUID == uid {
				out = append(out, g)
			}
		}
	}
	return out, true
}

// oauthLDAPCaller reports whether the caller is an ldap caller: an ldap
// session (oauthLDAPSession), or an ldap API key whose stored subject is the
// subject of claims. A key check that fails answers its error.
func (s *Server) oauthLDAPCaller(r *http.Request, claims *auth.Claims) (bool, error) {
	token := auth.RequestToken(r)
	if !strings.HasPrefix(token, "vk_") {
		return s.oauthLDAPSession(r, claims), nil
	}
	if s.deps.KeyVerifier == nil {
		return false, nil
	}
	id, isLDAP, err := s.deps.KeyVerifier.LDAPKeyClaims(r.Context(), token)
	if err != nil {
		return false, err
	}
	return isLDAP && id.Subject == claims.Subject, nil
}

// handleUserOAuthGrants serves GET /users/{name}/oauth/grants and DELETE
// /users/{name}/oauth/grants/{id} for an administrator. A grant of a User
// object matches when its stored owner is adminKeyOwner(name) or the bare
// name. An ldap grant matches when its stored owner is the bare name. Beside
// OIDC, the bare name is the owner key of an IdP user, so one name can select
// a local account and an IdP user. The route answers 404 unless a grant matches.
func (s *Server) handleUserOAuthGrants(w http.ResponseWriter, r *http.Request, name string, rest []string) {
	admin := s.deps.OAuthAdmin
	if admin == nil {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || claims == nil || !s.deps.Authorizer.IsAdmin(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	method := http.MethodGet
	id := ""
	switch len(rest) {
	case 0:
	case 1:
		method, id = http.MethodDelete, rest[0]
	default:
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if name == "" || (method == http.MethodDelete && id == "") {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	userOwner := s.adminKeyOwner(name)
	owners := []string{userOwner}
	if name != userOwner {
		owners = append(owners, name)
	}
	var matched []store.GrantRecord
	for _, owner := range owners {
		grants, err := admin.ListGrantsByOwner(r.Context(), owner)
		if err != nil {
			s.deps.Logger.Warn("oauth grant list failed", "error", err)
			s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		for _, g := range grants {
			matches := (g.OwnerKind == "user" && (g.Owner == userOwner || g.Owner == name)) || (g.OwnerKind == "ldap" && g.Owner == name)
			if matches && !containsGrant(matched, g.Grant.ID) {
				matched = append(matched, g)
			}
		}
	}
	if method == http.MethodGet {
		items := make([]oauthGrantAnswer, 0, len(matched))
		for _, g := range matched {
			if oauthGrantLive(g, time.Now()) {
				items = append(items, grantAnswer(g))
			}
		}
		if len(items) == 0 {
			s.writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	if !containsGrant(matched, id) {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	key, _ := store.GrantKey(id)
	if err := admin.RevokeGrant(r.Context(), key, "admin", ActorFrom(claims)); err != nil {
		s.writeRevokeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func containsGrant(grants []store.GrantRecord, id string) bool {
	for _, g := range grants {
		if g.Grant.ID == id {
			return true
		}
	}
	return false
}

// handleOAuthClients serves GET /oauth/clients and DELETE
// /oauth/clients/{key} for an administrator. With OAuth off each route
// answers 404 before any other step.
func (s *Server) handleOAuthClients(w http.ResponseWriter, r *http.Request) {
	admin := s.deps.OAuthAdmin
	if admin == nil {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	key, item := strings.CutPrefix(r.URL.Path, oauthClientsPath+"/")
	method := http.MethodGet
	if item {
		method = http.MethodDelete
		if key == "" || strings.Contains(key, "/") {
			s.writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || claims == nil || !s.deps.Authorizer.IsAdmin(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if !item {
		clients, err := admin.ListClients(r.Context())
		if err != nil {
			s.deps.Logger.Warn("oauth client list failed", "error", err)
			s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		items := make([]oauthClientAnswer, 0, len(clients))
		for _, c := range clients {
			items = append(items, oauthClientAnswer{
				Key: c.Key, ID: c.ID, Name: c.Name, Kind: c.Kind, State: c.State,
				CreatedAt: optionalTime(c.CreatedAt), LastUsedAt: optionalTime(c.LastUsedAt), GrantCount: c.GrantCount,
			})
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	err := admin.DeleteClient(r.Context(), key, ActorFrom(claims))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrStaticClient):
		oauthRefusal(s, w, http.StatusConflict, "static_client", staticClientRemove)
	default:
		s.writeRevokeError(w, err)
	}
}
