package triggers

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

type fakeTaskCache struct {
	in       taskaccept.Input
	unsynced bool
}

func (f *fakeTaskCache) Snapshot() taskaccept.Input { return f.in }
func (f *fakeTaskCache) Synced() bool               { return !f.unsynced }

// fakeTaskCreator records each start and its facts.
type fakeTaskCreator struct {
	starts []startreq.StartRequest
	facts  []starts.Facts
	err    error
}

func (f *fakeTaskCreator) Create(_ context.Context, r startreq.StartRequest, facts starts.Facts) (agent.Session, starts.Outcome, error) {
	f.starts, f.facts = append(f.starts, r), append(f.facts, facts)
	return agent.Session{}, starts.Created, f.err
}

func platformTask(name string, triggers ...v1alpha1.AgentTaskTrigger) v1alpha1.AgentTask {
	return v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: name, UID: types.UID("uid-" + name)},
		Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: "obj"}, Triggers: triggers},
	}
}

func platformTrigger(events ...string) v1alpha1.AgentTaskTrigger {
	return v1alpha1.AgentTaskTrigger{Type: v1alpha1.AgentTaskTriggerPlatform, Events: events}
}

func taskInput(tasks ...v1alpha1.AgentTask) taskaccept.Input {
	return taskaccept.Input{
		MaxPerTenant: 5, Tasks: tasks,
		Tenants: []v1alpha1.Tenant{{
			ObjectMeta: metav1.ObjectMeta{Name: "obj", UID: "tenant-uid"},
			Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
		}},
	}
}

func taskHandoff(creator *fakeCreator, tasks *fakeTaskCreator, in taskaccept.Input) (*Handoff, *fakeTaskCache) {
	cache := &fakeTaskCache{in: in}
	h := handoffFor(&fakePool{reserve: true}, creator)
	h.Tasks = &TaskStarter{
		Cache: cache, Creator: tasks,
		RunID: func(_ context.Context, tenant, job string, build int64) (string, error) {
			if tenant != "obj" || job != "obj/build" || build != 7 {
				return "", errors.New("unexpected run lookup")
			}
			return "run-7", nil
		},
	}
	return h, cache
}

func TestMatchTasks(t *testing.T) {
	disabled, off := platformTask("disabled", platformTrigger("run.failed")), false
	disabled.Spec.Enabled = &off
	foreign := platformTask("foreign", platformTrigger("run.failed"))
	foreign.Namespace = "ns-x"
	in := taskInput(
		platformTask("one", v1alpha1.AgentTaskTrigger{Type: "cron"}, platformTrigger("run.interrupted"), platformTrigger("run.failed"), platformTrigger("run.failed")),
		platformTask("other", platformTrigger("run.interrupted")), disabled, foreign,
	)
	got := MatchTasks(in, rowOf("build.failed", "obj/build", "core"))
	if len(got) != 1 {
		t.Fatalf("matches = %+v, want one", got)
	}
	if m := got[0]; m.Task.Name != "one" || m.TriggerIndex != 2 || m.TenantUID != "tenant-uid" || m.Event != "run.failed" || m.ItemKey != "obj/build" {
		t.Errorf("match = %+v", m)
	}
	for _, e := range []activity.Event{
		rowOf("build.failed", "", "core"), rowOf("build.failed", "other/build", "core"),
		rowOf("job.renamed", "obj/build", "core"), rowOf("tenantagent.run_requested", "obj", "core"),
	} {
		if got := MatchTasks(in, e); len(got) != 0 {
			t.Errorf("%s on %q matched %+v", e.Type, e.ItemPath, got)
		}
	}
}

// TestMatchTasksTenantFence checks that a row of an earlier Tenant object starts
// no task of the present one.
func TestMatchTasksTenantFence(t *testing.T) {
	in := taskInput(platformTask("one", platformTrigger("run.failed")))
	e := rowOf("build.failed", "obj/build", "core")
	for created, want := range map[time.Time]int{e.Timestamp.Add(-time.Minute): 1, e.Timestamp.Add(time.Minute): 0} {
		in.Tenants[0].CreationTimestamp = metav1.NewTime(created)
		if got := MatchTasks(in, e); len(got) != want {
			t.Errorf("Tenant created at %s: %d matches, want %d", created, len(got), want)
		}
	}
}

// TestHandoffStartsTheTaskAndTheTenantAgent covers one row that both match.
func TestHandoffStartsTheTaskAndTheTenantAgent(t *testing.T) {
	trigger := platformTrigger("run.failed")
	trigger.Debounce = &metav1.Duration{Duration: time.Minute}
	creator, tasks, msg := &fakeCreator{outcome: Created}, &fakeTaskCreator{}, &fakeMsg{}
	h, _ := taskHandoff(creator, tasks, taskInput(platformTask("one", trigger), platformTask("two", platformTrigger("run.failed"))))
	e := rowOf("build.failed", "obj/build", "core")
	e.BuildNumber, e.Message, e.Controller = 7, "build 7 failed", "cell-a"
	h.Handle(context.Background(), msg, mustJSON(t, e))
	if !msg.acked || msg.naked || creator.calls != 1 || len(tasks.starts) != 2 {
		t.Fatalf("acked = %v, naked = %v, agent starts = %d, task starts = %d", msg.acked, msg.naked, creator.calls, len(tasks.starts))
	}
	r := tasks.starts[0]
	if r.Name != "one" || r.Tenant != "obj" || r.TenantUID != "tenant-uid" || r.TriggerType != "platform" || r.TriggerKey == "" {
		t.Errorf("request = %+v", r)
	}
	for key, want := range map[string]any{
		"event": "run.failed", "job": "obj/build", "build": int64(7), "run": "run-7", "message": "build 7 failed", "cell": "cell-a", "item_key": "obj/build",
	} {
		if r.Inputs[key] != want {
			t.Errorf("inputs[%s] = %v, want %v", key, r.Inputs[key], want)
		}
	}
	if tasks.facts[0].Debounce != time.Minute || tasks.facts[1].Debounce != 10*time.Minute || !tasks.facts[0].EventTime.Equal(e.Timestamp) {
		t.Errorf("facts = %+v, want the debounce of the trigger, the default, and the event time", tasks.facts)
	}

	// A redelivery has the key of the first delivery. A later failure of the job
	// has another key, so only the debounce holds it back.
	h.Handle(context.Background(), &fakeMsg{}, mustJSON(t, e))
	e.Timestamp, e.BuildNumber = e.Timestamp.Add(-time.Minute), 7
	h.Handle(context.Background(), &fakeMsg{}, mustJSON(t, e))
	if tasks.starts[2].TriggerKey != r.TriggerKey || tasks.starts[4].TriggerKey == r.TriggerKey {
		t.Errorf("keys = %q, %q, %q", r.TriggerKey, tasks.starts[2].TriggerKey, tasks.starts[4].TriggerKey)
	}
}

func TestHandoffTaskFailures(t *testing.T) {
	row := rowOf("build.failed", "obj/build", "core")
	old := row
	old.Timestamp = testNow.Add(-2 * time.Hour)
	in := taskInput(platformTask("one", platformTrigger("run.failed")))
	for _, tc := range []struct {
		name          string
		e             activity.Event
		err           error
		unsynced      bool
		starts, agent int
		nak           bool
	}{
		{"a create error comes again", row, errors.New("store down"), false, 1, 1, true},
		{"an unsynced cache comes again", row, nil, true, 0, 1, true},
		{"another cluster starts nothing", rowOf("build.failed", "obj/build", "member-b"), nil, false, 0, 0, false},
		{"an old row starts nothing", old, nil, false, 0, 0, false},
		{"a row with no trigger needs no cache", rowOf("job.renamed", "obj/build", "core"), nil, true, 0, 0, false},
	} {
		creator, tasks, msg := &fakeCreator{outcome: Created}, &fakeTaskCreator{err: tc.err}, &fakeMsg{}
		h, cache := taskHandoff(creator, tasks, in)
		cache.unsynced = tc.unsynced
		h.Handle(context.Background(), msg, mustJSON(t, tc.e))
		if started := len(h.Pool.(*fakePool).started); started != tc.agent {
			t.Errorf("%s: %d sessions run, want %d", tc.name, started, tc.agent)
		}
		if len(tasks.starts) != tc.starts || creator.calls != tc.agent || msg.naked != tc.nak || msg.acked == tc.nak {
			t.Errorf("%s: task starts = %d, agent starts = %d, naked = %v, acked = %v", tc.name, len(tasks.starts), creator.calls, msg.naked, msg.acked)
		}
	}
}
