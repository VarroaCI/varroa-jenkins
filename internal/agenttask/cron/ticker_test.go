package cron

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

var noon = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

type fakeCache struct {
	in       accept.Input
	unsynced bool
}

func (f *fakeCache) Snapshot() accept.Input { return f.in }
func (f *fakeCache) Synced() bool           { return !f.unsynced }

func cronTask(name string, schedules ...string) v1alpha1.AgentTask {
	t := v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: name, UID: "uid-1", CreationTimestamp: metav1.NewTime(noon.Add(-24 * time.Hour))},
		Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"}},
	}
	for _, s := range schedules {
		t.Spec.Triggers = append(t.Spec.Triggers, v1alpha1.AgentTaskTrigger{Type: "cron", Schedule: s})
	}
	return t
}

// fixture returns a ticker whose published keys go to the returned slice.
func fixture(tasks ...v1alpha1.AgentTask) (*Ticker, *fakeCache, *[]startreq.StartRequest, *time.Time) {
	cache := &fakeCache{in: accept.Input{MaxPerTenant: 20, Tasks: tasks, Tenants: []v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}}}}
	var sent []startreq.StartRequest
	now := noon
	return &Ticker{
		Cache: cache, Now: func() time.Time { return now },
		Publish: func(_ context.Context, r startreq.StartRequest) error { sent = append(sent, r); return nil },
	}, cache, &sent, &now
}

func keys(sent []startreq.StartRequest) []string {
	out := make([]string, 0, len(sent))
	for _, r := range sent {
		out = append(out, r.TriggerKey)
	}
	return out
}

func wantKeys(t *testing.T, sent []startreq.StartRequest, want ...string) {
	t.Helper()
	if got := keys(sent); !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Errorf("keys = %q, want %q", got, want)
	}
}

func TestOneFireInAWindow(t *testing.T) {
	tk, _, sent, now := fixture(cronTask("review", "bad", "0 12 * * *"))
	*now = noon.Add(5 * time.Second)
	w := tk.pass(context.Background(), window{last: noon.Add(-5 * time.Second)})
	wantKeys(t, *sent, "cron:uid-1:1:2026-10-18T12:00:00Z")
	r := (*sent)[0]
	if r.TenantUID != "tenant-uid" || r.Tenant != "tenant-a" || r.Namespace != "ns-a" || r.Name != "review" || r.TriggerType != "cron" || r.TriggerIndex != 1 {
		t.Errorf("request = %+v", r)
	}
	*now = now.Add(tickEvery)
	tk.pass(context.Background(), w)
	if len(*sent) != 1 {
		t.Errorf("the next window published again: %q", keys(*sent))
	}
}

// TestElectionPublishesTheNewestFire also proves that a second replica gives the
// same key for the fire time.
func TestElectionPublishesTheNewestFire(t *testing.T) {
	tk, _, sent, _ := fixture(cronTask("review", "*/5 * * * *"))
	for range 2 {
		tk.pass(context.Background(), window{last: noon.Add(-catchUp), first: true})
	}
	wantKeys(t, *sent, "cron:uid-1:0:2026-10-18T12:00:00Z", "cron:uid-1:0:2026-10-18T12:00:00Z")
}

func TestNoFire(t *testing.T) {
	off := false
	disabled := cronTask("off", "* * * * *")
	disabled.Spec.Enabled = &off
	refused := cronTask("other", "* * * * *")
	refused.Namespace = "ns-b"
	created := cronTask("new", "0 12 * * *")
	created.CreationTimestamp = metav1.NewTime(noon.Add(time.Minute))
	manual := cronTask("manual")
	manual.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "webhook"}}
	tk, cache, sent, now := fixture(disabled, refused, created, manual, cronTask("bad", "@every 1m", "0 0 30 2 *", "TZ=UTC * * * * *"))
	*now = noon.Add(2 * time.Minute)
	first := window{last: noon.Add(-catchUp), first: true}
	tk.pass(context.Background(), first)
	wantKeys(t, *sent)

	cache.in.Tasks = []v1alpha1.AgentTask{cronTask("review", "* * * * *")}
	cache.unsynced = true
	if got := tk.pass(context.Background(), first); got != first {
		t.Errorf("window = %+v before the sync, want it unchanged", got)
	}
	cache.unsynced = false
	// A clock that steps back moves no window.
	ahead := window{last: now.Add(time.Second)}
	if got := tk.pass(context.Background(), ahead); got != ahead {
		t.Errorf("window = %+v after a step back, want it unchanged", got)
	}
	wantKeys(t, *sent)
}

func TestPublishErrorKeepsTheWindow(t *testing.T) {
	tk, _, sent, now := fixture(cronTask("review", "* * * * *"))
	publish := tk.Publish
	tk.Publish = func(context.Context, startreq.StartRequest) error { return errors.New("no answer") }
	w := window{last: noon.Add(-90 * time.Second)}
	if got := tk.pass(context.Background(), w); got != w {
		t.Fatalf("window = %+v, want it unchanged", got)
	}
	tk.Publish = publish
	tk.pass(context.Background(), w)
	wantKeys(t, *sent, "cron:uid-1:0:2026-10-18T11:59:00Z", "cron:uid-1:0:2026-10-18T12:00:00Z")
	// After a long failure only the newest fire time is late.
	*sent = nil
	*now = noon.Add(30 * time.Minute)
	tk.pass(context.Background(), w)
	wantKeys(t, *sent, "cron:uid-1:0:2026-10-18T12:30:00Z")
}

func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tk, _, sent, _ := fixture(cronTask("review", "* * * * *"))
		tk.Now = time.Now
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		tk.Cache.(*fakeCache).in.Tasks[0].CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		go func() { defer close(done); tk.Run(ctx) }()
		time.Sleep(125 * time.Second)
		synctest.Wait()
		// One missed fire time at the election, then one for each minute.
		if len(*sent) != 3 {
			t.Errorf("keys = %q, want 3", keys(*sent))
		}
		cancel()
		<-done
	})
}
