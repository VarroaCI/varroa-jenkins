package oauthserver

import (
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// startNATS starts an embedded JetStream server for one test. The server
// shuts down at the end of the test.
func startNATS(t *testing.T) *server.Server {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new NATS server: %v", err)
	}
	srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS server not ready")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

// newTestStore creates the store on a new embedded server. The connection
// closes before the server shuts down.
func newTestStore(t *testing.T, cfg store.Config) *store.Store {
	t.Helper()
	st, _ := newTestStoreConn(t, cfg)
	return st
}

// newTestStoreConn is newTestStore, and it also gives the connection, so a
// test can close it in the middle of a flow.
func newTestStoreConn(t *testing.T, cfg store.Config) (*store.Store, *bus.Conn) {
	t.Helper()
	srv := startNATS(t)
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	st, err := store.New(conn, cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return st, conn
}

// newTestStores starts one embedded server and gives n stores on it. Each
// store has its own connection, so each one acts as one replica.
func newTestStores(t *testing.T, cfg store.Config, n int) []*store.Store {
	t.Helper()
	srv := startNATS(t)
	out := make([]*store.Store, 0, n)
	for range n {
		conn, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(conn.Close)
		st, err := store.New(conn, cfg)
		if err != nil {
			t.Fatalf("new store: %v", err)
		}
		out = append(out, st)
	}
	return out
}

// testConfig holds the lifetimes that the flow tests need.
func testConfig() Config {
	return Config{
		AccessTTL:      time.Hour,
		RefreshIdleTTL: 720 * time.Hour,
		RefreshMaxTTL:  2160 * time.Hour,
	}
}
