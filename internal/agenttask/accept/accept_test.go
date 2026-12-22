package accept

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// task returns a task that is age hours younger than t0.
func task(ns, name, tenant string, age int) v1alpha1.AgentTask {
	return v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(t0.Add(time.Duration(age) * time.Hour))},
		Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: tenant}},
	}
}

func tenant(name string, namespaces ...string) v1alpha1.Tenant {
	return v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.TenantSpec{Namespaces: namespaces, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}
}

func TestDecide(t *testing.T) {
	plain := tenant("plain", "ns-p")
	plain.Spec.Pipelines = nil
	off := task("ns-a", "off", "tenant-a", 0)
	disabled := false
	off.Spec.Enabled = &disabled

	cases := []struct {
		name  string
		max   int
		tasks []v1alpha1.AgentTask
		// want maps namespace/name to the reason. An empty reason means accepted.
		want map[string]string
	}{
		{"owned namespace", 20, []v1alpha1.AgentTask{task("ns-a", "x", "tenant-a", 0)}, map[string]string{"ns-a/x": ""}},
		{"absent tenant", 20, []v1alpha1.AgentTask{task("ns-a", "x", "gone", 0)}, map[string]string{"ns-a/x": "TenantDeleted"}},
		{"tenant without pipelines", 20, []v1alpha1.AgentTask{task("ns-p", "x", "plain", 0)}, map[string]string{"ns-p/x": "TenantDeleted"}},
		{"namespace of another tenant", 20, []v1alpha1.AgentTask{task("ns-b", "x", "tenant-a", 0)}, map[string]string{"ns-b/x": "NamespaceNotOwned"}},
		{"oldest keeps the shared name", 20,
			[]v1alpha1.AgentTask{task("ns-a", "review", "tenant-a", 2), task("ns-a2", "review", "tenant-a", 1)},
			map[string]string{"ns-a/review": "NameConflict", "ns-a2/review": ""}},
		{"equal age goes to the lower namespace", 20,
			[]v1alpha1.AgentTask{task("ns-a2", "review", "tenant-a", 1), task("ns-a", "review", "tenant-a", 1)},
			map[string]string{"ns-a/review": "", "ns-a2/review": "NameConflict"}},
		{"two tenants share a name", 20,
			[]v1alpha1.AgentTask{task("ns-a", "review", "tenant-a", 0), task("ns-b", "review", "tenant-b", 1)},
			map[string]string{"ns-a/review": "", "ns-b/review": ""}},
		{"a refused namespace holds no name", 20,
			[]v1alpha1.AgentTask{task("ns-b", "review", "tenant-a", 0), task("ns-a", "review", "tenant-a", 1)},
			map[string]string{"ns-b/review": "NamespaceNotOwned", "ns-a/review": ""}},
		{"a name conflict uses no slot", 2,
			[]v1alpha1.AgentTask{task("ns-a", "one", "tenant-a", 0), task("ns-a2", "one", "tenant-a", 1), task("ns-a", "two", "tenant-a", 2), task("ns-a", "three", "tenant-a", 3)},
			map[string]string{"ns-a/one": "", "ns-a2/one": "NameConflict", "ns-a/two": "", "ns-a/three": "OverLimit"}},
		{"a disabled task stays accepted", 20, []v1alpha1.AgentTask{off}, map[string]string{"ns-a/off": ""}},
		{"zero limit", 0, []v1alpha1.AgentTask{task("ns-a", "x", "tenant-a", 0)}, map[string]string{"ns-a/x": "OverLimit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(Input{
				Tenants: []v1alpha1.Tenant{tenant("tenant-a", "ns-a", "ns-a2"), tenant("tenant-b", "ns-b"), plain},
				Tasks:   tc.tasks, MaxPerTenant: tc.max,
			})
			if len(got) != len(tc.want) {
				t.Fatalf("verdicts = %v, want %d", got, len(tc.want))
			}
			for key, v := range got {
				reason, ok := tc.want[key.String()]
				if !ok || v.Reason != reason || v.Accepted != (reason == "") {
					t.Errorf("%s = %+v, want the reason %q", key, v, reason)
				}
				if v.Accepted != (v.Message == "") {
					t.Errorf("%s message = %q", key, v.Message)
				}
			}
		})
	}
}

// TestDecideRefusesTheNewestAboveTheLimit covers a Tenant with one task more
// than its limit.
func TestDecideRefusesTheNewestAboveTheLimit(t *testing.T) {
	in := Input{Tenants: []v1alpha1.Tenant{tenant("tenant-a", "ns-a")}, MaxPerTenant: 20}
	for i := 20; i >= 0; i-- {
		in.Tasks = append(in.Tasks, task("ns-a", fmt.Sprintf("t%02d", i), "tenant-a", i))
	}
	for key, v := range Decide(in) {
		want := Verdict{Accepted: true}
		if key == (types.NamespacedName{Namespace: "ns-a", Name: "t20"}) {
			if v.Accepted || v.Reason != v1alpha1.AgentTaskReasonOverLimit {
				t.Errorf("%s = %+v, want OverLimit", key, v)
			}
			continue
		}
		if v != want {
			t.Errorf("%s = %+v, want accepted", key, v)
		}
	}
}

func TestResolveAndFind(t *testing.T) {
	in := Input{
		Tenants: []v1alpha1.Tenant{tenant("tenant-a", "ns-a", "ns-a2"), tenant("tenant-b", "ns-b")},
		Tasks: []v1alpha1.AgentTask{
			task("ns-a2", "review", "tenant-a", 0),
			task("ns-a", "review", "tenant-a", 1),
			task("ns-b", "review", "tenant-a", 2),
			task("ns-b", "fix", "tenant-b", 3),
		},
		MaxPerTenant: 20,
	}
	if got, ok := Resolve(in, "tenant-a", "review"); !ok || got.Namespace != "ns-a2" {
		t.Errorf("Resolve = %v, %v; want the task in ns-a2", got, ok)
	}
	if _, ok := Resolve(in, "tenant-a", "fix"); ok {
		t.Error("Resolve found the task of another tenant")
	}
	names := func(list []*v1alpha1.AgentTask) string {
		s := ""
		for _, t := range list {
			s += t.Namespace + "/" + t.Name + " "
		}
		return s
	}
	for _, tc := range []struct{ tenant, name, ns, want string }{
		{"tenant-a", "review", "", "ns-a/review ns-a2/review "},
		{"tenant-a", "review", "ns-a", "ns-a/review "},
		{"tenant-a", "review", "ns-b", ""},
		{"tenant-b", "", "", "ns-b/fix "},
		{"tenant-b", "review", "", ""},
		{"gone", "", "", ""},
	} {
		if got := names(Find(in, tc.tenant, tc.name, tc.ns)); got != tc.want {
			t.Errorf("Find(%q, %q, %q) = %q, want %q", tc.tenant, tc.name, tc.ns, got, tc.want)
		}
	}
}

// TestBoundTenant also proves that a stored UID of a deleted Tenant changes no
// verdict.
func TestBoundTenant(t *testing.T) {
	present := tenant("tenant-a", "ns-a")
	present.UID = "uid-new"
	plain := present
	plain.Spec.Pipelines = nil
	old := v1alpha1.AgentTaskBoundTenant{Name: "tenant-a", UID: "uid-old"}
	for _, tc := range []struct {
		name     string
		tenants  []v1alpha1.Tenant
		ns       string
		want     types.UID
		accepted bool
	}{
		{"a new tenant", []v1alpha1.Tenant{present}, "ns-a", "uid-new", true},
		{"no tenant", nil, "ns-a", "uid-old", false},
		{"no pipelines", []v1alpha1.Tenant{plain}, "ns-a", "uid-old", false},
		{"a namespace of another tenant", []v1alpha1.Tenant{present}, "ns-b", "uid-old", false},
	} {
		x := task(tc.ns, "x", "tenant-a", 0)
		x.Status.BoundTenant = old.DeepCopy()
		in := Input{Tenants: tc.tenants, Tasks: []v1alpha1.AgentTask{x}, MaxPerTenant: 1}
		if got := BoundTenant(in, &x); got == nil || got.UID != tc.want || got.Name != "tenant-a" {
			t.Errorf("%s: BoundTenant = %+v, want %s", tc.name, got, tc.want)
		}
		if got := Decide(in)[KeyOf(&x)].Accepted; got != tc.accepted {
			t.Errorf("%s: accepted = %v, want %v", tc.name, got, tc.accepted)
		}
	}
}

func TestPrincipal(t *testing.T) {
	x := task("ns-a", "review", "tenant-a", 0)
	if got := Principal(&x); got != "agent:ns-a/tenant-a/tasks/review" || !IsPrincipal(got) {
		t.Errorf("Principal = %q, IsPrincipal = %v", got, IsPrincipal(got))
	}
	for _, s := range []string{
		"agent:ns-a/tenant-a/review", "agent:ns-a/tenant-a/jobs/review", "agent:ns-a/tenant-a/tasks/", "agent:/tenant-a/tasks/x",
		"agent:ns-a/tenant-a/tasks/a/b", "ns-a/tenant-a/tasks/review", "",
	} {
		if IsPrincipal(s) {
			t.Errorf("IsPrincipal(%q) = true", s)
		}
	}
}

func TestMaxPerTenantFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{{"", 20, true}, {"0", 0, true}, {"7", 7, true}, {"-1", 0, false}, {"2e+01", 0, false}} {
		t.Setenv(EnvMaxPerTenant, tc.raw)
		if got, err := MaxPerTenantFromEnv(); got != tc.want || (err == nil) != tc.ok {
			t.Errorf("%q = %d, %v; want %d, ok=%v", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}
