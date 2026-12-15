package api

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// adminEnv is an OIDC env with local accounts and the authorizer of the admin
// tests. tok-admin is an administrator; tok-alice is not.
func adminEnv(t *testing.T) *oauthEnv {
	t.Helper()
	tokens := maps.Clone(oauthTestTokens)
	tokens["tok-admin"] = *adminClaims
	p := &stubProvider{mode: auth.AuthModeOIDC, verifyFn: func(token string) (*auth.Claims, error) {
		c, ok := tokens[token]
		if !ok {
			return nil, errors.New("unknown token")
		}
		return &c, nil
	}}
	e := newOAuthEnv(t, auth.AuthModeOIDC, p)
	e.deps.Authorizer = adminTestAuthorizer()
	e.deps.IdentityConfig.LocalAccounts = true
	return e
}

func oauthGrantsAdmin(t *testing.T) {
	const carol = "/api/v1/users/carol/oauth/grants"

	// carolGrants holds the grants that the name carol reaches beside OIDC:
	// a user grant of local:carol and an ldap grant of the bare name carol.
	// A user grant of the bare name matches beside OIDC; a revoked grant does not.
	carolGrants := func(e *oauthEnv) []store.GrantRecord {
		local := testGrant("local:carol", "user", "uid-carol", "local:carol", 1)
		revoked := testGrant("local:carol", "user", "uid-carol", "local:carol", 2)
		revoked.Grant.RevokedAt = 1
		ldapGrant := testGrant("carol", "ldap", "", "carol", 3)
		bareUser := testGrant("carol", "user", "uid-x", "carol", 4)
		e.admin.grants["local:carol"] = []store.GrantRecord{local, revoked}
		e.admin.grants["carol"] = []store.GrantRecord{ldapGrant, bareUser}
		return []store.GrantRecord{local, revoked, ldapGrant, bareUser}
	}

	t.Run("a non-admin gets 403", func(t *testing.T) {
		e := adminEnv(t)
		carolGrants(e)
		for _, c := range []oauthCall{
			grantsCall(http.MethodGet, carol, "tok-alice"),
			grantsCall(http.MethodDelete, carol+"/"+testGrant("carol", "ldap", "", "carol", 3).Grant.ID, "tok-alice"),
			grantsCall(http.MethodGet, "/api/v1/oauth/clients", "tok-alice"),
			grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("dcr_x"), "tok-alice"),
		} {
			wantStatus(t, e.do(t, c), http.StatusForbidden, "")
		}
		if len(e.admin.revocations)+len(e.admin.deletedClients) != 0 {
			t.Fatal("a non-admin changed a grant or a client")
		}
	})

	t.Run("the admin lists the grants of the name", func(t *testing.T) {
		e := adminEnv(t)
		g := carolGrants(e)
		w := e.do(t, grantsCall(http.MethodGet, carol, "tok-admin"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); !slices.Equal(ids, []string{g[0].Grant.ID, g[2].Grant.ID, g[3].Grant.ID}) {
			t.Fatalf("ids %v, want the local:carol user grant, the carol ldap grant, and the carol user grant", ids)
		}
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, "/api/v1/users/dave/oauth/grants", "tok-admin")), http.StatusNotFound, "")
	})

	t.Run("the admin revokes a matching grant with the reason admin", func(t *testing.T) {
		e := adminEnv(t)
		g := carolGrants(e)
		for _, i := range []int{0, 2, 3} {
			wantStatus(t, e.do(t, grantsCall(http.MethodDelete, carol+"/"+g[i].Grant.ID, "tok-admin")), http.StatusNoContent, "")
		}
		want := []fakeRevocation{
			{grantKeyOf(g[0]), "admin", ActorFrom(adminClaims)},
			{grantKeyOf(g[2]), "admin", ActorFrom(adminClaims)},
			{grantKeyOf(g[3]), "admin", ActorFrom(adminClaims)},
		}
		if !slices.Equal(e.admin.revocations, want) {
			t.Fatalf("revocations %v, want %v", e.admin.revocations, want)
		}
		// A grant that does not match the name answers 404.
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, "/api/v1/users/dave/oauth/grants/"+g[0].Grant.ID, "tok-admin")), http.StatusNotFound, "")
	})

	t.Run("the admin reaches an ldap grant by the bare name in OIDC mode with no local accounts", func(t *testing.T) {
		e := adminEnv(t)
		e.deps.IdentityConfig.LocalAccounts = false
		g := carolGrants(e)
		w := e.do(t, grantsCall(http.MethodGet, carol, "tok-admin"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); !slices.Equal(ids, []string{g[2].Grant.ID, g[3].Grant.ID}) {
			t.Fatalf("ids %v, want the ldap grant and the user grant of carol", ids)
		}
	})

	t.Run("beside OIDC, the bare name reaches the grant of an IdP user", func(t *testing.T) {
		e := adminEnv(t)
		idp := testGrant("carol", "user", "uid-idp", "carol-idp", 5)
		e.admin.grants["carol"] = []store.GrantRecord{idp}
		w := e.do(t, grantsCall(http.MethodGet, carol, "tok-admin"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); !slices.Equal(ids, []string{idp.Grant.ID}) {
			t.Fatalf("ids %v, want the IdP grant", ids)
		}
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, carol+"/"+idp.Grant.ID, "tok-admin")), http.StatusNoContent, "")
		want := []fakeRevocation{{grantKeyOf(idp), "admin", ActorFrom(adminClaims)}}
		if !slices.Equal(e.admin.revocations, want) {
			t.Fatalf("revocations %v, want %v", e.admin.revocations, want)
		}
	})

	t.Run("beside OIDC, one name lists a local account and an IdP user", func(t *testing.T) {
		e := adminEnv(t)
		local := testGrant("local:carol", "user", "uid-carol", "local:carol", 1)
		idp := testGrant("carol", "user", "uid-idp", "carol-idp", 5)
		e.admin.grants["local:carol"] = []store.GrantRecord{local}
		e.admin.grants["carol"] = []store.GrantRecord{idp}
		w := e.do(t, grantsCall(http.MethodGet, carol, "tok-admin"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); !slices.Equal(ids, []string{local.Grant.ID, idp.Grant.ID}) {
			t.Fatalf("ids %v, want the local and the IdP grants", ids)
		}
	})

	t.Run("a fifth revocation conflict answers 503", func(t *testing.T) {
		e := adminEnv(t)
		g := carolGrants(e)
		e.admin.revokeErr = store.ErrRevokeConflict
		w := e.do(t, grantsCall(http.MethodDelete, carol+"/"+g[0].Grant.ID, "tok-admin"))
		wantStatus(t, w, http.StatusServiceUnavailable, "")
		if w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("answer %q %s", w.Header().Get("Content-Type"), w.Body.String())
		}
	})

	t.Run("the client list", func(t *testing.T) {
		e := adminEnv(t)
		created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e.admin.clients = []OAuthClientView{
			{Key: store.Hash32("dcr_a"), ID: "dcr_a", Name: "A", Kind: "dynamic", State: "active", CreatedAt: created, LastUsedAt: created, GrantCount: 2},
			{Key: store.Hash32("static1"), ID: "static1", Name: "Static", Kind: "static", State: "static"},
		}
		w := e.do(t, grantsCall(http.MethodGet, "/api/v1/oauth/clients", "tok-admin"))
		wantStatus(t, w, http.StatusOK, "")
		var body struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Items) != 2 {
			t.Fatalf("body %s", w.Body.String())
		}
		if a := body.Items[0]; a["key"] != store.Hash32("dcr_a") || a["state"] != "active" || a["grantCount"] != float64(2) || a["createdAt"] != "2026-12-01T10:00:00Z" {
			t.Fatalf("dynamic item %v", a)
		}
		if _, ok := body.Items[1]["createdAt"]; ok {
			t.Fatalf("a static item holds createdAt: %v", body.Items[1])
		}
		e.admin.clientErr = errors.New("scan failed")
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, "/api/v1/oauth/clients", "tok-admin")), http.StatusServiceUnavailable, "")
	})

	t.Run("the client delete", func(t *testing.T) {
		e := adminEnv(t)
		e.admin.clients = []OAuthClientView{
			{Key: store.Hash32("dcr_a"), ID: "dcr_a", Kind: "dynamic", State: "active"},
			{Key: store.Hash32("static1"), ID: "static1", Kind: "static", State: "static"},
		}
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("dcr_a"), "tok-admin")), http.StatusNoContent, "")
		if want := []fakeRevocation{{store.Hash32("dcr_a"), "client-deleted", ActorFrom(adminClaims)}}; !slices.Equal(e.admin.deletedClients, want) {
			t.Fatalf("deleted %v, want %v", e.admin.deletedClients, want)
		}
		w := e.do(t, grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("static1"), "tok-admin"))
		wantStatus(t, w, http.StatusConflict, "static_client")
		if !strings.Contains(w.Body.String(), `"error":"remove the client from auth.mcp.oauth.staticClients"`) {
			t.Fatalf("body %s", w.Body.String())
		}
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("dcr_none"), "tok-admin")), http.StatusNotFound, "")
		e.admin.clientErr = store.ErrRevokeConflict
		w = e.do(t, grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("dcr_a"), "tok-admin"))
		wantStatus(t, w, http.StatusServiceUnavailable, "")
		if strings.TrimSpace(w.Body.String()) != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("body %s", w.Body.String())
		}
	})

	t.Run("oauth off answers 404 before the admin check", func(t *testing.T) {
		e := adminEnv(t)
		e.deps.OAuthAdmin = nil
		for _, c := range []oauthCall{
			grantsCall(http.MethodGet, carol, "tok-alice"),
			grantsCall(http.MethodGet, "/api/v1/oauth/clients", "tok-alice"),
			grantsCall(http.MethodDelete, "/api/v1/oauth/clients/"+store.Hash32("dcr_a"), "tok-alice"),
		} {
			wantStatus(t, e.do(t, c), http.StatusNotFound, "")
		}
	})
}
