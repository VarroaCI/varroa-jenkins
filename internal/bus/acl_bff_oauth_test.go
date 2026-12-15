package bus

import (
	"bufio"
	"context"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

// bffOAuthPermissions builds the bff permissions of the OAuth test from
// testdata/bff-oauth-acl.txt, the subjects that the chart renders with
// auth.mcp.oauth.enabled. The file is one flat list, so the test adds the
// present bff grants that the OAuth calls need: $JS.API.INFO, which
// CreateKeyValue sends first, and the reply inbox _INBOX_bff.>.
func bffOAuthPermissions(t *testing.T) *server.Permissions {
	t.Helper()
	f, err := os.Open("testdata/bff-oauth-acl.txt")
	if err != nil {
		t.Fatalf("open the ACL fixture: %v", err)
	}
	defer func() { _ = f.Close() }()
	seen := map[string]bool{}
	pub := []string{"$JS.API.INFO"}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		subject := sc.Text()
		if subject == "" || seen[subject] {
			continue
		}
		seen[subject] = true
		pub = append(pub, subject)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read the ACL fixture: %v", err)
	}
	if !seen[OAuthRevokedSubject] {
		t.Fatalf("the ACL fixture holds no %s", OAuthRevokedSubject)
	}
	return &server.Permissions{
		Publish:   &server.SubjectPermission{Allow: pub},
		Subscribe: &server.SubjectPermission{Allow: []string{OAuthRevokedSubject, "_INBOX_bff.>"}},
	}
}

// startBFFOAuthACLServer starts an embedded server with the bff OAuth grants
// and the KV grant form that the chart gives the operator.
func startBFFOAuthACLServer(t *testing.T) *server.Server {
	t.Helper()
	opts := &server.Options{
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
		Users: []*server.User{
			{Username: "bff", Password: "bff_pass", Permissions: bffOAuthPermissions(t)},
			{
				Username: "operator",
				Password: "op_pass",
				Permissions: &server.Permissions{
					Publish: &server.SubjectPermission{Allow: []string{
						"$JS.API.INFO",
						"$JS.API.STREAM.*.KV_mite_snapshots",
						"$JS.API.STREAM.MSG.*.KV_mite_snapshots",
						"$KV.mite_snapshots.>",
					}},
					Subscribe: &server.SubjectPermission{Allow: []string{"_INBOX_operator.>"}},
				},
			},
		},
	}
	srv, err := server.NewServer(opts)
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server did not start")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

// TestACL_BFFOAuth proves that the bff runs each OAuth store operation with
// the grants of the chart, and that the server refuses a stream delete, a
// stream purge, and a message delete of an OAuth bucket. The operator gets no
// grant on the OAuth buckets or on the revocation subject.
func TestACL_BFFOAuth(t *testing.T) {
	srv := startBFFOAuthACLServer(t)
	url := srv.ClientURL()
	bff := connectAgentACL(t, url, "bff", "bff_pass", "_INBOX_bff")
	ctx := context.Background()
	buckets := []string{OAuthFlowsBucket, OAuthGrantsBucket, OAuthClientsBucket, OAuthPendingClientsBucket}

	t.Run("store operations", func(t *testing.T) {
		for _, b := range buckets {
			if _, err := bff.EnsureKVWithLimits(b, time.Hour, 1<<20, 1024); err != nil {
				t.Fatalf("%s: create: %v", b, err)
			}
			kv, err := bff.EnsureKVWithLimits(b, 2*time.Hour, 2<<20, 1024)
			if err != nil {
				t.Fatalf("%s: update: %v", b, err)
			}
			rev, err := kv.CreateContext(ctx, "grant.aa.x", []byte("1"))
			if err != nil {
				t.Fatalf("%s: create a key: %v", b, err)
			}
			rev, err = kv.UpdateContext(ctx, "grant.aa.x", []byte("2"), rev)
			if err != nil {
				t.Fatalf("%s: update at a revision: %v", b, err)
			}
			if v, got, err := kv.EntryFromLeader(ctx, "grant.aa.x"); err != nil || string(v) != "2" || got != rev {
				t.Fatalf("%s: leader read = %q, %d, %v", b, v, got, err)
			}
			if v, err := kv.Get("grant.aa.x"); err != nil || string(v) != "2" {
				t.Fatalf("%s: direct get = %q, %v", b, v, err)
			}
			if es, err := kv.EntriesMatching(ctx, "grant.aa.*"); err != nil || len(es) != 1 {
				t.Fatalf("%s: scan = %+v, %v", b, es, err)
			}
			if n, err := kv.Count(ctx); err != nil || n != 1 {
				t.Fatalf("%s: count = %d, %v", b, n, err)
			}
			if err := kv.DeleteContext(ctx, "grant.aa.x", rev); err != nil {
				t.Fatalf("%s: delete at a revision: %v", b, err)
			}
			if _, err := kv.CreateContext(ctx, "grant.aa.x", []byte("3")); err != nil {
				t.Fatalf("%s: create over a delete marker: %v", b, err)
			}
		}
		if err := bff.NATSConn().Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		if n := bff.permissionViolations.Load(); n != 0 {
			t.Fatalf("the bff got %d permission violations; want 0", n)
		}
	})

	t.Run("revocation subject", func(t *testing.T) {
		got := make(chan []byte, 1)
		sub, err := bff.Subscribe(OAuthRevokedSubject, func(m *nats.Msg) { got <- m.Data })
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		defer func() { _ = sub.Unsubscribe() }()
		if err := bff.NATSConn().Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
		if err := bff.Publish(OAuthRevokedSubject, []byte(`{"grantId":"x"}`)); err != nil {
			t.Fatalf("publish: %v", err)
		}
		select {
		case data := <-got:
			if string(data) != `{"grantId":"x"}` {
				t.Fatalf("received %q", data)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the bff received no revocation")
		}
	})

	t.Run("stream delete, purge, and message delete are refused", func(t *testing.T) {
		const stream = "KV_" + OAuthGrantsBucket
		// PurgeStream drops the per-call options, so the context sets the wait.
		js, err := bff.NATSConn().JetStream(nats.MaxWait(time.Second))
		if err != nil {
			t.Fatalf("jetstream: %v", err)
		}
		kv, err := bff.EnsureKVWithLimits(OAuthGrantsBucket, 2*time.Hour, 2<<20, 1024)
		if err != nil {
			t.Fatalf("ensure: %v", err)
		}
		before, err := kv.Count(ctx)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		violations := bff.permissionViolations.Load()
		if err := js.DeleteStream(stream); err == nil {
			t.Fatal("the bff deleted the grants stream")
		}
		if err := js.PurgeStream(stream); err == nil {
			t.Fatal("the bff purged the grants stream")
		}
		if err := js.DeleteMsg(stream, 1); err == nil {
			t.Fatal("the bff deleted a message of the grants stream")
		}
		bustest.Eventually(t, "the server reported no permission violation for the refused calls", func() bool {
			return bff.permissionViolations.Load() >= violations+3
		})
		after, err := kv.Count(ctx)
		if err != nil || after != before {
			t.Fatalf("count after the refused calls = %d, %v; want %d", after, err, before)
		}
	})

	t.Run("the operator has no OAuth grant", func(t *testing.T) {
		op := connectAgentACL(t, url, "operator", "op_pass", "_INBOX_operator")
		if _, err := op.JetStream().StreamInfo("KV_"+OAuthGrantsBucket, nats.MaxWait(time.Second)); err == nil {
			t.Fatal("the operator read the grants stream")
		}
		nc, denied := asyncDenial(t, url, "operator", "op_pass")
		if _, err := nc.Subscribe(OAuthRevokedSubject, func(*nats.Msg) {}); err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		_ = nc.Flush()
		bustest.Eventually(t, "the operator subscribed to the revocation subject", func() bool {
			return denied() != nil
		})
	})
}
