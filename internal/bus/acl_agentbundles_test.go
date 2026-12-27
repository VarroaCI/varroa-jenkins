package bus

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// The grants of the bundle bucket in charts/varroa/templates/nats-auth-config.yaml.
// Each user of the chart that is not in this file holds none of them.
var (
	bffBundleGrants = []string{
		"$JS.API.CONSUMER.CREATE.OBJ_varroa_agent_bundles.>",
		"$JS.API.CONSUMER.DELETE.OBJ_varroa_agent_bundles.>",
		"$JS.FC.OBJ_varroa_agent_bundles.>",
		"$JS.API.STREAM.CREATE.OBJ_varroa_agent_bundles",
		"$JS.API.STREAM.UPDATE.OBJ_varroa_agent_bundles",
		"$JS.API.STREAM.INFO.OBJ_varroa_agent_bundles",
		"$JS.API.STREAM.PURGE.OBJ_varroa_agent_bundles",
		"$JS.API.STREAM.MSG.GET.OBJ_varroa_agent_bundles",
		"$O.varroa_agent_bundles.>",
	}
	operatorBundleGrants = []string{
		"$JS.API.STREAM.INFO.OBJ_varroa_agent_bundles",
		"$JS.API.STREAM.MSG.GET.OBJ_varroa_agent_bundles",
		"$JS.API.CONSUMER.CREATE.OBJ_varroa_agent_bundles.>",
		"$JS.API.CONSUMER.DELETE.OBJ_varroa_agent_bundles.>",
		"$JS.FC.OBJ_varroa_agent_bundles.>",
	}
)

// startBundleACLServer starts a server with the bundle grants of the chart. The
// gateway, the recorder, and the agentrunner hold broad grants of the chart that
// must not reach the bucket.
func startBundleACLServer(t *testing.T) *server.Server {
	t.Helper()
	user := func(name string, pub ...string) *server.User {
		return &server.User{Username: name, Password: name + "_pass", Permissions: &server.Permissions{
			Publish:   &server.SubjectPermission{Allow: append([]string{"$JS.API.INFO"}, pub...)},
			Subscribe: &server.SubjectPermission{Allow: []string{"_INBOX_" + name + ".>"}},
		}}
	}
	srv, err := server.NewServer(&server.Options{
		Port: -1, JetStream: true, StoreDir: t.TempDir(),
		Users: []*server.User{
			user("bff", bffBundleGrants...),
			user("operator", operatorBundleGrants...),
			user("gateway", "$JS.API.STREAM.*.KV_mite_snapshots", "builds.>", "events.brood.>"),
			user("recorder", "$JS.API.STREAM.INFO.varroa_builds", "runs.>", "activity.>", "agenttasks.pipeline.>"),
			user("agentrunner", "agentsessions.>", "agenttasks.start.>", "$JS.API.STREAM.INFO.varroa_agent_tasks",
				"$JS.API.CONSUMER.CREATE.varroa_agent_tasks.>", "_INBOX_recorder.>"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server did not start")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

// TestACL_AgentBundles proves that the bff creates the bucket and writes, reads,
// and deletes an object, that the operator only reads, and that each other user
// can do nothing.
func TestACL_AgentBundles(t *testing.T) {
	url := startBundleACLServer(t).ClientURL()
	ctx := context.Background()
	cfg := ObjectStoreConfig{Bucket: AgentBundlesBucket, TTL: time.Hour, MaxBytes: 8 << 20}
	body := bytes.Repeat([]byte("bundle"), 200000)

	bff := connectAgentACL(t, url, "bff", "bff_pass", "_INBOX_bff")
	if _, err := bff.EnsureObjectStore(cfg); err != nil {
		t.Fatalf("bff creates the bucket: %v", err)
	}
	cfg.TTL = 2 * time.Hour
	store, err := bff.EnsureObjectStore(cfg)
	if err != nil {
		t.Fatalf("bff updates the bucket: %v", err)
	}
	if err := store.Put(ctx, "run", bytes.NewReader(body)); err != nil {
		t.Fatalf("bff puts: %v", err)
	}
	// A second object and its delete prove the purge grant.
	if err := store.Put(ctx, "gone", bytes.NewReader(body)); err != nil {
		t.Fatalf("bff puts: %v", err)
	}
	if err := store.Delete("gone"); err != nil {
		t.Fatalf("bff deletes: %v", err)
	}

	if names, err := store.Names(ctx); err != nil || len(names) != 1 || names[0] != "run" {
		t.Fatalf("bff lists %v, %v", names, err)
	}
	if got, err := readObject(t, store, "run"); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("bff reads %d bytes, %v", len(got), err)
	}
	if n := bff.permissionViolations.Load(); n != 0 {
		t.Fatalf("the bff needed %d denied subjects", n)
	}

	op := connectAgentACL(t, url, "operator", "operator_pass", "_INBOX_operator")
	opStore, err := op.ObjectStore(AgentBundlesBucket)
	if err != nil {
		t.Fatalf("operator binds: %v", err)
	}
	if got, err := readObject(t, opStore, "run"); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("operator reads %d bytes, %v", len(got), err)
	}
	if n := op.permissionViolations.Load(); n != 0 {
		t.Fatalf("the read of the operator needed %d denied subjects", n)
	}

	// raw connects with a short wait, because a denied request gets no answer.
	raw := func(user string) nats.JetStreamContext {
		nc, err := nats.Connect(url, nats.UserInfo(user, user+"_pass"), nats.CustomInboxPrefix("_INBOX_"+user),
			nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		js, err := nc.JetStream(nats.MaxWait(300 * time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		return js
	}
	opJS := raw("operator")
	if _, err := opJS.Publish("$O."+AgentBundlesBucket+".M.x", []byte("{}")); err == nil {
		t.Error("the operator wrote an object")
	}
	if err := opJS.PurgeStream("OBJ_" + AgentBundlesBucket); err == nil {
		t.Error("the operator purged the bucket")
	}
	if err := opJS.DeleteMsg("OBJ_"+AgentBundlesBucket, 1); err == nil {
		t.Error("the operator deleted a message")
	}
	if err := opJS.DeleteObjectStore(AgentBundlesBucket); err == nil {
		t.Error("the operator deleted the bucket")
	}
	for _, user := range []string{"gateway", "recorder", "agentrunner"} {
		js := raw(user)
		if _, err := js.CreateObjectStore(&nats.ObjectStoreConfig{Bucket: AgentBundlesBucket}); err == nil {
			t.Errorf("%s created the bucket", user)
		}
		if _, err := js.ObjectStore(AgentBundlesBucket); err == nil {
			t.Errorf("%s bound to the bucket", user)
		}
		if _, err := js.GetMsg("OBJ_"+AgentBundlesBucket, 1); err == nil {
			t.Errorf("%s read a message", user)
		}
		if _, err := js.GetMsg("OBJ_"+AgentBundlesBucket, 1, nats.DirectGet()); err == nil {
			t.Errorf("%s read a message directly", user)
		}
		if _, err := js.Publish("$O."+AgentBundlesBucket+".M.x", []byte("{}")); err == nil {
			t.Errorf("%s wrote an object", user)
		}
		if err := js.PurgeStream("OBJ_" + AgentBundlesBucket); err == nil {
			t.Errorf("%s purged the bucket", user)
		}
		if _, err := js.AddConsumer("OBJ_"+AgentBundlesBucket, &nats.ConsumerConfig{AckPolicy: nats.AckExplicitPolicy}); err == nil {
			t.Errorf("%s created a consumer", user)
		}
	}
	// The refused calls changed nothing.
	if got, err := readObject(t, store, "run"); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("the object after the refused calls: %d bytes, %v", len(got), err)
	}
}
