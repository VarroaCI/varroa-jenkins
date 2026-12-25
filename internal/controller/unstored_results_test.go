package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// statusFaultClient answers fault to the next status write. When stored is
// true, the write reaches the store before the fault.
type statusFaultClient struct {
	*testClient
	fault  error
	stored bool
}

func (c *statusFaultClient) PatchControllerStatus(ctx context.Context, name, namespace, rv string, status *v1alpha1.ControllerStatus) (string, error) {
	fault := c.fault
	c.fault = nil
	if fault != nil && !c.stored {
		return "", fault
	}
	next, err := c.testClient.PatchControllerStatus(ctx, name, namespace, rv, status)
	if fault != nil && err == nil {
		return "", fault
	}
	return next, err
}

// statusFaults names each way in which a status write can fail.
var statusFaults = map[string]statusFaultClient{
	"timeout":              {fault: apierrors.NewTimeoutError("status write", 1)},
	"conflict":             {fault: apierrors.NewConflict(schema.GroupResource{Resource: "controllers"}, "mine", nil)},
	"timeout after a save": {fault: apierrors.NewTimeoutError("status write", 1), stored: true},
}

// loseWrite answers results to one pass whose status write fails.
func (s *approvedStart) loseWrite(fault statusFaultClient, results ...*mitev1.CommandResult) {
	s.t.Helper()
	fault.testClient = s.client
	s.rec.client = &fault
	s.tr.drainResults = results
	_, _ = s.rec.Reconcile(context.Background(), mineRequest)
	s.tr.drainResults = nil
	if fault.fault != nil {
		s.t.Fatal("the pass sent no status write")
	}
}

// pushVersion2 delivers the content of version-2, which adds no plugin.
func pushVersion2(t *testing.T, mode v1alpha1.ReconciliationMode) *approvedStart {
	t.Helper()
	s := newRolloutStart(t, mode)
	s.client.controllerPod = podRunning(sha256Hex([]byte(s.pluginList())))
	s.setBundle("waiting", "")
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
	s.tick()
	if mode == v1alpha1.ReconciliationModeManual {
		s.approve("reload")
		s.tick()
	}
	s.checkWave("before the result", false)
	return s
}

// TestReconcile_ApplyResultSurvivesAFailedStatusWrite pins that the apply
// result of a pass whose status write failed reaches the status in the next
// pass, with no second push, and that the next wave then starts.
func TestReconcile_ApplyResultSurvivesAFailedStatusWrite(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{v1alpha1.ReconciliationModeManual, v1alpha1.ReconciliationModeAutomatic} {
		for name, fault := range statusFaults {
			t.Run(string(mode)+" "+name, func(t *testing.T) {
				s := pushVersion2(t, mode)
				sends, history := s.tr.sends, len(s.get().Status.ApplyHistory)
				hash := s.tr.lastDesired.DesiredStateHash

				s.loseWrite(fault,
					mkDSR(false, true, true, true, "first try", "", "", "", hash),
					mkDSR(true, true, true, true, "", "", "", "", hash))
				s.tick()

				s.checkWave("after the next pass", true)
				st := s.get().Status
				if st.LastApplyResult.Hash != hash || !st.LastApplyResult.Succeeded {
					t.Errorf("lastApplyResult = %+v, want the success of %s", st.LastApplyResult, hash)
				}
				if got := len(st.ApplyHistory) - history; got != 2 {
					t.Errorf("applyHistory grew by %d, want 2", got)
				}
				if got := s.seedMessage(); got != "waiting" {
					t.Errorf("seed = %q, want the applied content", got)
				}
				if s.tr.sends != sends {
					t.Errorf("sends = %d, want %d", s.tr.sends, sends)
				}
			})
		}
	}
}

// TestReconcile_RepeatKeepsTheLastVerdict pins that equal results of one
// second are told apart: a repeat stores each of them one time and in order.
func TestReconcile_RepeatKeepsTheLastVerdict(t *testing.T) {
	for name, fault := range statusFaults {
		for order, passes := range map[string][2][]bool{
			"in one pass":               {nil, {true, false, true}},
			"after an equal stored one": {{false}, {true, false}},
		} {
			t.Run(name+" "+order, func(t *testing.T) {
				s := pushVersion2(t, v1alpha1.ReconciliationModeManual)
				history := len(s.get().Status.ApplyHistory)
				answers := func(oks []bool) (out []*mitev1.CommandResult) {
					for _, ok := range oks {
						out = append(out, mkDSR(ok, true, true, true, "", "", "", "", s.tr.lastDesired.DesiredStateHash))
					}
					return out
				}
				s.tr.drainResults = answers(passes[0])
				s.tick()
				s.loseWrite(fault, answers(passes[1])...)
				s.tick()

				want := append(slices.Clone(passes[0]), passes[1]...)
				slices.Reverse(want)
				st := s.get().Status
				added := st.ApplyHistory[:len(st.ApplyHistory)-history]
				got := make([]bool, 0, len(added))
				for _, h := range added {
					got = append(got, h.Succeeded)
				}
				if !slices.Equal(got, want) || st.LastApplyResult.Succeeded != want[0] {
					t.Errorf("history = %v, lastApplyResult = %v, want %v with the first as the last result",
						got, st.LastApplyResult.Succeeded, want)
				}
			})
		}
	}
}

// drainHookTransport runs hook inside DrainResults.
type drainHookTransport struct {
	*captureTransport
	hook func()
}

func (d *drainHookTransport) DrainResults(ns, name string) []*mitev1.CommandResult {
	d.hook()
	return d.captureTransport.DrainResults(ns, name)
}

// TestTakeCommandResults_ShardReleaseDuringTheDrain pins that a pass which
// still runs after the release of its shard keeps no result for a later pass.
func TestTakeCommandResults_ShardReleaseDuringTheDrain(t *testing.T) {
	rec := newTestReconciler(newTestClient())
	ring, held := sharding.NewRing(256), sharding.NewShardSet()
	rec.SetShardOwnership(ring, held)
	shard := ring.ShardFor("ns/mine")
	held.Add(shard)
	tr := &drainHookTransport{captureTransport: &captureTransport{drainResults: []*mitev1.CommandResult{{CommandId: "old"}}}}
	tr.hook = func() {
		held.Revoke(shard)
		rec.ForgetUnowned()
	}
	rec.miteTransport = tr
	ctx, leave, owned := rec.enterShard(context.Background(), "ns", "mine")
	if !owned {
		t.Fatal("the shard is not held")
	}
	defer leave()
	take := func(ctx context.Context) int {
		return len(rec.takeCommandResults(ctx, testController("mine", "ns", v1alpha1.ControllerPhaseConnected)))
	}
	if got := take(ctx); got != 1 {
		t.Fatalf("results of the released pass = %d, want 1", got)
	}
	tr.hook = func() { t.Error("a pass whose context ended drained the transport") }
	if got := take(ctx); got != 0 {
		t.Errorf("results after the release = %d, want 0", got)
	}

	held.Add(shard)
	tr.hook, tr.drainResults = func() {}, nil
	if got := take(context.Background()); got != 0 {
		t.Errorf("results after the shard came back = %d, want 0", got)
	}
}

// TestReconcile_RefusalSurvivesAFailedStatusWrite pins that a refused document
// is still recorded and stays out of the next-boot seed after a failed write.
func TestReconcile_RefusalSurvivesAFailedStatusWrite(t *testing.T) {
	for name, fault := range statusFaults {
		t.Run(name, func(t *testing.T) {
			s := pushVersion2(t, v1alpha1.ReconciliationModeManual)
			s.loseWrite(fault, mkDSR(false, true, true, true, "unknown key", "", "", "", s.tr.lastDesired.DesiredStateHash))
			s.tick()
			st := s.get().Status
			if st.CascRefusal == nil || st.CascRefusal.ConfigHash == "" {
				t.Errorf("cascRefusal = %+v, want the refused config.yaml", st.CascRefusal)
			}
			if !s.conditionTrue(v1alpha1.ConditionConfigApplyFailed) {
				t.Error("ConfigApplyFailed is not True")
			}
			if got := s.seedMessage(); got != "approved" {
				t.Errorf("seed = %q, want the last accepted content", got)
			}
		})
	}
}

// TestReconcile_RepeatedResultKeepsItsTime pins that a repeat carries the time
// of the first pass. A pod that started after that pass did not give the
// result, so the version does not count as applied.
func TestReconcile_RepeatedResultKeepsItsTime(t *testing.T) {
	s := pushVersion2(t, v1alpha1.ReconciliationModeManual)
	s.loseWrite(statusFaults["timeout"], mkDSR(true, true, true, true, "", "", "", "", s.tr.lastDesired.DesiredStateHash))
	hourAgo := metav1.NewTime(time.Now().Add(-time.Hour))
	s.rec.unstoredResults["ns/mine"][0].takenAt = hourAgo
	s.client.controllerPod.CreationTimestamp = metav1.NewTime(hourAgo.Add(30 * time.Minute))
	s.tick()
	s.checkWave("a later pod", false)
	if got := s.get().Status.LastApplyResult.Timestamp.Unix(); got != hourAgo.Unix() {
		t.Errorf("timestamp = %d, want %d", got, hourAgo.Unix())
	}
}

// TestReconcile_RepeatedImperativeResultCountsOnce pins that a result which a
// second pass applies again leaves one count, and so one activity event.
func TestReconcile_RepeatedImperativeResultCountsOnce(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeManual)
	mp, reader := newTestMeterProvider(t)
	s.rec.metrics = newControllerMetrics(mp)
	s.loseWrite(statusFaults["timeout"], &mitev1.CommandResult{
		CommandId: "cancel-1", Error: "not found", CommandType: mitev1.CommandTypeCancelBuild})
	s.tick()

	if got := s.get().Status.LastImperativeResult; got == nil || got.CommandID != "cancel-1" {
		t.Errorf("lastImperativeResult = %+v, want cancel-1", got)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var count int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "varroa.imperative_command.results" {
				for _, dp := range sum.DataPoints {
					count += dp.Value
				}
			}
		}
	}
	if count != 1 {
		t.Errorf("counted results = %d, want 1", count)
	}
}

// TestReconcile_RepeatedResultKeepsItsRehydrationPush pins that a repeat still
// finds the push that the first pass consumed. The result answers the second
// command of the push, and the entry carries the first.
func TestReconcile_RepeatedResultKeepsItsRehydrationPush(t *testing.T) {
	_, rec, tr, cr := newDrainingCellFixture(t)
	_ = rec.reconcileController(context.Background(), cr)
	cr.Status.Cell.Rehydration = []v1alpha1.CellRehydrationEntry{
		{Tenant: "stay", CommandID: "cmd-1", Unseeded: []string{"stay/app"}}}
	rec.rehydrationInFlight = map[string]*rehydrationPush{cr.Namespace + "/" + cr.Name: {
		CommandIDs: []string{"cmd-1", "cmd-2"}, CoveredJobPaths: []string{"stay/app"}}}
	res := mkDSR(true, true, true, true, "", "", "", "", cr.Status.DesiredStateHash)
	res.CommandId = "cmd-2"
	res.GetDesiredState().RehydrationSuccess = true

	// No pass writes a status, so each one applies the result to its own read.
	for _, pass := range []string{"first", "second", "third"} {
		tr.drainResults = nil
		if pass == "first" {
			tr.drainResults = []*mitev1.CommandResult{res}
		}
		read := cr.DeepCopy()
		_ = rec.reconcileController(context.Background(), read)
		if e := read.Status.Cell.Rehydration[0]; !e.Applied || len(e.Unseeded) != 0 {
			t.Errorf("%s pass: entry = %+v, want an applied entry with no unseeded job", pass, e)
		}
	}
}

// TestTakeCommandResults pins what ends the wait of an unstored result, and
// the bound of the kept results.
func TestTakeCommandResults(t *testing.T) {
	client := newTestClient()
	rec := newTestReconciler(client)
	tr := &captureTransport{drainResults: []*mitev1.CommandResult{{CommandId: "a"}}}
	rec.miteTransport = tr
	read := func() *v1alpha1.Controller { return testController("mine", "ns", v1alpha1.ControllerPhaseConnected) }
	take := func(cr *v1alpha1.Controller, want int) {
		t.Helper()
		if got := rec.takeCommandResults(context.Background(), cr); len(got) != want {
			t.Fatalf("results = %d, want %d", len(got), want)
		}
	}

	first := read()
	take(first, 1)
	tr.drainResults = nil
	take(first, 0)

	// A write that comes before the drain of its pass has no result in it.
	second := read()
	crdstore.MustSeed(client.store, second)
	if err := rec.writeTickStatus(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	take(second, 1)
	if err := rec.writeTickStatus(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	take(read(), 0)

	tr.drainResults = []*mitev1.CommandResult{{CommandId: "a"}}
	for i := 1; i <= maxUnstoredResults; i++ {
		take(read(), i)
	}
	take(read(), maxUnstoredResults)

	tr.drainResults = nil
	rec.forgetMite("ns", "mine")
	take(read(), 0)
}
