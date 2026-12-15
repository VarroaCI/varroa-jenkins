package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

// testGrant is a live grant record of owner. kind is user or ldap; sub is the
// subject of its identity. n makes the grant ID unique for the owner.
func testGrant(owner, kind, uid, sub string, n int) store.GrantRecord {
	g := store.GrantRecord{
		Owner:             owner,
		OwnerKind:         kind,
		UserUID:           uid,
		Client:            store.Snapshot{ID: "dcr_app", Name: "App", Kind: "dynamic"},
		Identity:          store.Identity{Sub: sub},
		CreatedAt:         time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		AbsoluteExpiresAt: time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC),
	}
	g.Grant.ID = fmt.Sprintf("%s%016x", store.Owner16(owner), n)
	g.Grant.ClientID = "dcr_app"
	g.Grant.Scopes = "mcp:write offline_access"
	return g
}

func grantKeyOf(g store.GrantRecord) string {
	key, _ := store.GrantKey(g.Grant.ID)
	return key
}

// grantsCall sends method on path with the bearer token.
func grantsCall(method, path, bearer string) oauthCall {
	return oauthCall{method: method, path: path, bearer: bearer}
}

// listIDs decodes a grant list answer and gives its grant IDs.
func listIDs(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	ids := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		ids = append(ids, item["id"].(string))
	}
	return ids
}

func TestOAuthGrants(t *testing.T) {
	t.Run("own", oauthGrantsOwn)
	t.Run("admin", oauthGrantsAdmin)
}

func oauthGrantsOwn(t *testing.T) {
	const list = "/api/v1/me/oauth/grants"

	// aliceEnv holds the User object of alice and her grants: a live grant of
	// her UID, a revoked one, one of another UID, an ldap grant, and a grant
	// of another owner with the same owner hash.
	aliceEnv := func(t *testing.T) (*oauthEnv, []store.GrantRecord) {
		t.Helper()
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.addUser(aliceUser(), "uid-alice")
		live := testGrant("alice", "user", "uid-alice", "alice-sub", 1)
		revoked := testGrant("alice", "user", "uid-alice", "alice-sub", 2)
		revoked.Grant.RevokedAt = 1
		otherUID := testGrant("alice", "user", "uid-old", "alice-sub", 3)
		ldapGrant := testGrant("alice", "ldap", "", "alice-sub", 4)
		sameHash := testGrant("alice", "user", "uid-alice", "alice-sub", 5)
		sameHash.Owner = "mallory"
		used := testGrant("alice", "user", "uid-alice", "alice-sub", 6)
		used.LastUsedAt = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		e.admin.grants["alice"] = []store.GrantRecord{live, revoked, otherUID, ldapGrant, sameHash, used}
		return e, e.admin.grants["alice"]
	}

	t.Run("an expired grant is left out of the list", func(t *testing.T) {
		e, grants := aliceEnv(t)
		expired := testGrant("alice", "user", "uid-alice", "alice-sub", 7)
		expired.AbsoluteExpiresAt = time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		e.admin.grants["alice"] = append(grants, expired)
		w := e.do(t, grantsCall(http.MethodGet, list, "tok-alice"))
		wantStatus(t, w, http.StatusOK, "")
		if got, want := listIDs(t, w), []string{grants[0].Grant.ID, grants[5].Grant.ID}; !slices.Equal(got, want) {
			t.Fatalf("ids %v, want %v", got, want)
		}
	})

	t.Run("the list holds only the live grants that the caller owns", func(t *testing.T) {
		e, grants := aliceEnv(t)
		w := e.do(t, grantsCall(http.MethodGet, list, "tok-alice"))
		wantStatus(t, w, http.StatusOK, "")
		if got, want := listIDs(t, w), []string{grants[0].Grant.ID, grants[5].Grant.ID}; !slices.Equal(got, want) {
			t.Fatalf("ids %v, want %v", got, want)
		}
		var body struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		keys := make([]string, 0, len(body.Items[0]))
		for k := range body.Items[0] {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := []string{"clientId", "clientKind", "clientName", "createdAt", "expiresAt", "id", "ownerKind", "scope", "verified"}
		if !slices.Equal(keys, want) {
			t.Fatalf("fields %v, want %v (no token, no hash, no lastUsedAt before a use)", keys, want)
		}
		if body.Items[1]["lastUsedAt"] != "2026-12-02T10:00:00Z" || body.Items[0]["expiresAt"] != "2027-03-01T10:00:00Z" {
			t.Fatalf("times %v", body.Items)
		}
	})

	t.Run("an empty list", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		w := e.do(t, grantsCall(http.MethodGet, list, "tok-alice"))
		wantStatus(t, w, http.StatusOK, "")
		if strings.TrimSpace(w.Body.String()) != `{"items":[]}` {
			t.Fatalf("body %s", w.Body.String())
		}
	})

	t.Run("a session of another UID owns no user grant", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.addUser("carol", "uid-carol")
		e.admin.grants["local:carol"] = []store.GrantRecord{testGrant("local:carol", "user", "uid-carol", "local:carol", 1)}
		w := e.do(t, grantsCall(http.MethodGet, list, "tok-carol-old"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); len(ids) != 0 {
			t.Fatalf("ids %v, want none", ids)
		}
		id := e.admin.grants["local:carol"][0].Grant.ID
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+id, "tok-carol-old")), http.StatusNotFound, "")
		if len(e.admin.revocations) != 0 {
			t.Fatalf("revocations %v, want none", e.admin.revocations)
		}
	})

	t.Run("the caller with no User object owns no user grant", func(t *testing.T) {
		e, _ := aliceEnv(t)
		e.users = crdstore.NewFake()
		e.deps.Store = e.users
		w := e.do(t, grantsCall(http.MethodGet, list, "tok-alice"))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); len(ids) != 0 {
			t.Fatalf("ids %v, want none", ids)
		}
	})

	t.Run("a delete revokes an own grant", func(t *testing.T) {
		e, grants := aliceEnv(t)
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+grants[0].Grant.ID, "tok-alice")), http.StatusNoContent, "")
		want := []fakeRevocation{{grantKeyOf(grants[0]), "user", "alice"}}
		if !slices.Equal(e.admin.revocations, want) {
			t.Fatalf("revocations %v, want %v", e.admin.revocations, want)
		}
	})

	t.Run("a delete of a grant that the caller does not own answers 404", func(t *testing.T) {
		e, grants := aliceEnv(t)
		for _, id := range []string{grants[1].Grant.ID, grants[2].Grant.ID, grants[3].Grant.ID, grants[4].Grant.ID, "0123", "not-hex-not-hex-not-hex-not-hex!"} {
			wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+id, "tok-alice")), http.StatusNotFound, "")
		}
		if len(e.admin.revocations) != 0 {
			t.Fatalf("revocations %v, want none", e.admin.revocations)
		}
	})

	t.Run("a fifth revocation conflict answers 503", func(t *testing.T) {
		e, grants := aliceEnv(t)
		e.admin.revokeErr = store.ErrRevokeConflict
		w := e.do(t, grantsCall(http.MethodDelete, list+"/"+grants[0].Grant.ID, "tok-alice"))
		wantStatus(t, w, http.StatusServiceUnavailable, "")
		if w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("answer %q %s", w.Header().Get("Content-Type"), w.Body.String())
		}
		e.admin.revokeErr = store.ErrNotFound
		wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+grants[0].Grant.ID, "tok-alice")), http.StatusNotFound, "")
	})

	t.Run("store and User read faults answer 503", func(t *testing.T) {
		e, _ := aliceEnv(t)
		e.admin.listErr = errors.New("scan failed")
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, "tok-alice")), http.StatusServiceUnavailable, "")
		e.admin.listErr = nil
		gvr, err := crdstore.GVRFor[v1alpha1.User]()
		if err != nil {
			t.Fatal(err)
		}
		e.users.FailNext("get", gvr, errors.New("api server down"))
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, "tok-alice")), http.StatusServiceUnavailable, "")
	})

	t.Run("an API key of the caller reads its grants", func(t *testing.T) {
		e, grants := aliceEnv(t)
		w := e.do(t, grantsCall(http.MethodGet, list, oauthTestKey))
		wantStatus(t, w, http.StatusOK, "")
		if ids := listIDs(t, w); len(ids) != 2 || ids[0] != grants[0].Grant.ID {
			t.Fatalf("ids %v", ids)
		}
	})

	t.Run("a vma credential and no credential get 401", func(t *testing.T) {
		e, _ := aliceEnv(t)
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, "vma_x")), http.StatusUnauthorized, "")
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, "")), http.StatusUnauthorized, "")
	})

	t.Run("methods", func(t *testing.T) {
		e, grants := aliceEnv(t)
		w := e.do(t, grantsCall(http.MethodPost, list, "tok-alice"))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("POST list = %d Allow %q", w.Code, w.Header().Get("Allow"))
		}
		w = e.do(t, grantsCall(http.MethodGet, list+"/"+grants[0].Grant.ID, "tok-alice"))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodDelete {
			t.Fatalf("GET item = %d Allow %q", w.Code, w.Header().Get("Allow"))
		}
	})

	t.Run("oauth off answers 404", func(t *testing.T) {
		e, _ := aliceEnv(t)
		e.deps.OAuthAdmin = nil
		wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, "tok-alice")), http.StatusNotFound, "")
	})

	t.Run("ldap", func(t *testing.T) {
		newLDAPEnv := func(t *testing.T) (*oauthEnv, *signing.Signer, store.GrantRecord, store.GrantRecord) {
			s, _, signer := ldapTestServer(t)
			e := newOAuthEnv(t, auth.AuthModeLDAP, s.deps.LDAP)
			e.deps.LDAP = s.deps.LDAP
			e.addUser("alex", "uid-alex")
			ldapGrant := testGrant("alex", "ldap", "", "alex", 1)
			userGrant := testGrant("alex", "user", "uid-alex", "alex", 2)
			otherSub := testGrant("alex", "ldap", "", "alex-other", 3)
			e.admin.grants["alex"] = []store.GrantRecord{ldapGrant, userGrant, otherSub}
			return e, signer, ldapGrant, userGrant
		}
		t.Run("an ldap session sees its ldap grant only", func(t *testing.T) {
			e, signer, ldapGrant, userGrant := newLDAPEnv(t)
			tok := ldapSessionToken(t, signer, ldapTestClientID, "alex")
			w := e.do(t, grantsCall(http.MethodGet, list, tok))
			wantStatus(t, w, http.StatusOK, "")
			if ids := listIDs(t, w); !slices.Equal(ids, []string{ldapGrant.Grant.ID}) {
				t.Fatalf("ids %v, want the ldap grant only", ids)
			}
			wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+userGrant.Grant.ID, tok)), http.StatusNotFound, "")
			wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+ldapGrant.Grant.ID, tok)), http.StatusNoContent, "")
		})
		t.Run("a local token gets 401 on the list and the delete", func(t *testing.T) {
			e, signer, ldapGrant, _ := newLDAPEnv(t)
			tok := localProviderToken(t, signer)
			wantStatus(t, e.do(t, grantsCall(http.MethodGet, list, tok)), http.StatusUnauthorized, "")
			wantStatus(t, e.do(t, grantsCall(http.MethodDelete, list+"/"+ldapGrant.Grant.ID, tok)), http.StatusUnauthorized, "")
			if len(e.admin.revocations) != 0 {
				t.Fatal("a local token revoked a grant")
			}
		})
		t.Run("an ldap API key sees its ldap grant", func(t *testing.T) {
			e, _, ldapGrant, _ := newLDAPEnv(t)
			keys := apikey.NewVerifier(newFakeKeyStore(), oauthTestNS)
			_, _, token, err := keys.GenerateLDAPKey(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "ci")
			if err != nil {
				t.Fatalf("GenerateLDAPKey: %v", err)
			}
			e.deps.KeyVerifier = keys
			discard := slog.New(slog.NewTextHandler(io.Discard, nil))
			e.h = auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: e.deps.LDAP, KeyVerifier: keys, OAuthEnabled: true}, NewRouter(e.deps), discard)
			w := e.do(t, grantsCall(http.MethodGet, list, token))
			wantStatus(t, w, http.StatusOK, "")
			if ids := listIDs(t, w); !slices.Equal(ids, []string{ldapGrant.Grant.ID}) {
				t.Fatalf("ids %v, want the ldap grant only", ids)
			}
		})
	})
}
