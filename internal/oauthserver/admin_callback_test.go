package oauthserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/ldap"
	"github.com/varroaci/varroa-jenkins/internal/auth/local"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

const (
	adminLDAPIssuer   = "https://app.example.com"
	adminLDAPClientID = "varroa"
)

// decideByAdmin approves request id through the admin methods of s, as the
// approve route does: a read, a bind of the owner, and a decision at the
// revision of the bind.
func decideByAdmin(t *testing.T, s *Server, id string, d store.Decider) {
	t.Helper()
	ctx := context.Background()
	_, rev, err := s.GetRequest(ctx, id)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	rev, err = s.BindRequest(ctx, id, d.Owner, rev)
	if err != nil {
		t.Fatalf("BindRequest: %v", err)
	}
	dec := store.Decision{Decision: "approved", Scope: "mcp:write", DecidedAt: time.Now(), Decider: d}
	if err := s.Decide(ctx, id, dec, rev); err != nil {
		t.Fatalf("Decide: %v", err)
	}
}

// sessionCallback sends a callback with the session cookie session and, when
// bearer is set, a bearer header.
func sessionCallback(h http.Handler, id string, binding *http.Cookie, session, bearer string) *httptest.ResponseRecorder {
	req := callbackRequest(id, binding, bearer)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: "varroa_token", Value: session})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ldapTokens signs an ldap session token and a local session token for the
// subject alex. The two providers share the signer, the issuer, and the
// audience, as they do in a BFF that changed its mode to ldap.
func ldapTokens(t *testing.T, signer *signing.Signer) (ldapToken, localToken string) {
	t.Helper()
	now := time.Now()
	ldapToken, err := signer.SignJWT(map[string]any{
		"iss": adminLDAPIssuer, "aud": adminLDAPClientID, "sub": "alex", "preferred_username": "alex",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	lp := local.New(signer, nil, nil, "ns", adminLDAPIssuer, adminLDAPClientID, time.Hour, "")
	localToken, _, err = lp.RenewSession(&auth.Claims{Subject: "alex", PreferredUsername: "alex", UserUID: "uid-alex", IssuedAt: now}, now)
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	return ldapToken, localToken
}

// ownGrant reads the one grant of owner that the callback made.
func ownGrant(t *testing.T, s *Server, owner string) store.GrantRecord {
	t.Helper()
	grants, err := s.ListGrantsByOwner(context.Background(), owner)
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants of %s: %d, %v; want 1", owner, len(grants), err)
	}
	return grants[0]
}

// adminCallback covers the callback after an approval through the admin
// methods: the stored decider reaches the grant, and only a session of the
// decider collects the code (R14, R15, R16).
func adminCallback(t *testing.T) {
	t.Run("a callback on another store client copies the stored owner kind", func(t *testing.T) {
		for _, d := range []store.Decider{
			aliceDecider(),
			{Sub: "alice", PreferredUsername: "alice", Owner: "alice", OwnerKind: "ldap"},
		} {
			stores := newTestStores(t, store.Config{}, 2)
			a := newFlow(t, stores[0], auth.AuthModeLocal, flowTokens())
			b := newFlow(t, stores[1], auth.AuthModeLocal, flowTokens())
			if d.OwnerKind == "ldap" {
				b.users.err = errors.New("an ldap grant reads no User object")
			}
			id, cookie := a.consent()
			decideByAdmin(t, a.s, id, d)
			codeAnswer(t, b.callback(id, cookie, "alice-token"))
			g := ownGrant(t, a.s, "alice")
			if g.OwnerKind != d.OwnerKind || g.UserRef != d.UserRef || g.UserUID != d.UserUID || g.Identity.Sub != "alice" {
				t.Fatalf("grant owner kind %q, ref %q, uid %q, sub %q; want the stored decider %+v",
					g.OwnerKind, g.UserRef, g.UserUID, g.Identity.Sub, d)
			}
		}
	})

	t.Run("a vk or vma bearer beside a valid session cookie is wrong_account", func(t *testing.T) {
		for _, bearer := range []string{"vk_prefix.secret", "vma_token"} {
			f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
			id, cookie := f.consent()
			decideByAdmin(t, f.s, id, aliceDecider())
			if got := errorCode(sessionCallback(f.h, id, cookie, "alice-token", bearer)); got != "wrong_account" {
				t.Fatalf("bearer kind %s: code %q, want wrong_account", bearer[:3], got)
			}
			if v := requestView(t, f.st, id); v.State != "approved" {
				t.Fatalf("state %q after a refused callback, want approved", v.State)
			}
			// The same cookie with no bearer is the session of the decider.
			codeAnswer(t, sessionCallback(f.h, id, cookie, "alice-token", ""))
		}
	})

	t.Run("in ldap mode only an ldap session of the decider collects the code", func(t *testing.T) {
		signer, err := signing.New()
		if err != nil {
			t.Fatalf("signing.New: %v", err)
		}
		ldapToken, localToken := ldapTokens(t, signer)
		provider := ldap.New(signer, ldap.Config{URL: "ldap://ldap.invalid"}, adminLDAPIssuer, adminLDAPClientID, time.Hour, "")
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLDAP, nil)
		f.users.err = errors.New("an ldap grant reads no User object")
		mux := http.NewServeMux()
		f.s.Register(mux)
		h := auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: provider, OAuthEnabled: true}, mux, slog.Default())

		id, cookie := f.consent()
		decideByAdmin(t, f.s, id, store.Decider{Sub: "alex", PreferredUsername: "alex", Owner: "alex", OwnerKind: "ldap"})
		for name, c := range map[string]struct{ session, bearer string }{
			"a local bearer":                       {bearer: localToken},
			"a local cookie":                       {session: localToken},
			"a local bearer beside an ldap cookie": {session: ldapToken, bearer: localToken},
		} {
			if got := errorCode(sessionCallback(h, id, cookie, c.session, c.bearer)); got != "wrong_account" {
				t.Fatalf("%s: code %q, want wrong_account", name, got)
			}
		}
		if v := requestView(t, f.st, id); v.State != "approved" {
			t.Fatalf("state %q after the refused callbacks, want approved", v.State)
		}
		// An ldap bearer beside a local cookie is the session of the decider.
		codeAnswer(t, sessionCallback(h, id, cookie, localToken, ldapToken))
		if g := ownGrant(t, f.s, "alex"); g.OwnerKind != "ldap" || g.UserUID != "" {
			t.Fatalf("grant owner kind %q, uid %q; want an ldap grant with no UID", g.OwnerKind, g.UserUID)
		}
	})
}
