package bus

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

// TestEnsureStreamGrantsLoadAfterTheCreate loads the grants between a denied
// create and its update. The update then finds no stream. The caller must get the
// timeout of the create, which it can try again.
func TestEnsureStreamGrantsLoadAfterTheCreate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	options := func(port int, deny ...string) *server.Options {
		return &server.Options{
			Host: "127.0.0.1", Port: port, JetStream: true, StoreDir: dir, NoLog: true, NoSigs: true,
			Users: []*server.User{{Username: "bff", Password: "bff", Permissions: &server.Permissions{
				Publish: &server.SubjectPermission{Allow: []string{">"}, Deny: deny},
			}}},
		}
	}
	srv, err := server.NewServer(options(-1, "$JS.API.STREAM.CREATE.late"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("the NATS server is not ready")
	}
	conn, err := Connect(srv.ClientURL(), Config{Username: "bff", Password: "bff"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)

	cfg := StreamConfig("late", 1)
	first := make(chan error, 1)
	go func() { first <- conn.EnsureStream(cfg) }()
	bustest.Eventually(t, "the server denied no create", func() bool { return conn.permissionViolations.Load() == 1 })
	if err := srv.ReloadOptions(options(srv.Addr().(*net.TCPAddr).Port)); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the first try gives %v, want the timeout of the create", err)
	}
	if err := conn.EnsureStream(cfg); err != nil {
		t.Fatalf("the second try: %v", err)
	}
}
