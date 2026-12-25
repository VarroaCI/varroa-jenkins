package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// pingDB is a database that only answers a ping.
type pingDB struct{}

func (pingDB) Connect(context.Context) (driver.Conn, error) { return pingConn{}, nil }
func (pingDB) Driver() driver.Driver                        { return nil }

type pingConn struct{ driver.Conn }

func (pingConn) Close() error { return nil }

// readyzCode asks /readyz of a recorder whose other checks all pass.
func readyzCode(t *testing.T, identityReady func() bool) int {
	t.Helper()
	db := sql.OpenDB(pingDB{})
	defer func() { _ = db.Close() }()
	var migrated atomic.Bool
	migrated.Store(true)
	rec := httptest.NewRecorder()
	newMux(&migrated, db, func() bool { return true }, identityReady).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code
}

// TestDeniedSubscriptionIsNotReady denies one of the three identity
// subscriptions at the start. /readyz answers 503 until the server accepts it.
func TestDeniedSubscriptionIsNotReady(t *testing.T) {
	cfg := &IdentityConfig{KeysDir: t.TempDir(), Issuer: secretstest.Issuer, Audience: secretstest.Audience}
	srv, client, ready := startIdentityWorkers(t, cfg, bus.LedgerIdentitySubject("*", bus.IdentityKindAssistant))
	bustest.Eventually(t, "the permitted subscription does not answer", func() bool {
		_, err := askIdentity(client, bus.IdentityKindCell)
		return err == nil
	})
	if code := readyzCode(t, ready); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d with a denied subscription, want 503", code)
	}
	srv.SetDeny()
	bustest.Eventually(t, "/readyz does not follow the accepted subscription", func() bool {
		return readyzCode(t, ready) == http.StatusOK
	})
}

// slowFacts holds each request, so a stop always finds requests in flight.
type slowFacts struct{}

func (slowFacts) Facts(ctx context.Context, cluster, _ string, req identity.Request) (identity.Facts, error) {
	select {
	case <-ctx.Done():
	case <-time.After(20 * time.Millisecond):
	}
	return identity.Facts{Cluster: cluster, Subject: req.Subject}, nil
}

// TestRolloutLosesNoRequest replaces the recorder three times under a constant
// load. Each new recorder is ready before the old one stops, as in a rollout, and
// the old one closes its connection after the drain. Each request gets a token at
// its first try.
func TestRolloutLosesNoRequest(t *testing.T) {
	srv := bustest.StartDenyServer(t)
	connect := func(user, pass, inbox string) *bus.Conn {
		conn, err := bus.Connect(srv.URL(), bus.Config{Username: user, Password: pass, InboxPrefix: inbox})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	files, err := identity.MintKeys(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keys := secretstest.KeySet(t, files)

	// start runs one recorder until its stop returns.
	start := func() (stop func()) {
		conn := connect(bustest.RestrictedUser, bustest.RestrictedPassword, "_INBOX_recorder")
		worker, ready := identityResponderWorker(conn, &recordstore.IdentitySigner{
			Facts: slowFacts{}, Keys: keys, Issuer: secretstest.Issuer, Audience: secretstest.Audience, Logger: slog.New(slog.DiscardHandler)})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- worker.fn(ctx) }()
		bustest.Eventually(t, "the recorder is not ready", ready)
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("the drain of the old recorder: %v", err)
			}
			conn.Close()
		}
	}
	stop := start()

	gateway := connect(bustest.ClientUser, bustest.ClientPassword, "_INBOX_gateway")
	defer gateway.Close()
	data, err := json.Marshal(identity.Request{Subject: identity.Subject{
		Purpose: identity.PurposeJob, Tenant: "payments", ItemPath: "payments/deploy", Job: "deploy"}})
	if err != nil {
		t.Fatal(err)
	}
	loadCtx, stopLoad := context.WithCancel(context.Background())
	var answered atomic.Int64
	var load sync.WaitGroup
	for range 24 {
		load.Go(func() {
			for loadCtx.Err() == nil {
				msg, err := gateway.Request(bus.LedgerIdentitySubject("core", bus.IdentityKindCell), data, 15*time.Second)
				if err != nil {
					t.Errorf("a request of the rollout: %v", err)
					return
				}
				reply, err := identity.DecodeReply(msg.Data)
				if err != nil || reply.Token.Raw() == "" {
					t.Errorf("a request of the rollout got the reason %q, %v", reply.Reason, err)
					return
				}
				answered.Add(1)
			}
		})
	}
	for range 3 {
		before := answered.Load()
		bustest.Eventually(t, "the load does not run", func() bool { return answered.Load() > before+48 })
		next := start()
		stop()
		stop = next
	}
	before := answered.Load()
	bustest.Eventually(t, "the last recorder does not answer", func() bool { return answered.Load() > before+48 || t.Failed() })
	stopLoad()
	load.Wait()
	stop()
}
