package oauthserver

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// eventSink records the published activity events and revocation messages.
type eventSink struct {
	mu         sync.Mutex
	events     []activity.Event
	messages   []string
	publishErr error
}

func (e *eventSink) Publish(ev activity.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
}

func (e *eventSink) publish(subject string, data []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.publishErr != nil {
		return e.publishErr
	}
	e.messages = append(e.messages, subject+" "+string(data))
	return nil
}

// ofType gives the recorded events of type typ.
func (e *eventSink) ofType(typ string) []activity.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []activity.Event
	for _, ev := range e.events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func (e *eventSink) sent() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.messages...)
}

// syncLog is a log sink that a test reads after the code under test runs.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// count gives the number of log lines that hold s.
func (l *syncLog) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), s)
}

// redeem sends the code of a callback answer to the token route of f.
func redeem(t *testing.T, f *flow, callback *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	loc, err := url.Parse(callback.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {loc.Query().Get("code")},
		"redirect_uri":  {"http://127.0.0.1:5/cb"},
		"code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"},
		"client_id":     {"static1"},
	}
	req := httptest.NewRequest(http.MethodPost, pathToken, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

// eventFlow is a flow whose server sends its events to a new sink.
func eventFlow(t *testing.T) (*flow, *eventSink) {
	t.Helper()
	f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
	sink := &eventSink{}
	f.s.SetEvents(sink, sink.publish)
	return f, sink
}

// TestGrantEvents checks the grant hooks: one event for each committed grant
// create and revocation, and one revocation message for each committed
// revocation, on each path (R38, D17).
func TestGrantEvents(t *testing.T) {
	ctx := context.Background()

	t.Run("an approval writes one created event and a denial writes none", func(t *testing.T) {
		f, sink := eventFlow(t)
		id, cookie := f.approved()
		codeAnswer(t, f.callback(id, cookie, "alice-token"))
		created := sink.ofType(activity.OAuthGrantCreatedType)
		if len(created) != 1 {
			t.Fatalf("created events %d, want 1", len(created))
		}
		ev := created[0]
		if ev.Source != "user" || ev.Actor != "alice" || ev.Severity != "info" || ev.Message != "alice connected Static (read and change)" || ev.Controller != "" {
			t.Fatalf("created event %+v", ev)
		}

		id, cookie = f.consent()
		f.decide(id, "denied", "denied", aliceDecider())
		f.callback(id, cookie, "alice-token")
		if n := len(sink.ofType(activity.OAuthGrantCreatedType)); n != 1 {
			t.Fatalf("created events %d after a denial, want 1", n)
		}
		if len(sink.sent()) != 0 || len(sink.ofType(activity.OAuthGrantRevokedType)) != 0 {
			t.Fatal("a denial sent a revocation")
		}
	})

	t.Run("a read-only grant says read only", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		sink := &eventSink{}
		s.SetEvents(sink, sink.publish)
		putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1", scopes: "mcp:read offline_access"})
		if got := sink.ofType(activity.OAuthGrantCreatedType); len(got) != 1 || got[0].Message != "alice connected Static (read only)" {
			t.Fatalf("created events %+v", got)
		}
	})

	t.Run("a committed revocation sends one message and one event, a repeat sends none", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		sink := &eventSink{}
		s.SetEvents(sink, sink.publish)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		rec := grantByKey(t, st, key)
		for range 2 {
			if err := s.RevokeGrant(ctx, key, "user", "alice"); err != nil {
				t.Fatalf("RevokeGrant: %v", err)
			}
		}
		want := bus.OAuthRevokedSubject + ` {"grantId":"` + rec.Grant.ID + `"}`
		if got := sink.sent(); len(got) != 1 || got[0] != want {
			t.Fatalf("messages %v, want [%s]", got, want)
		}
		revoked := sink.ofType(activity.OAuthGrantRevokedType)
		if len(revoked) != 1 {
			t.Fatalf("revoked events %d, want 1", len(revoked))
		}
		if ev := revoked[0]; ev.Source != "user" || ev.Actor != "alice" || ev.Reason != "user" || ev.Message != "alice revoked the access of Static" {
			t.Fatalf("revoked event %+v", ev)
		}
	})

	t.Run("an administrator revocation names the owner", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		sink := &eventSink{}
		s.SetEvents(sink, sink.publish)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		if err := s.RevokeGrant(ctx, key, "admin", "root"); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		revoked := sink.ofType(activity.OAuthGrantRevokedType)
		if len(revoked) != 1 || revoked[0].Actor != "root" || revoked[0].Reason != "admin" ||
			revoked[0].Message != "root revoked the access of Static for alice" {
			t.Fatalf("revoked events %+v", revoked)
		}
	})

	t.Run("a code reuse revocation has no actor", func(t *testing.T) {
		f, sink := eventFlow(t)
		id, cookie := f.approved()
		cb := f.callback(id, cookie, "alice-token")
		codeAnswer(t, cb)
		if rec := redeem(t, f, cb); rec.Code != http.StatusOK {
			t.Fatalf("first redemption: %d %s", rec.Code, rec.Body.String())
		}
		if rec := redeem(t, f, cb); rec.Code != http.StatusBadRequest {
			t.Fatalf("second redemption: %d, want 400", rec.Code)
		}
		revoked := sink.ofType(activity.OAuthGrantRevokedType)
		if len(revoked) != 1 {
			t.Fatalf("revoked events %d, want 1", len(revoked))
		}
		if ev := revoked[0]; ev.Source != "api" || ev.Actor != "" || ev.Reason != "code-reuse" || ev.Message != "Varroa revoked the access of Static" {
			t.Fatalf("revoked event %+v", ev)
		}
		if len(sink.sent()) != 1 {
			t.Fatalf("messages %d, want 1", len(sink.sent()))
		}
	})

	t.Run("a failed publish logs one Warn line and still writes the event", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		var logs syncLog
		s.log = slog.New(slog.NewTextHandler(&logs, nil))
		sink := &eventSink{publishErr: errors.New("bus down")}
		s.SetEvents(sink, sink.publish)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		if err := s.RevokeGrant(ctx, key, "user", "alice"); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		if n := logs.count("oauth revocation message not sent"); n != 1 {
			t.Fatalf("Warn lines %d, want 1", n)
		}
		if len(sink.ofType(activity.OAuthGrantRevokedType)) != 1 {
			t.Fatal("no revoked event after a failed publish")
		}
	})

	t.Run("a nil sink sends the message only", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		sink := &eventSink{}
		s.SetEvents(nil, sink.publish)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		if err := s.RevokeGrant(ctx, key, "user", "alice"); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		if len(sink.sent()) != 1 || len(sink.ofType(activity.OAuthGrantRevokedType)) != 0 {
			t.Fatalf("messages %v events %v", sink.sent(), sink.events)
		}
	})
}
