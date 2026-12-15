package oauthserver

import (
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// clearsBinding reports whether rec expires the binding cookie of id.
func clearsBinding(t *testing.T, rec *httptest.ResponseRecorder, id string) {
	t.Helper()
	want := bindingCookiePrefix + id + "=; Path=/api/v1/oauth; Max-Age=0"
	for _, line := range rec.Header().Values("Set-Cookie") {
		if strings.HasPrefix(line, want) {
			return
		}
	}
	t.Fatalf("the answer does not expire the binding cookie of the request")
}

// codeAnswer checks an approval answer: a redirect to the client with code,
// state, and iss.
func codeAnswer(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	// The failure text names no value of the Location: it holds the code.
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "http://127.0.0.1:5/cb?") {
		t.Fatalf("code %d; Location is not the client redirect", rec.Code)
	}
	parsed, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	q := parsed.Query()
	if q.Get("code") == "" || q.Get("state") != "s" || q.Get("iss") != "https://app.example.com" {
		t.Fatal("the client redirect lacks code, state, or iss")
	}
}

// revocations counts the revocations that the store hook records, and their
// reasons.
type revocations struct{ reasons []string }

func (r *revocations) hook(rec *store.GrantRecord, _ string) {
	r.reasons = append(r.reasons, rec.RevokedReason)
}

// callbackAfter covers the steps after the library (R16, R47, R49).
func callbackAfter(t *testing.T) {
	t.Run("approval gives the code redirect with code, state, and iss", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		codeAnswer(t, rec)
		clearsBinding(t, rec, id)
	})

	t.Run("denial gives the access_denied redirect with iss", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.consent()
		f.decide(id, "denied", "denied", aliceDecider())
		rec := f.callback(id, cookie, "alice-token")
		loc := rec.Header().Get("Location")
		parsed, err := url.Parse(loc)
		if err != nil || !strings.HasPrefix(loc, "http://127.0.0.1:5/cb?") {
			t.Fatalf("code %d; Location is not the client redirect", rec.Code)
		}
		if parsed.Query().Get("error") != "access_denied" || parsed.Query().Get("iss") != "https://app.example.com" {
			t.Fatal("the client redirect lacks error=access_denied or iss")
		}
		if parsed.Query().Get("code") != "" {
			t.Fatal("a denial carries a code")
		}
		clearsBinding(t, rec, id)
	})

	t.Run("a deleted User object revokes the grant and refuses", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var hooks revocations
		st.Revoked = hooks.hook
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		f.users.users = map[string]*v1alpha1.User{}
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		if got := errorCode(rec); got != "account_removed" {
			t.Fatalf("code %q, want account_removed", got)
		}
		if strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:5/cb") {
			t.Fatal("a removed account got a code")
		}
		if len(hooks.reasons) != 1 || hooks.reasons[0] != "user-deleted" {
			t.Fatalf("revocations %v, want one user-deleted", hooks.reasons)
		}
		clearsBinding(t, rec, id)
	})

	t.Run("a User object with another UID is refused", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var hooks revocations
		st.Revoked = hooks.hook
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		f.users.users["alice"].UID = "uid-2"
		id, cookie := f.approved()
		if got := errorCode(f.callback(id, cookie, "alice-token")); got != "account_removed" {
			t.Fatalf("code %q, want account_removed", got)
		}
		if len(hooks.reasons) != 1 {
			t.Fatalf("revocations %v, want one", hooks.reasons)
		}
	})

	t.Run("a User read error revokes the grant and answers temporarily_unavailable", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var hooks revocations
		st.Revoked = hooks.hook
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		f.users.err = errors.New("api server unreachable")
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		if got := errorCode(rec); got != "temporarily_unavailable" {
			t.Fatalf("code %q, want temporarily_unavailable", got)
		}
		if len(hooks.reasons) != 1 {
			t.Fatalf("revocations %v, want one", hooks.reasons)
		}
	})

	t.Run("the owner at 50 live grants gets grant_limit and no grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		seedGrants(t, st, "alice", "uid-1", 50)
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		if got := errorCode(rec); got != "grant_limit" {
			t.Fatalf("code %q, want grant_limit", got)
		}
		if strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:5/cb") {
			t.Fatal("a refused grant got a code")
		}
		grants, err := st.GrantsByOwner(t.Context(), store.Owner16("alice"))
		if err != nil || len(grants) != 50 {
			t.Fatalf("grants %d, err %v; want the 50 seeded grants only", len(grants), err)
		}
		clearsBinding(t, rec, id)
	})

	t.Run("a full grants bucket gets temporarily_unavailable and no grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{Counts: store.Counts{Grants: 1}})
		seedGrants(t, st, "bob", "uid-bob", 1)
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		if got := errorCode(rec); got != "temporarily_unavailable" {
			t.Fatalf("code %q, want temporarily_unavailable", got)
		}
		if strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:5/cb") {
			t.Fatal("a full bucket got a code")
		}
		grants, _ := st.GrantsByOwner(t.Context(), store.Owner16("alice"))
		if len(grants) != 0 {
			t.Fatalf("alice has %d grants, want none", len(grants))
		}
	})

	t.Run("a grant that cannot be read after its write gets temporarily_unavailable", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		created := false
		st.Created = func(*store.GrantRecord, string) {
			created = true
			conn.Close()
		}
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		rec := f.callback(id, cookie, "alice-token")
		if !created {
			t.Fatal("the grant was never written, so the read did not fail after the write")
		}
		if got := errorCode(rec); got != "temporarily_unavailable" {
			t.Fatalf("code %q, want temporarily_unavailable", got)
		}
		if strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:5/cb") {
			t.Fatal("an unreadable grant got a code")
		}
		clearsBinding(t, rec, id)
	})

	t.Run("an ldap grant skips the User read", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		f.users.err = errors.New("must not be read")
		id, cookie := f.consent()
		f.decide(id, "approved", "approved", store.Decider{Sub: "alice", Owner: "alice", OwnerKind: "ldap"})
		rec := f.callback(id, cookie, "alice-token")
		codeAnswer(t, rec)
		clearsBinding(t, rec, id)
	})
}
