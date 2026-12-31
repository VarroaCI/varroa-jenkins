package main

import (
	"context"
	"log/slog"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

var taskGVR = v1alpha1.SchemeGroupVersion.WithResource("agenttasks")

func fakeTaskClient(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		taskGVR: "AgentTaskList", v1alpha1.SchemeGroupVersion.WithResource("tenants"): "TenantList",
	}, objs...)
}

// TestStartAgentTasksFollowsTheSignal proves that no loop and no informer starts
// with the signal off, and that a value that does not parse stops the start.
func TestStartAgentTasksFollowsTheSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The loops do not run here, so no store and no connection is used.
	start := func(dyn dynamic.Interface) (agentTasks, error) {
		return startAgentTasks(ctx, dyn, nil, nil, nil, &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{}}, []byte("key"), "pod-a", "core", nil, slog.Default())
	}
	dyn := fakeTaskClient()
	t.Setenv("VARROA_AGENT_TASKS", "")
	tasks, err := start(dyn)
	if err != nil || len(tasks.elected) != 0 || tasks.platform != nil || tasks.creator != nil || tasks.tokens != nil || tasks.pipeline != nil || tasks.supervisor != nil || len(dyn.Actions()) != 0 {
		t.Errorf("signal off: tasks = %+v, API calls = %d, error = %v", tasks, len(dyn.Actions()), err)
	}

	t.Setenv("VARROA_AGENT_TASKS", "1")
	if tasks, err = start(dyn); err != nil || len(tasks.elected) != 2 || tasks.platform == nil || tasks.creator == nil || tasks.tokens == nil || tasks.pipeline == nil || tasks.supervisor == nil {
		t.Errorf("signal on: tasks = %+v, error = %v; want the status loop, the cron loop, the token responder, the responder of a build, and the supervisor", tasks, err)
	} else if ready, reason := tasks.creator.SandboxReady(ctx, "tenant-a"); ready || reason != "SubstrateUnreachable" {
		t.Errorf("the start check with no operator = %t %s, want SubstrateUnreachable", ready, reason)
	}
	for _, name := range []string{taskaccept.EnvMaxPerTenant, validate.EnvMaxTimeout} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "many")
			if _, err := start(dyn); err == nil {
				t.Errorf("%s=many gave no error", name)
			}
		})
	}
}

// TestTaskWriterClearsNextFire proves that the patch removes a stored nextFire.
func TestTaskWriterClearsNextFire(t *testing.T) {
	dyn := fakeTaskClient(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": "AgentTask",
		"metadata": map[string]any{"namespace": "ns-a", "name": "review"},
		"status":   map[string]any{"nextFire": "2026-01-01T00:00:00Z", "observedGeneration": int64(1)},
	}})
	ctx := context.Background()
	task := &v1alpha1.AgentTask{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review"}}
	run := &v1alpha1.AgentTaskLastRun{ID: "r", Trigger: "cron", State: "running", At: metav1.NewTime(time.Unix(0, 0))}
	if err := (taskWriter{dyn: dyn}).WriteStatus(ctx, task, v1alpha1.AgentTaskStatus{ObservedGeneration: 2, LastRun: run}); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(taskGVR).Namespace("ns-a").Get(ctx, "review", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := unstructured.NestedFieldNoCopy(got.Object, "status", "nextFire"); ok && v != nil {
		t.Errorf("nextFire = %v, want none", v)
	}
	if id, _, _ := unstructured.NestedString(got.Object, "status", "lastRun", "id"); id != "r" {
		t.Errorf("lastRun.id = %q, want r", id)
	}
	if last := dyn.Actions()[0]; last.GetSubresource() != "status" {
		t.Errorf("the write used the subresource %q, want status", last.GetSubresource())
	}
}

// TestTenantReaderReadsTheAPI proves that the reader of a foreign start asks the API
// server at each call, and that a fault is an error.
func TestTenantReaderReadsTheAPI(t *testing.T) {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": "Tenant", "metadata": map[string]any{"name": "beta", "uid": "beta-uid"},
		"spec": map[string]any{"namespaces": []any{"ns-b"}, "pipelines": map[string]any{
			"exports": []any{map[string]any{"tasks": []any{"review"}, "callers": []any{"alpha"}}}}},
	}}
	dyn := fakeTaskClient(object)
	read := tenantReader(dyn)
	got, err := read(t.Context(), "beta")
	if err != nil || got.UID != "beta-uid" || len(got.Spec.Pipelines.Exports) != 1 || got.Spec.Pipelines.Exports[0].Tasks[0] != "review" {
		t.Fatalf("Tenant = %+v, %v", got, err)
	}
	gvr := v1alpha1.SchemeGroupVersion.WithResource("tenants")
	if err := dyn.Resource(gvr).Delete(t.Context(), "beta", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, err := read(t.Context(), "beta"); err == nil || got != nil {
		t.Errorf("after the delete: %+v, %v", got, err)
	}
}
