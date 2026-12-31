package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/factories"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig/enginekeytest"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/cache"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/config"
)

// engineRunner returns the surroundings of a Tenant agent session, and a function
// that runs one session of the agent triage to its end.
func engineRunner(t *testing.T, enabled bool) (*enginekeytest.Fixture, func() (agent.SessionState, string)) {
	t.Helper()
	object := func(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		meta := map[string]any{"name": name, "uid": name + "-uid"}
		if namespace != "" {
			meta["namespace"] = namespace
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "varroa.dev/v1alpha1", "kind": kind, "metadata": meta, "spec": spec}}
	}
	f := enginekeytest.New(t, map[schema.GroupVersionResource]string{
		v1alpha1.SchemeGroupVersion.WithResource("tenants"):        "TenantList",
		v1alpha1.SchemeGroupVersion.WithResource("tenantagents"):   "TenantAgentList",
		v1alpha1.SchemeGroupVersion.WithResource("catalogsources"): "CatalogSourceList",
	}, object("Tenant", "", "payments", map[string]any{"namespaces": []any{"ns-a"}, "pipelines": map[string]any{"agentNamespace": "ns-a"}}),
		object("TenantAgent", "ns-a", "triage", map[string]any{"tenantRef": map[string]any{"name": "payments"}, "dataSharing": "logs"}))
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
	}))
	t.Cleanup(mcp.Close)

	objs := cache.New(f.Dyn, "varroa-system", f.Logger)
	go objs.Run(t.Context())
	bustest.Eventually(t, "the object cache did not sync", objs.Synced)
	engine := modelKeySource(t.Context(), enabled, f.Dyn, f.Conn, enginekeytest.Cluster)
	if engine != nil {
		engine.Open = f.Open
		bustest.Eventually(t, "the engine cache did not sync", func() bool { _, known := engine.Engines(); return known })
	}
	live := assistantconfig.NewLive()
	go func() {
		_ = assistantconfig.Watch(t.Context(), f.Dyn, live, factories.DefaultFactories(), t.TempDir(), engine, f.Logger)
	}()
	<-live.Synced()
	d := &runnerDeps{
		cfg:  config.Config{BFFURL: mcp.URL, Cluster: enginekeytest.Cluster, PodName: "me"},
		live: live, objs: objs, key: []byte(strings.Repeat("k", 32)), conn: f.Conn, logger: f.Logger,
		spent: func(context.Context, string, time.Time) (int64, error) { return 0, nil },
	}
	return f, func() (agent.SessionState, string) {
		t.Helper()
		sess := f.Start(t, agent.Session{Kind: agent.KindTenantAgent, Principal: "agent:ns-a/payments/triage", Tenant: "payments",
			Trigger: "run.failed", Context: map[string]any{"tenantagent": map[string]any{"uid": "triage-uid"}}})
		d.runSession(t.Context(), f.Store, sess, loop.TriggerStart)
		return f.Ended(t, sess.ID)
	}
}

func TestSessionWithEngineKey(t *testing.T) {
	f, run := engineRunner(t, true)
	if state, message := run(); state != agent.StateCompleted {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 1)
}

func TestAssistantWithFeatureOff(t *testing.T) {
	f, run := engineRunner(t, false)
	if state, message := run(); state != agent.StateFailed || message != enginekeytest.Off {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 0)
}

// TestNoSecretValueFromModelKey runs one session that the locked engine refuses and
// one session with a model answer.
func TestNoSecretValueFromModelKey(t *testing.T) {
	f, run := engineRunner(t, true)
	f.Engine.SetLocked(true)
	if state, message := run(); state != agent.StateFailed || message != enginekeytest.Locked {
		t.Fatalf("a locked engine: state %s, %q", state, message)
	}
	f.Engine.SetLocked(false)
	if state, message := run(); state != agent.StateCompleted {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 1)
	f.CheckNoValue(t)
	if n := f.Messages(bus.ActivityGlobal(enginekeytest.Cluster)); n != 0 {
		t.Errorf("the runner published %d activity events, want none", n)
	}
}

// TestTenantExistsForTheRunner reads the lookup that each Tenant agent session gets.
func TestTenantExistsForTheRunner(t *testing.T) {
	f := enginekeytest.New(t, map[schema.GroupVersionResource]string{
		v1alpha1.SchemeGroupVersion.WithResource("tenants"):        "TenantList",
		v1alpha1.SchemeGroupVersion.WithResource("tenantagents"):   "TenantAgentList",
		v1alpha1.SchemeGroupVersion.WithResource("catalogsources"): "CatalogSourceList",
	}, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": "Tenant", "metadata": map[string]any{"name": "payments"}, "spec": map[string]any{}}})
	objs := cache.New(f.Dyn, "varroa-system", f.Logger)
	lookup := tenantLookup{objs: objs}
	if lookup.TenantExists("payments") {
		t.Error("a tenant exists before the first list")
	}
	go objs.Run(t.Context())
	bustest.Eventually(t, "the object cache did not sync", objs.Synced)
	if !lookup.TenantExists("payments") || lookup.TenantExists("gone") || lookup.TenantExists("") {
		t.Error("the lookup does not agree with the Tenant objects")
	}
}
