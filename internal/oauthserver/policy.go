package oauthserver

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// bindingCookiePrefix names the binding cookie of a request:
// varroa_oauth_<request id>.
const bindingCookiePrefix = store.BindingCookiePrefix

// bindingCookiePath is the path of the binding cookie. Only the OAuth routes
// read it.
const bindingCookiePath = "/api/v1/oauth"

var errNoTx = errors.New("oauthserver: no request transaction")

// NewPolicy gives the one authentication policy. At authorize it starts a
// consent request; at the callback it accepts only a request in the state
// consuming. loopbackIssuer drops the Secure attribute of the binding cookie,
// and canonical is the one resource of each grant.
func NewPolicy(loopbackIssuer bool, canonical string) goidc.AuthnPolicy {
	p := policy{loopback: loopbackIssuer, canonical: canonical}
	return goidc.NewPolicy("varroa-dashboard",
		func(*http.Request, *goidc.AuthnSession, *goidc.Client) bool { return true },
		p.authenticate)
}

type policy struct {
	loopback  bool
	canonical string
}

func (p policy) authenticate(w http.ResponseWriter, r *http.Request, as *goidc.AuthnSession, _ *goidc.Client) (goidc.Status, error) {
	tx, ok := store.TxFrom(r.Context())
	if !ok {
		return goidc.StatusFailure, errNoTx
	}
	if as.Store == nil {
		as.Store = map[string]any{}
	}
	raw, present := as.Store["varroa"]
	if !present {
		if tx.Route != "authorize" || tx.Snapshot == nil {
			tx.Fault = true
			return goidc.StatusFailure, errors.New("oauthserver: a request without its Varroa part")
		}
		p.start(w, as, tx)
		return goidc.StatusPending, nil
	}
	v, err := store.DecodeVarroa(raw)
	if err != nil {
		tx.Fault = true
		return goidc.StatusFailure, err
	}
	if v.State != "consuming" || v.Decision != "approved" {
		return goidc.StatusFailure, goidc.NewError(goidc.ErrorCodeAccessDenied, "access denied")
	}
	as.Subject = v.Decider.Sub
	as.Username = v.Decider.Owner
	words := strings.Fields(v.Scope)
	if slices.Contains(strings.Fields(as.Scopes), goidc.ScopeOfflineAccess.ID) &&
		slices.Contains(v.Client.GrantTypes, string(goidc.GrantRefreshToken)) &&
		!slices.Contains(words, goidc.ScopeOfflineAccess.ID) {
		words = append(words, goidc.ScopeOfflineAccess.ID)
	}
	as.GrantedScopes = strings.Join(words, " ")
	as.GrantedResources = goidc.Resources{p.canonical}
	return goidc.StatusSuccess, nil
}

// start begins a consent request. It sets the binding cookie before the
// redirect, and keeps only the hash of the cookie value. The library saves
// the session after StatusPending; the wrapper sends the buffered redirect
// only after that save.
func (p policy) start(w http.ResponseWriter, as *goidc.AuthnSession, tx *store.Tx) {
	v := store.VarroaRequest{
		Client: *tx.Snapshot,
		State:  "pending",
		Nonce:  randomToken(),
		Scope:  as.Scopes,
	}
	v.Client.GrantTypes = slices.Clone(tx.Snapshot.GrantTypes)
	scope := strings.Fields(as.Scopes)
	v.Ceiling = "mcp:write"
	if slices.Contains(scope, "mcp:read") && !slices.Contains(scope, "mcp:write") {
		v.Ceiling = "mcp:read"
	}
	binding := randomToken()
	v.BrowserHash = store.BrowserHash(binding)
	http.SetCookie(w, &http.Cookie{
		Name:     bindingCookiePrefix + as.ID,
		Value:    binding,
		Path:     bindingCookiePath,
		HttpOnly: true,
		Secure:   !p.loopback,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	as.Store["varroa"] = v
	w.Header().Set("Location", "/oauth/consent?request="+as.ID)
	w.WriteHeader(http.StatusFound)
}

// randomToken gives 32 random bytes in base64url with no padding: 43
// characters.
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
