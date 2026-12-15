package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// decideCall posts an approve (scope set) or a deny (scope empty) of
// oauthTestID with the dashboard Origin and the binding cookie.
func decideCall(bearer, nonce, scope string) oauthCall {
	c := oauthCall{
		method:  http.MethodPost,
		bearer:  bearer,
		binding: oauthTestBinding,
		origins: []string{oauthTestDash},
	}
	if scope == "" {
		c.path = "/api/v1/oauth/requests/" + oauthTestID + "/deny"
		c.body = `{"nonce":"` + nonce + `"}`
	} else {
		c.path = "/api/v1/oauth/requests/" + oauthTestID + "/approve"
		c.body = `{"nonce":"` + nonce + `","scope":"` + scope + `"}`
	}
	return c
}

// boundRequest is pendingRequest after a read of owner.
func boundRequest(owner string) store.RequestView {
	v := pendingRequest()
	v.Varroa.BoundTo = owner
	return v
}

// aliceUser is the name of the User object of the OIDC session tok-alice.
func aliceUser() string {
	c := oauthTestTokens["tok-alice"]
	return identity.UserResourceName(&c, auth.AuthModeOIDC)
}

// oidcEnv is an OIDC env with the User object of alice and a request that
// alice read.
func oidcEnv(t *testing.T) *oauthEnv {
	t.Helper()
	e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
	e.addUser(aliceUser(), "uid-alice")
	e.admin.put(boundRequest("alice"))
	return e
}

func wantNext(t *testing.T, body []byte) {
	t.Helper()
	var a struct {
		Next string `json:"next"`
	}
	if err := json.Unmarshal(body, &a); err != nil || a.Next != "/api/v1/oauth/authorize/"+oauthTestID {
		t.Fatalf("next = %q (%v), want the callback route", a.Next, err)
	}
}

// liveGrant is a live grant of the user kind with the UID uid.
func liveGrant(uid string) store.GrantRecord {
	return store.GrantRecord{OwnerKind: "user", UserUID: uid, AbsoluteExpiresAt: time.Now().Add(time.Hour)}
}

func oauthRequestDecide(t *testing.T) {
	t.Run("approve stores the decision and the User object", func(t *testing.T) {
		e := oidcEnv(t)
		w := e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read"))
		wantStatus(t, w, http.StatusOK, "")
		wantNext(t, w.Body.Bytes())
		v := e.admin.request(oauthTestID).Varroa
		if v.State != "approved" || v.Decision != "approved" || v.Scope != "mcp:read" || v.DecidedAt.IsZero() {
			t.Fatalf("stored = %+v", v)
		}
		want := store.Decider{
			Sub: "alice-sub", PreferredUsername: "alice", Email: "alice@example.com", Name: "Alice",
			Owner: "alice", OwnerKind: "user", UserRef: aliceUser(), UserUID: "uid-alice",
		}
		if v.Decider.Sub != want.Sub || v.Decider.Owner != want.Owner || v.Decider.OwnerKind != want.OwnerKind ||
			v.Decider.UserRef != want.UserRef || v.Decider.UserUID != want.UserUID ||
			v.Decider.Email != want.Email || v.Decider.Name != want.Name || v.Decider.PreferredUsername != want.PreferredUsername {
			t.Fatalf("decider = %+v, want %+v", v.Decider, want)
		}
	})

	t.Run("deny stores the decider with no User object", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(boundRequest("alice"))
		w := e.do(t, decideCall("tok-alice", "nonce-1", ""))
		wantStatus(t, w, http.StatusOK, "")
		wantNext(t, w.Body.Bytes())
		v := e.admin.request(oauthTestID).Varroa
		if v.State != "denied" || v.Decision != "denied" || v.Scope != "" {
			t.Fatalf("stored = %+v", v)
		}
		if v.Decider.Owner != "alice" || v.Decider.Sub != "alice-sub" || v.Decider.UserUID != "" {
			t.Fatalf("decider = %+v", v.Decider)
		}
	})

	t.Run("origin", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			origins []string
			status  int
		}{
			{"missing", nil, http.StatusForbidden},
			{"two headers", []string{oauthTestDash, oauthTestDash}, http.StatusForbidden},
			{"sibling host", []string{"https://sibling.example.com"}, http.StatusForbidden},
			{"another port", []string{"https://dash.example.com:8443"}, http.StatusForbidden},
			{"a path", []string{oauthTestDash + "/"}, http.StatusForbidden},
			{"null", []string{"null"}, http.StatusForbidden},
			{"the case of the host", []string{"https://DASH.Example.com"}, http.StatusOK},
		} {
			t.Run(c.name, func(t *testing.T) {
				e := oidcEnv(t)
				call := decideCall("tok-alice", "nonce-1", "mcp:read")
				call.origins = c.origins
				wantStatus(t, e.do(t, call), c.status, "")
				if c.status != http.StatusOK && e.admin.request(oauthTestID).Varroa.State != "pending" {
					t.Fatal("a refused approval changed the request")
				}
			})
		}
	})

	t.Run("body and nonce", func(t *testing.T) {
		for name, c := range map[string]oauthCall{
			"wrong nonce":         decideCall("tok-alice", "nonce-2", "mcp:read"),
			"empty nonce":         decideCall("tok-alice", "", "mcp:read"),
			"unknown scope":       decideCall("tok-alice", "nonce-1", "mcp:admin"),
			"wrong nonce on deny": decideCall("tok-alice", "nonce-2", ""),
			"not JSON": func() oauthCall {
				c := decideCall("tok-alice", "nonce-1", "mcp:read")
				c.body = "{"
				return c
			}(),
		} {
			t.Run(name, func(t *testing.T) {
				e := oidcEnv(t)
				wantStatus(t, e.do(t, c), http.StatusBadRequest, "")
				if e.admin.decisions != 0 {
					t.Fatal("a refused body wrote a decision")
				}
			})
		}
	})

	t.Run("a write above a read ceiling", func(t *testing.T) {
		e := oidcEnv(t)
		v := boundRequest("alice")
		v.Varroa.Ceiling = "mcp:read"
		e.admin.put(v)
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:write")), http.StatusBadRequest, "")
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusOK, "")
	})

	t.Run("a key credential", func(t *testing.T) {
		e := oidcEnv(t)
		wantStatus(t, e.do(t, decideCall(oauthTestKey, "nonce-1", "mcp:read")), http.StatusForbidden, "")
		wantStatus(t, e.do(t, decideCall(oauthTestKey, "nonce-1", "")), http.StatusForbidden, "")
	})

	t.Run("browser and account", func(t *testing.T) {
		e := oidcEnv(t)
		c := decideCall("tok-alice", "nonce-1", "mcp:read")
		c.binding = "binding-of-another-browser"
		wantStatus(t, e.do(t, c), http.StatusForbidden, "wrong_browser")
		wantStatus(t, e.do(t, decideCall("tok-bob", "nonce-1", "mcp:read")), http.StatusForbidden, "wrong_account")
		wantStatus(t, e.do(t, decideCall("tok-bob", "nonce-1", "")), http.StatusForbidden, "wrong_account")

		unbound := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		unbound.addUser(aliceUser(), "uid-alice")
		unbound.admin.put(pendingRequest())
		wantStatus(t, unbound.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusForbidden, "wrong_account")
	})

	t.Run("the cookie of the authorize answer passes", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.addUser(aliceUser(), "uid-alice")
		e.admin.put(pendingRequest())
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusOK, "")
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:write")), http.StatusOK, "")
		e.admin.put(boundRequest("alice"))
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "")), http.StatusOK, "")
	})

	t.Run("no User object", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(boundRequest("alice"))
		w := e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read"))
		wantStatus(t, w, http.StatusConflict, "no_user_object")
		var body map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["error"] != "the account has no User object; sign in again" {
			t.Fatalf("error = %q", body["error"])
		}
		local := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		local.admin.put(boundRequest("local:carol"))
		wantStatus(t, local.do(t, decideCall("tok-carol", "nonce-1", "mcp:read")), http.StatusConflict, "no_user_object")
		if e.admin.decisions+local.admin.decisions != 0 {
			t.Fatal("a refused approval wrote a decision")
		}
	})

	t.Run("a User read fault answers 500", func(t *testing.T) {
		e := oidcEnv(t)
		gvr, err := crdstore.GVRFor[v1alpha1.User]()
		if err != nil {
			t.Fatal(err)
		}
		e.users.FailNext("get", gvr, errors.New("api server down"))
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusInternalServerError, "")
	})

	t.Run("the UID of a local account session", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			mode   auth.AuthMode
			owner  string
			user   string
			token  string
			status int
			code   string
		}{
			{"beside OIDC with its UID", auth.AuthModeOIDC, "local:carol", "carol", "tok-carol", http.StatusOK, ""},
			{"beside OIDC with no UID", auth.AuthModeOIDC, "local:carol", "carol", "tok-carol-nouid", http.StatusForbidden, "session_stale"},
			{"beside OIDC with another UID", auth.AuthModeOIDC, "local:carol", "carol", "tok-carol-old", http.StatusForbidden, "session_stale"},
			{"local mode with its UID", auth.AuthModeLocal, "dave", "dave", "tok-dave", http.StatusOK, ""},
			{"local mode with no UID", auth.AuthModeLocal, "dave", "dave", "tok-dave-nouid", http.StatusForbidden, "session_stale"},
		} {
			t.Run(c.name, func(t *testing.T) {
				e := newOAuthEnv(t, c.mode, oauthTestStub(c.mode))
				e.addUser(c.user, "uid-"+c.user)
				e.admin.put(boundRequest(c.owner))
				wantStatus(t, e.do(t, decideCall(c.token, "nonce-1", "mcp:read")), c.status, c.code)
				d := e.admin.request(oauthTestID).Varroa.Decider
				if c.status == http.StatusOK && (d.OwnerKind != "user" || d.UserRef != c.user || d.UserUID != "uid-"+c.user) {
					t.Fatalf("decider = %+v", d)
				}
			})
		}
	})

	t.Run("an OIDC session skips the UID check", func(t *testing.T) {
		e := oidcEnv(t)
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusOK, "")
		if got := e.admin.request(oauthTestID).Varroa.Decider.UserUID; got != "uid-alice" {
			t.Fatalf("userUID = %q, want uid-alice", got)
		}
	})

	t.Run("ldap", func(t *testing.T) {
		newLDAPEnv := func(t *testing.T) (*oauthEnv, string, string) {
			s, _, signer := ldapTestServer(t)
			e := newOAuthEnv(t, auth.AuthModeLDAP, s.deps.LDAP)
			e.deps.LDAP = s.deps.LDAP
			e.admin.put(boundRequest("alex"))
			return e, ldapSessionToken(t, signer, ldapTestClientID, "alex"), localProviderToken(t, signer)
		}
		t.Run("an ldap session approves with no User object", func(t *testing.T) {
			e, ldapTok, _ := newLDAPEnv(t)
			wantStatus(t, e.do(t, decideCall(ldapTok, "nonce-1", "mcp:write")), http.StatusOK, "")
			d := e.admin.request(oauthTestID).Varroa.Decider
			if d.OwnerKind != "ldap" || d.UserRef != "" || d.UserUID != "" || d.Owner != "alex" || d.Sub != "alex" {
				t.Fatalf("decider = %+v", d)
			}
		})
		t.Run("a local token gets 401 also with a User object of its subject", func(t *testing.T) {
			e, _, localTok := newLDAPEnv(t)
			e.addUser("alex", "uid-alex")
			wantStatus(t, e.do(t, decideCall(localTok, "nonce-1", "mcp:read")), http.StatusUnauthorized, "")
			wantStatus(t, e.do(t, decideCall(localTok, "nonce-1", "")), http.StatusUnauthorized, "")
			if e.admin.decisions != 0 {
				t.Fatal("a local token wrote a decision")
			}
		})
		t.Run("the bearer token decides", func(t *testing.T) {
			e, ldapTok, localTok := newLDAPEnv(t)
			c := decideCall(localTok, "nonce-1", "mcp:read")
			c.session = ldapTok
			wantStatus(t, e.do(t, c), http.StatusUnauthorized, "")
			c = decideCall(ldapTok, "nonce-1", "mcp:read")
			c.session = localTok
			wantStatus(t, e.do(t, c), http.StatusOK, "")
			if got := e.admin.request(oauthTestID).Varroa.Decider.OwnerKind; got != "ldap" {
				t.Fatalf("ownerKind = %q, want ldap", got)
			}
		})
		t.Run("the grant limit counts ldap grants", func(t *testing.T) {
			e, ldapTok, _ := newLDAPEnv(t)
			for range oauthGrantLimit {
				e.admin.grants["alex"] = append(e.admin.grants["alex"], store.GrantRecord{OwnerKind: "ldap", AbsoluteExpiresAt: time.Now().Add(time.Hour)})
			}
			wantStatus(t, e.do(t, decideCall(ldapTok, "nonce-1", "mcp:read")), http.StatusConflict, "grant_limit")
		})
	})

	t.Run("grant limit", func(t *testing.T) {
		e := oidcEnv(t)
		var grants []store.GrantRecord
		for range oauthGrantLimit - 1 {
			grants = append(grants, liveGrant("uid-alice"))
		}
		revoked := liveGrant("uid-alice")
		revoked.Grant.RevokedAt = 1
		expired := liveGrant("uid-alice")
		expired.AbsoluteExpiresAt = time.Now().Add(-time.Second)
		ldapGrant := store.GrantRecord{OwnerKind: "ldap", AbsoluteExpiresAt: time.Now().Add(time.Hour)}
		e.admin.grants["alice"] = append(grants, revoked, expired, liveGrant("uid-other"), ldapGrant)
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusOK, "")

		e = oidcEnv(t)
		e.admin.grants["alice"] = append(grants, liveGrant("uid-alice"))
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusConflict, "grant_limit")
		// A denial counts no grant.
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "")), http.StatusOK, "")

		e = oidcEnv(t)
		e.admin.listErr = errors.New("scan failed")
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusServiceUnavailable, "")
	})

	t.Run("an expired pending request answers 409", func(t *testing.T) {
		for _, scope := range []string{"mcp:read", ""} {
			e := oidcEnv(t)
			v := boundRequest("alice")
			v.ExpiresAt = time.Now().Add(-time.Second)
			e.admin.put(v)
			wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", scope)), http.StatusConflict, "")
			if got := e.admin.request(oauthTestID).Varroa.State; got != "pending" {
				t.Fatalf("state = %q, want pending", got)
			}
		}
	})

	t.Run("a request that is not pending answers 409", func(t *testing.T) {
		for _, state := range []string{"approved", "denied", "consuming", "used"} {
			e := oidcEnv(t)
			v := boundRequest("alice")
			v.Varroa.State = state
			v.Varroa.Decision = "approved"
			e.admin.put(v)
			wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusConflict, "")
			wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "")), http.StatusConflict, "")
			if got := e.admin.request(oauthTestID).Varroa; got.State != state || got.Decision != "approved" {
				t.Fatalf("stored = %+v, want state %q with decision approved", got, state)
			}
		}
	})

	t.Run("a lost write answers 409", func(t *testing.T) {
		e := oidcEnv(t)
		e.admin.beforeWrite = func() { e.admin.put(e.admin.request(oauthTestID)) }
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusConflict, "")
		e = oidcEnv(t)
		e.admin.writeErr = errors.New("store down")
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusServiceUnavailable, "")
	})

	t.Run("an unknown request answers 404", func(t *testing.T) {
		e := oidcEnv(t)
		e.admin.remove(oauthTestID)
		wantStatus(t, e.do(t, decideCall("tok-alice", "nonce-1", "mcp:read")), http.StatusNotFound, "")
	})
}
