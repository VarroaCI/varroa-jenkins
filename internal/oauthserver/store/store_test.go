package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// TestStore runs one group of store tests. Each group starts its own embedded
// server, so the bucket counts and the records of one group never reach
// another group.
func TestStore(t *testing.T) {
	t.Run("admission", testAdmission)
	t.Run("grants", testGrants)
	t.Run("commit", testCommit)
	t.Run("revoke", testRevoke)
	t.Run("clients", testClients)
	t.Run("flows", testFlows)
	t.Run("managers-read", testManagersRead)
	t.Run("managers-write", testManagersWrite)
	t.Run("wildcard-keys", testWildcardKeys)
}

// startServer starts an embedded NATS server with JetStream. It shuts the
// server down when the test ends.
func startServer(t *testing.T) *server.Server {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

// newTestStore starts a server, connects to it, and creates the store on it.
// The connection closes before the server shuts down.
func newTestStore(t *testing.T, cfg Config) (*Store, *server.Server) {
	t.Helper()
	srv := startServer(t)
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	s, err := New(conn, cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return s, srv
}

// syncBuf is a log sink that tests read after the code under test returns.
// The store logs from more than one goroutine.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, nil))
}

// testNow is the clock of the test records. It has no monotonic reading, so a
// JSON round trip keeps it.
func testNow() time.Time { return time.Now().UTC().Truncate(time.Second) }

// testGrant builds a grant record that CreateGrantHeld accepts. The owner
// hash fixes the first 16 characters of the ID; n fixes the rest.
func testGrant(owner, uid string, n int) *GrantRecord {
	now := testNow()
	return &GrantRecord{
		Grant: goidc.Grant{
			ID:        fmt.Sprintf("%s%016x", Owner16(owner), n),
			CreatedAt: int(now.Unix()),
			Subject:   "subject-" + uid,
			ClientID:  "client-a",
			Scopes:    "mcp:read",
		},
		Owner:     owner,
		OwnerKind: "user",
		UserRef:   "users/" + uid,
		UserUID:   uid,
		Client: Snapshot{ID: "client-a", Name: "Client A", Kind: "dynamic", IDHost: "example.com",
			RedirectURI: "https://app.example.com/cb", GrantTypes: []string{"authorization_code", "refresh_token"}},
		Identity:          Identity{Sub: "subject-" + uid, PreferredUsername: "user-" + uid},
		CreatedAt:         now,
		AbsoluteExpiresAt: now.Add(time.Hour),
	}
}

// createTestGrant creates rec as the callback does: it holds the grants
// mutex, creates the grant, and releases the mutex. It fails the test on
// any error.
func createTestGrant(t *testing.T, s *Store, rec *GrantRecord) *Tx {
	t.Helper()
	ctx := context.Background()
	tx := &Tx{Route: "callback"}
	release, err := s.HoldGrants(ctx, tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := s.CreateGrantHeld(ctx, tx, rec); err != nil {
		t.Fatalf("create grant %s: %v", rec.Grant.ID, err)
	}
	return tx
}

// jsOf returns a JetStream context of a plain client of srv, for checks that
// read the stream configuration.
func jsOf(t *testing.T, srv *server.Server) nats.JetStreamContext {
	t.Helper()
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := nc.JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	return js
}

// testAdmission checks the admission counts, the size limit, the stream
// limits of the four buckets, the owner count, and the 90 percent level.
func testAdmission(t *testing.T) {
	ctx := context.Background()

	t.Run("count reached refuses", func(t *testing.T) {
		s, _ := newTestStore(t, Config{Counts: Counts{Flows: 2, Grants: 1, Clients: 1, Pending: 2}})
		// The clients move holds the grants mutex while the grants count is 0.
		tx := &Tx{Route: "callback"}
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_one", ClientName: "one"}); err != nil {
			t.Fatalf("first move: %v", err)
		}
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_two", ClientName: "two"}); err != ErrFull {
			t.Fatalf("move at the clients count = %v; want ErrFull", err)
		}
		release()

		createTestGrant(t, s, testGrant("user:alice", "1", 1))
		if _, err := s.HoldGrants(ctx, &Tx{Route: "callback"}); err != ErrFull {
			t.Fatalf("hold grants at the grants count = %v; want ErrFull", err)
		}

		for i := 0; i < 2; i++ {
			if err := s.CreatePending(ctx, &ClientRecord{ClientID: fmt.Sprintf("dcr_p%d", i)}); err != nil {
				t.Fatalf("pending %d: %v", i, err)
			}
		}
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_p2"}); err != ErrFull {
			t.Fatalf("pending at the pending count = %v; want ErrFull", err)
		}

		if err := s.CreateCode(ctx, Hash32("code-a"), "a"); err != nil {
			t.Fatalf("code a: %v", err)
		}
		if err := s.CreateCode(ctx, Hash32("code-b"), "b"); err != nil {
			t.Fatalf("code b: %v", err)
		}
		if err := s.CreateCode(ctx, Hash32("code-c"), "c"); err != ErrFull {
			t.Fatalf("code at the flows count = %v; want ErrFull", err)
		}
	})

	t.Run("update at revision zero is refused and creates nothing", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		const key = "grant.aaaaaaaaaaaaaaaa.bbbbbbbbbbbbbbbb"
		if _, err := s.update(ctx, s.grants, key, []byte("{}"), 0); err != ErrConflict {
			t.Fatalf("update at revision zero = %v; want ErrConflict", err)
		}
		if v, _, err := s.grants.kv.EntryFromLeader(ctx, key); err != nil || v != nil {
			t.Fatalf("key after a refused update = %q, %v; want no key", v, err)
		}
	})

	t.Run("creates compete for the last place", func(t *testing.T) {
		s, _ := newTestStore(t, Config{Counts: Counts{Flows: 1}})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = s.CreateCode(ctx, Hash32(fmt.Sprintf("code-%d", i)), "grant")
			}(i)
		}
		wg.Wait()
		ok, full := 0, 0
		for _, err := range errs {
			switch err {
			case nil:
				ok++
			case ErrFull:
				full++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if ok != 1 || full != 1 {
			t.Fatalf("two creates for the last place: %d succeeded and %d were full; want 1 and 1", ok, full)
		}
	})

	t.Run("value at the limit is refused and logged", func(t *testing.T) {
		var buf syncBuf
		s, _ := newTestStore(t, Config{Logger: newLogger(&buf)})
		limit := 16 << 10
		if err := s.CreateRequest(ctx, "over", bytes.Repeat([]byte("a"), limit-writeHeaderMax)); err != ErrTooLarge {
			t.Fatalf("value at the limit = %v; want ErrTooLarge", err)
		}
		if !bytes.Contains([]byte(buf.String()), []byte("bucket=varroa_oauth_flows")) {
			t.Fatalf("refused write is not logged with its bucket: %q", buf.String())
		}
		if err := s.CreateRequest(ctx, "under", bytes.Repeat([]byte("a"), limit-writeHeaderMax-1)); err != nil {
			t.Fatalf("value under the limit: %v", err)
		}
	})

	t.Run("owner count filters", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		now := time.Now()
		live := testGrant("user:alice", "1", 1)
		revoked := testGrant("user:alice", "1", 2)
		revoked.Grant.RevokedAt = int(now.Unix())
		expired := testGrant("user:alice", "1", 3)
		expired.AbsoluteExpiresAt = now.Add(-time.Hour)
		otherUID := testGrant("user:alice", "2", 4)
		ldap := testGrant("user:alice", "", 5)
		ldap.OwnerKind = "ldap"
		otherOwner := testGrant("user:bob", "1", 6)
		for _, rec := range []*GrantRecord{live, revoked, expired, otherUID, ldap, otherOwner} {
			createTestGrant(t, s, rec)
		}
		alice := Owner16("user:alice")
		cases := []struct {
			name, owner, uid, kind string
			want                   int
		}{
			{"live grant of the uid", alice, "1", "user", 1},
			{"grant of another uid", alice, "2", "user", 1},
			{"ldap grant with the ldap kind", alice, "", "ldap", 1},
			{"ldap grant without the ldap kind", alice, "", "user", 0},
			{"grant of another owner", Owner16("user:bob"), "1", "user", 1},
			{"unknown owner", Owner16("user:carol"), "1", "user", 0},
		}
		for _, c := range cases {
			got, err := s.OwnerCount(ctx, c.owner, c.uid, c.kind, now)
			if err != nil || got != c.want {
				t.Fatalf("OwnerCount %s = %d, %v; want %d", c.name, got, err, c.want)
			}
		}
	})

	t.Run("a failed scan never counts", func(t *testing.T) {
		s, srv := newTestStore(t, Config{})
		createTestGrant(t, s, testGrant("user:alice", "1", 1))
		srv.Shutdown()
		cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		n, err := s.OwnerCount(cctx, Owner16("user:alice"), "1", "user", time.Now())
		if err == nil || n != 0 {
			t.Fatalf("OwnerCount on a stopped server = %d, %v; want 0 and an error", n, err)
		}
	})

	t.Run("four buckets have their limits", func(t *testing.T) {
		_, srv := newTestStore(t, Config{RefreshIdleTTL: 2 * time.Hour})
		js := jsOf(t, srv)
		want := []struct {
			bucket   string
			maxAge   time.Duration
			maxBytes int64
			maxMsg   int32
		}{
			{bus.OAuthFlowsBucket, 10 * time.Minute, 256 << 20, 16 << 10},
			{bus.OAuthGrantsBucket, 2 * time.Hour, 1 << 30, 20 << 10},
			{bus.OAuthClientsBucket, 720 * time.Hour, 256 << 20, 24 << 10},
			{bus.OAuthPendingClientsBucket, 24 * time.Hour, 64 << 20, 24 << 10},
		}
		for _, w := range want {
			si, err := js.StreamInfo("KV_" + w.bucket)
			if err != nil {
				t.Fatalf("stream info of %s: %v", w.bucket, err)
			}
			c := si.Config
			if c.MaxAge != w.maxAge || c.MaxBytes != w.maxBytes || c.MaxMsgSize != w.maxMsg ||
				c.MaxMsgsPerSubject != 1 || c.Storage != nats.FileStorage {
				t.Fatalf("%s limits = age %v, bytes %d, value %d, per subject %d, storage %v; want age %v, bytes %d, value %d, per subject 1, file",
					w.bucket, c.MaxAge, c.MaxBytes, c.MaxMsgSize, c.MaxMsgsPerSubject, c.Storage, w.maxAge, w.maxBytes, w.maxMsg)
			}
		}
	})

	t.Run("admission counts are 90 percent of the bytes", func(t *testing.T) {
		cases := []struct {
			name     string
			maxBytes float64
			maxValue float64
			want     uint64
		}{
			{"flows", 256 << 20, 16 << 10, flowsAdmission},
			{"grants", 1 << 30, 20 << 10, grantsAdmission},
			{"clients", 256 << 20, 24 << 10, clientsAdmission},
			{"pending", 64 << 20, 24 << 10, pendingAdmission},
		}
		for _, c := range cases {
			got := uint64(0.9 * c.maxBytes / (c.maxValue + 256))
			if got != c.want {
				t.Fatalf("%s admission from the formula = %d; want %d", c.name, got, c.want)
			}
		}
	})

	t.Run("replacements at the 90 percent level succeed", func(t *testing.T) {
		srv := startServer(t)
		conn, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(conn.Close)
		maxValue := 20 << 10
		kv, err := conn.EnsureKVWithLimits("scale", time.Hour, int64(100*(maxValue+256)), int32(maxValue))
		if err != nil {
			t.Fatalf("ensure scale bucket: %v", err)
		}
		const records = 90
		revs := make([]uint64, records)
		for i := range revs {
			rev, err := kv.CreateContext(ctx, fmt.Sprintf("k%03d", i), bytes.Repeat([]byte("a"), 100))
			if err != nil {
				t.Fatalf("create %d: %v", i, err)
			}
			revs[i] = rev
		}
		size := maxValue - writeHeaderMax - 1
		for round := 0; round < 3; round++ {
			errs := make([]error, records)
			var wg sync.WaitGroup
			for i := range records {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					rev, err := kv.UpdateContext(ctx, fmt.Sprintf("k%03d", i), bytes.Repeat([]byte("b"), size), revs[i])
					revs[i] = rev
					errs[i] = err
				}(i)
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("round %d replacement %d: %v", round, i, err)
				}
			}
		}
	})
}
