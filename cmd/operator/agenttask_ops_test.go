package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskrelay"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

var agentTaskGVR = v1alpha1.SchemeGroupVersion.WithResource("agenttasks")

// fakeTaskCluster holds the namespaces ns-a and ns-b, and one forge credential
// in ns-a.
type fakeTaskCluster struct{ listErr error }

func (fakeTaskCluster) GetNamespace(_ context.Context, name string) (*corev1.Namespace, error) {
	if name != "ns-a" && name != "ns-b" {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, nil
}

func (f fakeTaskCluster) ListSecrets(_ context.Context, namespace, selector string) ([]map[string][]byte, error) {
	if namespace != "ns-a" || selector != v1alpha1.TenantCredentialSelector {
		return nil, f.listErr
	}
	return []map[string][]byte{{"_name": []byte("forge-push")}}, f.listErr
}

func newAgentTaskOps(t *testing.T) (agentTaskOps, *crdstore.Fake) {
	t.Helper()
	store := crdstore.NewFake()
	tenant := func(name string, pipelines *v1alpha1.TenantPipelinesSpec, namespaces ...string) *v1alpha1.Tenant {
		return &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.TenantSpec{Namespaces: namespaces, Pipelines: pipelines}}
	}
	task := func(ns, name, tenant string) *v1alpha1.AgentTask {
		return &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"owner": "gitops"}},
			Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: tenant}, Goal: "old", Model: "old"},
		}
	}
	crdstore.MustSeed(store,
		tenant("team-a", &v1alpha1.TenantPipelinesSpec{AgentNamespace: "ns-a"}, "ns-a", "ns-b", "ns-gone"),
		tenant("agent-b", &v1alpha1.TenantPipelinesSpec{AgentNamespace: "ns-b"}, "ns-a", "ns-b"),
		tenant("no-agent", &v1alpha1.TenantPipelinesSpec{}, "ns-a"),
		tenant("plain", nil, "ns-a"),
		task("ns-a", "review", "team-a"), task("ns-a", "foreign", "team-b"), task("ns-x", "outside", "team-a"),
	)
	return agentTaskOps{store: store, cluster: fakeTaskCluster{}, logger: slog.New(slog.DiscardHandler)}, store
}

func taskOwner(context.Context, string) (context.Context, func(), bool) {
	return context.Background(), func() {}, true
}

func taskReply(t *testing.T, data []byte) taskapi.Reply {
	t.Helper()
	var r taskapi.Reply
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("reply %q: %v", data, err)
	}
	return r
}

func applyTask(t *testing.T, ops agentTaskOps, req taskapi.ApplyRequest) taskapi.Reply {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return taskReply(t, handleAgentTaskApply(context.Background(), ops, taskOwner, data))
}

func deleteTask(t *testing.T, ops agentTaskOps, tenant, ns, name string) taskapi.Reply {
	t.Helper()
	data, err := json.Marshal(taskapi.DeleteRequest{Tenant: tenant, Namespace: ns, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return taskReply(t, handleAgentTaskDelete(context.Background(), ops, taskOwner, data))
}

func getTask(t *testing.T, store *crdstore.Fake, ns, name string) *v1alpha1.AgentTask {
	t.Helper()
	obj, err := crdstore.Get[v1alpha1.AgentTask](context.Background(), store, name, ns)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// TestAgentTaskApplySetsTheTenant proves that the Tenant of the request wins over
// a tenantRef in the spec.
func TestAgentTaskApplySetsTheTenant(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	spec := v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: "team-b"}, Goal: "new"}
	if r := applyTask(t, ops, taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-b", Name: "triage", Spec: spec, Create: true}); !r.OK {
		t.Fatalf("reply = %+v", r)
	}
	if got := getTask(t, store, "ns-b", "triage"); got == nil || got.Spec.TenantRef.Name != "team-a" || got.Spec.Goal != "new" {
		t.Errorf("task = %+v", got)
	}
}

// TestAgentTaskUpdateReplacesTheSpec proves that an update replaces the whole
// spec and keeps the metadata.
func TestAgentTaskUpdateReplacesTheSpec(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	if r := applyTask(t, ops, taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "review", Spec: v1alpha1.AgentTaskSpec{Goal: "new"}}); !r.OK {
		t.Fatalf("reply = %+v", r)
	}
	got := getTask(t, store, "ns-a", "review")
	if got.Spec.Goal != "new" || got.Spec.Model != "" || got.Spec.TenantRef.Name != "team-a" || got.Labels["owner"] != "gitops" {
		t.Errorf("task = %+v", got)
	}
}

func TestAgentTaskApplyRefusals(t *testing.T) {
	forge := []v1alpha1.AgentTaskReach{
		{Host: "one.example.com"},
		{Host: "two.example.com", Credential: &v1alpha1.AgentTaskReachCredential{SecretRef: &v1alpha1.AgentTaskSecretRef{Name: "forge-push", Key: "password"}}},
	}
	for _, tc := range []struct {
		name string
		req  taskapi.ApplyRequest
		code string
		text string
	}{
		{"no tenant", taskapi.ApplyRequest{Tenant: "absent", Namespace: "ns-a", Name: "x", Create: true}, taskapi.CodeTenant, `"absent"`},
		{"no pipelines", taskapi.ApplyRequest{Tenant: "plain", Namespace: "ns-a", Name: "x", Create: true}, taskapi.CodeTenant, `"plain"`},
		{"foreign namespace", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-x", Name: "x", Create: true}, taskapi.CodeNamespace, "does not list"},
		{"absent namespace", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-gone", Name: "x", Create: true}, taskapi.CodeNamespace, "does not exist"},
		{"create of an own task", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "review", Create: true}, taskapi.CodeExists, "already holds"},
		{"create over another Tenant", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "foreign", Create: true}, taskapi.CodeExists, "already holds"},
		{"update of an absent task", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "none"}, taskapi.CodeNotFound, `"none"`},
		{"update of another Tenant", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "foreign"}, taskapi.CodeNotFound, `"foreign"`},
		{"update outside the Tenant", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-x", Name: "outside"}, taskapi.CodeNamespace, "does not list"},
		{"forge credential", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "x", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: forge}},
			taskapi.CodeInvalid, `reach[1].credential: the reach entry "two.example.com"`},
		{"forge credential, task in another namespace", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-b", Name: "x", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: forge}},
			taskapi.CodeInvalid, `the Secret "forge-push"`},
		{"credential without an agent namespace", taskapi.ApplyRequest{Tenant: "no-agent", Namespace: "ns-a", Name: "x", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: forge}},
			taskapi.CodeInvalid, "the Tenant has no agent namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops, store := newAgentTaskOps(t)
			if r := applyTask(t, ops, tc.req); r.OK || r.Code != tc.code || !strings.Contains(r.Error, tc.text) {
				t.Errorf("reply = %+v, want %s with %q", r, tc.code, tc.text)
			}
			if got := getTask(t, store, "ns-a", "foreign"); got.Spec.Goal != "old" || got.Spec.TenantRef.Name != "team-b" {
				t.Errorf("the task of another Tenant changed: %+v", got.Spec)
			}
			if tc.req.Name == "x" && getTask(t, store, tc.req.Namespace, "x") != nil {
				t.Error("a refused create wrote an object")
			}
		})
	}
}

// TestAgentTaskReachSecretIsInTheAgentNamespace proves that a forge credential in
// the task namespace does not block a reach Secret of the same name in the agent
// namespace, and that a spec with no credential needs no agent namespace.
func TestAgentTaskReachSecretIsInTheAgentNamespace(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	reach := []v1alpha1.AgentTaskReach{{
		Host: "one.example.com", Credential: &v1alpha1.AgentTaskReachCredential{SecretRef: &v1alpha1.AgentTaskSecretRef{Name: "forge-push", Key: "password"}},
	}}
	for _, req := range []taskapi.ApplyRequest{
		{Tenant: "agent-b", Namespace: "ns-a", Name: "x", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: reach}},
		{Tenant: "agent-b", Namespace: "ns-b", Name: "z", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: reach}},
		{Tenant: "no-agent", Namespace: "ns-a", Name: "y", Create: true, Spec: v1alpha1.AgentTaskSpec{Reach: []v1alpha1.AgentTaskReach{{Host: "one.example.com"}}}},
	} {
		if r := applyTask(t, ops, req); !r.OK || getTask(t, store, req.Namespace, req.Name) == nil {
			t.Errorf("%s = %+v, want a write", req.Tenant, r)
		}
	}
}

// TestApplyRefusesBuildCredential proves that a write names only a declaration for
// tasks, and that such a write needs no Secret and no agent namespace.
func TestApplyRefusesBuildCredential(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	ops.cluster = noSecretList{ops.cluster}
	tenant, err := crdstore.Get[v1alpha1.Tenant](t.Context(), store, "no-agent", "")
	if err != nil {
		t.Fatal(err)
	}
	tenant.Spec.Pipelines.Secrets = &v1alpha1.TenantSecretsSpec{Credentials: []v1alpha1.EngineCredential{
		{ID: "model", Kind: v1alpha1.EngineCredentialSecretText, Use: v1alpha1.EngineCredentialUseAgentTask},
		{ID: "build", Kind: v1alpha1.EngineCredentialSecretText, Use: v1alpha1.EngineCredentialUsePipeline},
	}}
	if err := crdstore.Update(t.Context(), store, tenant); err != nil {
		t.Fatal(err)
	}
	apply := func(id string) taskapi.Reply {
		return applyTask(t, ops, taskapi.ApplyRequest{Tenant: "no-agent", Namespace: "ns-a", Name: id, Create: true, Spec: v1alpha1.AgentTaskSpec{
			Reach: []v1alpha1.AgentTaskReach{{Host: "one.example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: id}}}}})
	}
	for id, text := range map[string]string{"build": "the declaration is for pipelines", "absent": "no declaration with this id"} {
		if r := apply(id); r.OK || r.Code != taskapi.CodeInvalid || !strings.Contains(r.Error, "reach[0].credential.engineCredential: ") ||
			!strings.Contains(r.Error, text) || getTask(t, store, "ns-a", id) != nil {
			t.Errorf("%s = %+v, want a refusal with %q", id, r, text)
		}
	}
	if r := apply("model"); !r.OK || getTask(t, store, "ns-a", "model").Spec.Reach[0].Credential.EngineCredential != "model" {
		t.Errorf("reply = %+v, want a write", r)
	}
}

// noSecretList is a cluster with no list of Secrets.
type noSecretList struct{ agentTaskCluster }

func (noSecretList) ListSecrets(context.Context, string, string) ([]map[string][]byte, error) {
	return nil, errors.New("not expected")
}

// TestAgentTaskConcurrentDelete proves that a delete succeeds when another
// delete removes the object after the read. The backend reports no error for an
// object that is gone.
func TestAgentTaskConcurrentDelete(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	raced := false
	store.SetAfterGet(agentTaskGVR, func(ns, name string) {
		if raced {
			return
		}
		raced = true
		if err := crdstore.Delete[v1alpha1.AgentTask](context.Background(), store, name, ns); err != nil {
			t.Error(err)
		}
	})
	if r := deleteTask(t, ops, "team-a", "ns-a", "review"); !raced || !r.OK || r.Code != "" {
		t.Errorf("raced = %v, reply = %+v, want a success", raced, r)
	}
}

// TestAgentTaskApplyFaults proves that a refusal of the API server names its
// field, and that another fault keeps its cause out of the reply.
func TestAgentTaskApplyFaults(t *testing.T) {
	req := taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "x", Create: true}
	ops, store := newAgentTaskOps(t)
	store.FailNext("create", agentTaskGVR, apierrors.NewBadRequest("spec.command: Required value"))
	if r := applyTask(t, ops, req); r.Code != taskapi.CodeInvalid || r.Error != "spec.command: Required value" {
		t.Errorf("reply = %+v, want the message of the API server", r)
	}
	store.FailNext("create", agentTaskGVR, errors.New("etcd secret detail"))
	if r := applyTask(t, ops, req); r.Code != taskapi.CodeInternal || strings.Contains(r.Error, "etcd") {
		t.Errorf("reply = %+v, want an internal fault with no cause", r)
	}
}

func TestAgentTaskDelete(t *testing.T) {
	ops, store := newAgentTaskOps(t)
	for _, tc := range []struct{ tenant, ns, name, code string }{
		{"absent", "ns-a", "review", taskapi.CodeTenant},
		{"plain", "ns-a", "review", taskapi.CodeTenant},
		{"team-a", "ns-x", "outside", taskapi.CodeNamespace},
		{"team-a", "ns-a", "foreign", taskapi.CodeNotFound},
		{"team-a", "ns-a", "none", taskapi.CodeNotFound},
	} {
		if r := deleteTask(t, ops, tc.tenant, tc.ns, tc.name); r.OK || r.Code != tc.code {
			t.Errorf("delete %+v = %+v", tc, r)
		}
	}
	for _, key := range [][2]string{{"ns-a", "review"}, {"ns-x", "outside"}, {"ns-a", "foreign"}} {
		if getTask(t, store, key[0], key[1]) == nil {
			t.Errorf("a refused delete removed %v", key)
		}
	}
	// A status write between the read and the delete does not stop the delete.
	writes := 0
	store.SetAfterGet(agentTaskGVR, func(ns, name string) {
		if writes++; writes == 1 {
			if err := store.PatchObjectStatus(context.Background(), agentTaskGVR, ns, name, map[string]any{"observedGeneration": int64(1)}); err != nil {
				t.Error(err)
			}
		}
	})
	if r := deleteTask(t, ops, "team-a", "ns-a", "review"); !r.OK {
		t.Fatalf("delete = %+v", r)
	}
	store.SetAfterGet(agentTaskGVR, nil)
	if writes != 2 || getTask(t, store, "ns-a", "review") != nil {
		t.Errorf("reads = %d, want 2 and no object", writes)
	}
}

func TestAgentTaskRequestThatDoesNotDecode(t *testing.T) {
	ops, _ := newAgentTaskOps(t)
	for name, handle := range map[string]func(context.Context, agentTaskOps, shardEnterer, []byte) []byte{
		"apply": handleAgentTaskApply, "delete": handleAgentTaskDelete,
	} {
		if r := taskReply(t, handle(context.Background(), ops, taskOwner, []byte("{"))); r.Code != taskapi.CodeInvalid {
			t.Errorf("%s = %+v", name, r)
		}
	}
}

// TestAgentTaskRunnersOnlyOwnerReplies sends each verb through the relay. The
// replica that does not hold the shard has no object, so its reply would be a
// refusal.
func TestAgentTaskRunnersOnlyOwnerReplies(t *testing.T) {
	url := startLedgerActionNATS(t).ClientURL()
	ring := sharding.NewRing(8)
	own := ring.ShardFor(forgeops.ShardKey("team-a"))
	ops, store := newAgentTaskOps(t)
	other := agentTaskOps{store: crdstore.NewFake(), cluster: fakeTaskCluster{}, logger: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	start := func(ops agentTaskOps, held map[int]bool) {
		conn, err := bus.Connect(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		enter := ownerEnter(held, ring)
		for verb, handle := range map[string]func(context.Context, agentTaskOps, shardEnterer, []byte) []byte{
			taskapi.VerbApply: handleAgentTaskApply, taskapi.VerbDelete: handleAgentTaskDelete,
		} {
			r := &agentTaskRunner{busConn: conn, cluster: "core", verb: verb, logger: ops.logger,
				handle: func(ctx context.Context, d []byte) []byte { return handle(ctx, ops, enter, d) }}
			go func() { _ = r.Start(ctx) }()
		}
	}
	start(other, map[int]bool{(own + 1) % 8: true})
	start(ops, map[int]bool{own: true})

	conn, err := bus.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	relay := taskrelay.Relay{Conn: conn}
	// A subscription can start after the first request. An update can run twice.
	var reply taskapi.Reply
	for range 50 {
		rctx, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		reply, err = relay.Apply(rctx, "core", taskapi.ApplyRequest{Tenant: "team-a", Namespace: "ns-a", Name: "review", Spec: v1alpha1.AgentTaskSpec{Goal: "new"}})
		stop()
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || !reply.OK || getTask(t, store, "ns-a", "review").Spec.Goal != "new" {
		t.Fatalf("apply = %+v, %v", reply, err)
	}
	for range 50 {
		rctx, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		reply, err = relay.Delete(rctx, "core", taskapi.DeleteRequest{Tenant: "team-a", Namespace: "ns-a", Name: "none"})
		stop()
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || reply.Code != taskapi.CodeNotFound {
		t.Fatalf("delete = %+v, %v", reply, err)
	}
}

// sentTaskStates records each AgentTasksState that an operator sends to its cells.
type sentTaskStates struct{ got []bool }

func (*sentTaskStates) ConnEpoch(string, string) (int64, bool) { return 1, true }

func (s *sentTaskStates) OfferAgentTasksState(_, _ string, enabled bool, done func(error)) {
	s.got = append(s.got, enabled)
	done(nil)
}

// TestAgentTasksStateOfTheOperator registers the sender as main does, and then reconciles
// a connected cell. The chart gives VARROA_AGENT_TASKS only to an operator with the feature
// on, so the operator of a member cluster has none. The first write of the pass fails, so
// the pass needs no cluster after the offer.
func TestAgentTasksStateOfTheOperator(t *testing.T) {
	for name, tc := range map[string]struct {
		signal string
		want   bool
	}{
		"A member cluster turns the feature off for its cells": {"", false},
		"the operator of the core cluster":                     {"1", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("VARROA_AGENT_TASKS", tc.signal)
			if tc.signal == "" {
				_ = os.Unsetenv("VARROA_AGENT_TASKS")
			}
			cell := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Namespace: "cells", Name: "ci",
				Annotations: map[string]string{"varroa.dev/force-reprovision": "now"}}}
			cell.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
			cell.Status.Phase = v1alpha1.ControllerPhaseConnected
			store := crdstore.NewFake()
			crdstore.MustSeed(store, cell)
			_, rec, gvr := reconcileTestRunner(t, store)
			store.FailNext("patchmeta", gvr, errors.New("apiserver down"))
			tr := &sentTaskStates{}
			agentTasksCells(envBool("VARROA_AGENT_TASKS", false), rec, tr, slog.New(slog.DiscardHandler))

			if _, err := rec.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "cells", Name: "ci"}}); err == nil {
				t.Fatal("the pass does not fail at its first write")
			}
			if len(tr.got) != 1 || tr.got[0] != tc.want {
				t.Errorf("the cell got %v, want one %t", tr.got, tc.want)
			}
		})
	}
}
