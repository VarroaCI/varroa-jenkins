package cache

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
)

func object(kind, ns, name string, spec map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": kind, "metadata": meta, "spec": spec,
	}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func TestCacheSnapshotAndChanged(t *testing.T) {
	taskSpec := map[string]any{
		"tenantRef": map[string]any{"name": "tenant-a"},
		"limits":    map[string]any{"timeout": "45m", "cpu": "500m"},
	}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvrAgentTasks: "AgentTaskList", gvrTenants: "TenantList"},
		object("Tenant", "", "tenant-a", map[string]any{"namespaces": []any{"ns-a"}, "pipelines": map[string]any{}}),
		object("AgentTask", "ns-a", "review", taskSpec),
		// The cache leaves out an object that does not decode.
		object("AgentTask", "ns-a", "broken", map[string]any{"image": int64(7)}),
	)
	c := New(dyn, 5, nil)
	if c.Synced() {
		t.Fatal("the cache is synced before Run")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "first sync", c.Synced)

	in := c.Snapshot()
	if in.MaxPerTenant != 5 || len(in.Tenants) != 1 || len(in.Tasks) != 1 {
		t.Fatalf("snapshot = %d tenants, %d tasks, limit %d; want 1, 1, 5", len(in.Tenants), len(in.Tasks), in.MaxPerTenant)
	}
	task, ok := accept.Resolve(in, "tenant-a", "review")
	if !ok || task.Spec.Limits.Timeout.Duration != 45*time.Minute || task.Spec.Limits.CPU.MilliValue() != 500 {
		t.Fatalf("Resolve = %+v, %v", task, ok)
	}
	task.Spec.TenantRef.Name = "other"
	if _, ok := accept.Resolve(c.Snapshot(), "tenant-a", "review"); !ok {
		t.Error("a change of a snapshot object reached the cache")
	}

	if _, err := dyn.Resource(gvrAgentTasks).Namespace("ns-a").Create(ctx, object("AgentTask", "ns-a", "fix", taskSpec), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the snapshot holds the new task", func() bool { return len(c.Snapshot().Tasks) == 2 })
	select {
	case <-c.Changed():
	case <-time.After(10 * time.Second):
		t.Fatal("no change signal")
	}
}
