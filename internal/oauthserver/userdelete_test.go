package oauthserver

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// deleteFixture is one server with an event sink, a log, and the grants of
// alice: two of the UID uid-1, one of the UID uid-2, and one ldap grant.
type deleteFixture struct {
	st                        *store.Store
	s                         *Server
	sink                      *eventSink
	logs                      *syncLog
	own, own2, otherUID, ldap string
}

func newDeleteFixture(t *testing.T, st *store.Store) *deleteFixture {
	t.Helper()
	f := &deleteFixture{st: st, s: authorizeServerOn(t, st), sink: &eventSink{}, logs: &syncLog{}}
	f.s.SetEvents(f.sink, f.sink.publish)
	f.own = putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
	f.own2 = putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
	f.otherUID = putGrant(t, st, grantSpec{owner: "alice", uid: "uid-2"})
	f.ldap = putGrant(t, st, grantSpec{owner: "alice", ownerKind: "ldap"})
	return f
}

func (f *deleteFixture) handler() cache.ResourceEventHandlerFuncs {
	return f.s.UserDeleteHandler(slog.New(slog.NewTextHandler(f.logs, nil)))
}

// checkRevoked checks that only the two grants of uid-1 are revoked with the
// reason user-deleted, with one event each and no actor.
func (f *deleteFixture) checkRevoked(t *testing.T) {
	t.Helper()
	for _, key := range []string{f.own, f.own2} {
		if !revokedWith(t, f.st, key, "user-deleted") {
			t.Fatalf("grant %s of the deleted UID is live", key)
		}
	}
	for _, key := range []string{f.otherUID, f.ldap} {
		if grantByKey(t, f.st, key).Grant.RevokedAt != 0 {
			t.Fatalf("grant %s was revoked", key)
		}
	}
	events := f.sink.ofType(activity.OAuthGrantRevokedType)
	if len(events) != 2 {
		t.Fatalf("revoked events %d, want 2", len(events))
	}
	for _, ev := range events {
		if ev.Actor != "" || ev.Reason != "user-deleted" || ev.Source != "api" {
			t.Fatalf("revoked event %+v", ev)
		}
	}
}

// aliceUID is the User object alice with the UID uid.
func aliceUID(uid string) *v1alpha1.User {
	return &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "ns", UID: types.UID(uid)}}
}

// TestUserDeleteHandler checks the User delete handler of each replica: a
// delete through any path revokes the grants of the deleted object (R46).
func TestUserDeleteHandler(t *testing.T) {
	t.Run("a kubectl delete revokes each grant of the UID", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		f.handler().OnDelete(aliceUID("uid-1"))
		f.checkRevoked(t)
	})

	t.Run("a tombstone object revokes the grants of its object", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		f.handler().OnDelete(cache.DeletedFinalStateUnknown{Key: "ns/alice", Obj: aliceUID("uid-1")})
		f.checkRevoked(t)
	})

	t.Run("an update with another UID revokes the grants of the old UID", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		f.handler().OnUpdate(aliceUID("uid-1"), aliceUID("uid-3"))
		f.checkRevoked(t)
	})

	t.Run("an update with the same UID revokes nothing", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		f.handler().OnUpdate(aliceUID("uid-1"), aliceUID("uid-1"))
		f.handler().OnDelete(&v1alpha1.Group{})
		if len(f.sink.ofType(activity.OAuthGrantRevokedType)) != 0 {
			t.Fatal("an update with the same UID revoked a grant")
		}
	})

	t.Run("three replicas give one event for each grant", func(t *testing.T) {
		// The store logs of the losing replicas stay out of the test output.
		stores := newTestStores(t, store.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, 3)
		f := newDeleteFixture(t, stores[0])
		handlers := make([]cache.ResourceEventHandlerFuncs, 0, len(stores))
		handlers = append(handlers, f.handler())
		for _, st := range stores[1:] {
			other := authorizeServerOn(t, st)
			other.SetEvents(f.sink, f.sink.publish)
			handlers = append(handlers, other.UserDeleteHandler(nil))
		}
		var wg sync.WaitGroup
		for _, h := range handlers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.OnDelete(aliceUID("uid-1"))
			}()
		}
		wg.Wait()
		f.checkRevoked(t)
		if len(f.sink.sent()) != 2 {
			t.Fatalf("revocation messages %d, want 2", len(f.sink.sent()))
		}
	})

	t.Run("a delete through DeleteUser gives no second event", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		if err := f.s.RevokeUser(context.Background(), aliceUID("uid-1"), "user-deleted", "root"); err != nil {
			t.Fatalf("RevokeUser: %v", err)
		}
		f.handler().OnDelete(aliceUID("uid-1"))
		events := f.sink.ofType(activity.OAuthGrantRevokedType)
		if len(events) != 2 || events[0].Actor != "root" || events[1].Actor != "root" {
			t.Fatalf("revoked events %+v, want two with the actor root", events)
		}
	})

	t.Run("a store fault logs one Warn line and stops", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		f := newDeleteFixture(t, st)
		conn.Close()
		f.handler().OnDelete(aliceUID("uid-1"))
		if n := f.logs.count("oauth grants of a deleted user not revoked"); n != 1 {
			t.Fatalf("Warn lines %d, want 1", n)
		}
		if len(f.sink.ofType(activity.OAuthGrantRevokedType)) != 0 {
			t.Fatal("a store fault wrote an event")
		}
	})

	t.Run("the handler ends at its deadline", func(t *testing.T) {
		f := newDeleteFixture(t, newTestStore(t, store.Config{}))
		f.s.userDeleteTimeout = time.Nanosecond
		start := time.Now()
		f.handler().OnDelete(aliceUID("uid-1"))
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("the handler ran %v after its deadline", d)
		}
		if n := f.logs.count("oauth grants of a deleted user not revoked"); n != 1 {
			t.Fatalf("Warn lines %d, want 1", n)
		}
		if grantByKey(t, f.st, f.own).Grant.RevokedAt != 0 {
			t.Fatal("a run past its deadline revoked a grant")
		}
	})
}
