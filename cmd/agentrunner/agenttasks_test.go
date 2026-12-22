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
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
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
	st := agentstore.NewMemory(agentstore.Options{})

	dyn := fakeTaskClient()
	t.Setenv("VARROA_AGENT_TASKS", "")
	loops, err := startAgentTasks(ctx, dyn, st, &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{}}, slog.Default())
	if err != nil || len(loops) != 0 || len(dyn.Actions()) != 0 {
		t.Errorf("signal off: loops = %d, API calls = %d, error = %v", len(loops), len(dyn.Actions()), err)
	}

	t.Setenv("VARROA_AGENT_TASKS", "1")
	if loops, err = startAgentTasks(ctx, dyn, st, &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{}}, slog.Default()); err != nil || len(loops) != 1 {
		t.Errorf("signal on: loops = %d, error = %v; want 1 loop", len(loops), err)
	}
	for _, name := range []string{taskaccept.EnvMaxPerTenant, validate.EnvMaxTimeout} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "many")
			if _, err := startAgentTasks(ctx, dyn, st, &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{}}, slog.Default()); err == nil {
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
