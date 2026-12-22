// Package accept decides which AgentTask objects of a pipelines Tenant may run.
// It holds the one acceptance rule, the principal of a task, and the lookup of a
// task by its Tenant and name. The operator, the BFF, and the agent runner call
// it, so they agree on each task.
package accept

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// EnvMaxPerTenant holds the limit of accepted tasks of one Tenant. The chart sets
// it on the BFF, the agent runner, and the operator.
const EnvMaxPerTenant = "VARROA_AGENT_TASKS_MAX_PER_TENANT"

// defaultMaxPerTenant is the chart default of agentTasks.maxTasksPerTenant.
const defaultMaxPerTenant = 20

const (
	principalPrefix  = "agent:"
	principalSegment = "tasks"
)

// Input is the state that Decide reads.
type Input struct {
	// Tenants lists every Tenant object of the core cluster.
	Tenants []v1alpha1.Tenant
	// Tasks lists every AgentTask object of the core cluster.
	Tasks []v1alpha1.AgentTask
	// MaxPerTenant is the number of accepted tasks of one Tenant. Zero accepts
	// no task.
	MaxPerTenant int
}

// Verdict is the outcome for one AgentTask object.
type Verdict struct {
	Accepted bool
	// Reason is a condition reason of the API package. It is empty when
	// Accepted is true.
	Reason string
	// Message is the detail for a person.
	Message string
}

// Decide returns a verdict for every task of in. The checks run in a fixed
// order: the Tenant, the namespace, the name, and the limit. A task that fails
// one check takes no part in the later checks. Decide ignores spec.enabled, so
// a disabled task keeps its binding and its slot.
func Decide(in Input) map[types.NamespacedName]Verdict {
	out := make(map[types.NamespacedName]Verdict, len(in.Tasks))
	tenants := tenantsByName(in)
	owned := map[string][]*v1alpha1.AgentTask{}
	for i := range in.Tasks {
		t := &in.Tasks[i]
		name := t.Spec.TenantRef.Name
		tenant := tenants[name]
		switch {
		case tenant == nil:
			out[KeyOf(t)] = Verdict{Reason: v1alpha1.AgentTaskReasonTenantDeleted,
				Message: fmt.Sprintf("the pipelines tenant %q does not exist", name)}
		case !slices.Contains(tenant.Spec.Namespaces, t.Namespace):
			out[KeyOf(t)] = Verdict{Reason: v1alpha1.AgentTaskReasonNamespaceNotOwned,
				Message: fmt.Sprintf("the tenant %q does not list the namespace %q", name, t.Namespace)}
		default:
			owned[name] = append(owned[name], t)
		}
	}
	for tenant, list := range owned {
		slices.SortFunc(list, byAge)
		holder := map[string]*v1alpha1.AgentTask{}
		for _, t := range list {
			if first := holder[t.Name]; first != nil {
				out[KeyOf(t)] = Verdict{Reason: v1alpha1.AgentTaskReasonNameConflict,
					Message: fmt.Sprintf("an older task of the tenant holds this name in the namespace %q", first.Namespace)}
				continue
			}
			holder[t.Name] = t
			// Each task in holder passed the name check, so its size is the slot number.
			if len(holder) > in.MaxPerTenant {
				out[KeyOf(t)] = Verdict{Reason: v1alpha1.AgentTaskReasonOverLimit,
					Message: fmt.Sprintf("the tenant %q already holds %d older tasks, which is the limit", tenant, max(in.MaxPerTenant, 0))}
				continue
			}
			out[KeyOf(t)] = Verdict{Accepted: true}
		}
	}
	return out
}

// TenantOf returns the present Tenant object of the spec name of t, or nil. It
// makes no acceptance decision.
func TenantOf(in Input, t *v1alpha1.AgentTask) *v1alpha1.Tenant {
	for i := range in.Tenants {
		if in.Tenants[i].Name == t.Spec.TenantRef.Name {
			return &in.Tenants[i]
		}
	}
	return nil
}

// BoundTenant names the present pipelines Tenant of t when it lists the namespace
// of t. Otherwise it returns a copy of the stored value, because a merge patch
// does not remove an absent field. The value is information only. No component
// takes a decision from it.
func BoundTenant(in Input, t *v1alpha1.AgentTask) *v1alpha1.AgentTaskBoundTenant {
	tenant := TenantOf(in, t)
	if tenant == nil || tenant.Spec.Pipelines == nil || !slices.Contains(tenant.Spec.Namespaces, t.Namespace) {
		return t.Status.BoundTenant.DeepCopy()
	}
	return &v1alpha1.AgentTaskBoundTenant{Name: tenant.Name, UID: tenant.UID}
}

// Resolve returns the accepted task of a Tenant by its name. A door, a run
// route, and a comment command resolve a task only with this function.
func Resolve(in Input, tenant, name string) (*v1alpha1.AgentTask, bool) {
	verdicts := Decide(in)
	for i := range in.Tasks {
		t := &in.Tasks[i]
		if t.Name == name && t.Spec.TenantRef.Name == tenant && verdicts[KeyOf(t)].Accepted {
			return t, true
		}
	}
	return nil, false
}

// Find returns the tasks of a Tenant by name, accepted or not. An empty name
// selects each task of the Tenant, and an empty namespace selects each
// namespace of the Tenant. A task in a namespace that the Tenant does not list
// is out of reach. The result is in the order of namespace and name.
func Find(in Input, tenant, name, namespace string) []*v1alpha1.AgentTask {
	obj := tenantsByName(in)[tenant]
	if obj == nil {
		return nil
	}
	var out []*v1alpha1.AgentTask
	for i := range in.Tasks {
		t := &in.Tasks[i]
		if t.Spec.TenantRef.Name != tenant || !slices.Contains(obj.Spec.Namespaces, t.Namespace) {
			continue
		}
		if name != "" && t.Name != name || namespace != "" && t.Namespace != namespace {
			continue
		}
		out = append(out, t)
	}
	slices.SortFunc(out, byName)
	return out
}

// Principal returns the subject of a task:
// agent:<namespace>/<tenant>/tasks/<name>.
func Principal(t *v1alpha1.AgentTask) string {
	return principalPrefix + strings.Join([]string{t.Namespace, t.Spec.TenantRef.Name, principalSegment, t.Name}, "/")
}

// IsPrincipal reports whether a subject is the principal of a task. The
// principal of a Tenant agent has three segments, so it never matches.
func IsPrincipal(subject string) bool {
	rest, ok := strings.CutPrefix(subject, principalPrefix)
	if !ok {
		return false
	}
	seg := strings.Split(rest, "/")
	return len(seg) == 4 && seg[2] == principalSegment && !slices.Contains(seg, "")
}

// Enabled reports whether a task may start a run. A nil value means enabled.
func Enabled(t *v1alpha1.AgentTask) bool {
	return t.Spec.Enabled == nil || *t.Spec.Enabled
}

// MaxPerTenantFromEnv reads the limit of accepted tasks of one Tenant. Each
// component that builds an Input reads the limit only with this function.
func MaxPerTenantFromEnv() (int, error) {
	raw := os.Getenv(EnvMaxPerTenant)
	if raw == "" {
		return defaultMaxPerTenant, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a whole number that is not negative, got %q", EnvMaxPerTenant, raw)
	}
	return n, nil
}

// tenantsByName maps each pipelines tenant to its object.
func tenantsByName(in Input) map[string]*v1alpha1.Tenant {
	out := make(map[string]*v1alpha1.Tenant, len(in.Tenants))
	for i := range in.Tenants {
		if in.Tenants[i].Spec.Pipelines != nil {
			out[in.Tenants[i].Name] = &in.Tenants[i]
		}
	}
	return out
}

// byAge orders tasks oldest first, then by namespace and name.
func byAge(a, b *v1alpha1.AgentTask) int {
	if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	return byName(a, b)
}

// byName orders tasks by namespace and name.
func byName(a, b *v1alpha1.AgentTask) int {
	return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
}

// KeyOf returns the key of a task in the result of Decide.
func KeyOf(t *v1alpha1.AgentTask) types.NamespacedName {
	return types.NamespacedName{Namespace: t.Namespace, Name: t.Name}
}
