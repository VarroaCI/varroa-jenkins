package preflight

import (
	"context"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// quotaUse is the share of ResourceQuota usage that the quota check
// charges to one Controller.
type quotaUse struct {
	cpu     resource.Quantity
	memory  resource.Quantity
	storage resource.Quantity
}

// podRuns mirrors buildStatefulSetSpec: the StatefulSet runs one replica
// unless spec.powerState is Stopped or the controller is hibernated.
func podRuns(cr *v1alpha1.Controller, hibernated bool) bool {
	return cr.Spec.PowerState != "Stopped" && !hibernated
}

// controllerQuotaUse derives the Jenkins container requests and the PVC size
// of cr, with the ProvisioningDefaults and built-in fallbacks. CPU and memory
// are zero when runs is false. The PVC stays while the pod is stopped, so
// storage always counts.
func controllerQuotaUse(cr *v1alpha1.Controller, defaults *v1alpha1.ProvisioningDefaults, runs bool) (quotaUse, *Check) {
	cpuReq := "1"
	memReq := "2Gi"
	stgReq := "10Gi"
	if cr.Spec.Resources != nil && cr.Spec.Resources.Requests != nil {
		if cpu, ok := cr.Spec.Resources.Requests[corev1.ResourceCPU]; ok && cpu.Value() > 0 {
			cpuReq = cpu.String()
		}
		if mem, ok := cr.Spec.Resources.Requests[corev1.ResourceMemory]; ok && mem.Value() > 0 {
			memReq = mem.String()
		}
	} else if defaults != nil {
		if defaults.Spec.DefaultCPU != "" {
			cpuReq = defaults.Spec.DefaultCPU
		}
		if defaults.Spec.DefaultMemory != "" {
			memReq = defaults.Spec.DefaultMemory
		}
	}
	if cr.Spec.Persistence != nil && cr.Spec.Persistence.Size != "" {
		stgReq = cr.Spec.Persistence.Size
	} else if defaults != nil && defaults.Spec.DefaultStorage != "" {
		stgReq = defaults.Spec.DefaultStorage
	}

	cpu, errCPU := resource.ParseQuantity(cpuReq)
	mem, errMem := resource.ParseQuantity(memReq)
	stg, errStg := resource.ParseQuantity(stgReq)

	if errCPU != nil {
		return quotaUse{}, &Check{ID: "quota", Status: "fail", Message: "invalid cpu quantity: " + cpuReq}
	}
	if errMem != nil {
		return quotaUse{}, &Check{ID: "quota", Status: "fail", Message: "invalid memory quantity: " + memReq}
	}
	if errStg != nil {
		return quotaUse{}, &Check{ID: "quota", Status: "fail", Message: "invalid storage quantity: " + stgReq}
	}

	use := quotaUse{storage: stg}
	if runs {
		use.cpu = cpu
		use.memory = mem
	}
	return use, nil
}

func checkQuota(ctx context.Context, deps Deps, draft *v1alpha1.Controller, defaults *v1alpha1.ProvisioningDefaults, opts Options) Check {
	quotas, err := deps.ListResourceQuotas(ctx, draft.Namespace)
	if err != nil {
		return Check{
			ID:      "quota",
			Status:  "warn",
			Message: "unable to list ResourceQuotas: " + err.Error(),
		}
	}

	if len(quotas) == 0 {
		return Check{ID: "quota", Status: "pass", Message: "no ResourceQuota in namespace; headroom unknown"}
	}

	update := opts.ForUpdate && opts.Prior != nil
	// A patch that does not write spec.powerState keeps status.hibernated.
	draftHibernated := update && opts.Prior.Status.Hibernated && !opts.PowerWrite
	need, bad := controllerQuotaUse(draft, defaults, podRuns(draft, draftHibernated))
	if bad != nil {
		return *bad
	}
	label := ""
	if update {
		// The quota already counts the prior pod and PVC, so an update charges
		// only its growth. A prior value that does not parse counts as zero.
		prior, priorBad := controllerQuotaUse(opts.Prior, defaults, podRuns(opts.Prior, opts.Prior.Status.Hibernated))
		if priorBad == nil {
			need.cpu.Sub(prior.cpu)
			need.memory.Sub(prior.memory)
			need.storage.Sub(prior.storage)
		}
		label = " increase"
	}
	// The cpu and memory keys limit requests, the same as requests.cpu and requests.memory.
	dimensions := []struct {
		name string
		keys []corev1.ResourceName
		need resource.Quantity
	}{
		{"cpu", []corev1.ResourceName{corev1.ResourceRequestsCPU, corev1.ResourceCPU}, need.cpu},
		{"memory", []corev1.ResourceName{corev1.ResourceRequestsMemory, corev1.ResourceMemory}, need.memory},
		{"storage", []corev1.ResourceName{corev1.ResourceRequestsStorage}, need.storage},
	}
	for _, q := range quotas {
		for _, d := range dimensions {
			if d.need.Sign() <= 0 {
				continue
			}
			for _, key := range d.keys {
				// ResourceList.Name returns zero for a missing key. A key that
				// the quota does not hold sets no limit.
				hard, ok := q.Status.Hard[key]
				if !ok {
					continue
				}
				used := q.Status.Used[key]
				remaining := hard.DeepCopy()
				remaining.Sub(used)
				if d.need.Cmp(remaining) > 0 {
					return Check{ID: "quota", Status: "fail",
						Message: "requested " + d.name + label + " " + d.need.String() + " exceeds remaining " + remaining.String()}
				}
			}
		}
	}
	return Check{ID: "quota", Status: "pass", Message: "quota check passed"}
}

// otherClaimants drops the claim of the controller's own Ingress. A claim has
// the form "namespace/name".
func otherClaimants(claimants []string, own string) []string {
	var out []string
	for _, c := range claimants {
		if c != own {
			out = append(out, c)
		}
	}
	return out
}

func checkIngressHost(ctx context.Context, deps Deps, draft *v1alpha1.Controller, defaults *v1alpha1.ProvisioningDefaults, opts Options) Check {
	// Path mode shares the dashboard host by design — the availability check
	// would flag it "already claimed" on every path-mode create.
	if draft.Spec.IngressSpec != nil && draft.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModePath {
		return Check{ID: "ingress-host", Status: "pass", Message: "path mode shares the dashboard host; no availability check"}
	}
	host := ""
	if draft.Spec.IngressSpec != nil {
		host = draft.Spec.IngressSpec.Host
	}
	// Resolve host from rootDomain when in subdomain mode and no explicit host.
	if host == "" && defaults != nil && defaults.Spec.RootDomain != "" {
		isSubdomain := draft.Spec.IngressSpec == nil || draft.Spec.IngressSpec.Mode == "" || draft.Spec.IngressSpec.Mode == "subdomain"
		if isSubdomain {
			host = draft.Name + "." + defaults.Spec.RootDomain
		}
	}

	if host == "" {
		return Check{ID: "ingress-host", Status: "pass", Message: "no host to check"}
	}

	hosts, err := deps.ListIngressHosts(ctx)
	if err != nil {
		// The message reaches the dashboard, so the cause goes only to the log.
		slog.WarnContext(ctx, "ingress host check could not list the ingresses", "host", host, "error", err)
		return Check{
			ID:      "ingress-host",
			Status:  "warn",
			Message: "host " + host + " was not checked, because Varroa could not read the ingresses of the cluster",
		}
	}

	if claimants, ok := hosts[host]; ok && len(claimants) > 0 {
		// On an update, the controller's own Ingress is not a competing claim.
		if opts.ForUpdate && opts.Prior != nil {
			own := opts.Prior.Namespace + "/" + controller.IngressName(opts.Prior)
			claimants = otherClaimants(claimants, own)
		}
		if len(claimants) > 0 {
			return Check{
				ID:      "ingress-host",
				Status:  "warn",
				Message: "host " + host + " is already claimed by " + claimants[0],
			}
		}
	}

	return Check{ID: "ingress-host", Status: "pass", Message: "host " + host + " is available"}
}

func checkRBAC(ctx context.Context, deps Deps, draft *v1alpha1.Controller, opts Options) Check {
	if draft.Spec.RBACSpec == nil || len(draft.Spec.RBACSpec.Groups) == 0 {
		return Check{ID: "rbac", Status: "pass", Message: "no RBAC groups configured"}
	}

	for _, g := range draft.Spec.RBACSpec.Groups {
		if !controller.IsRBACSpecRole(g.Role) {
			return Check{
				ID:      "rbac",
				Status:  "fail",
				Message: "role " + g.Role + " is not a known built-in role",
			}
		}
	}

	groups, err := crdstore.List[v1alpha1.Group](ctx, deps, "", "")
	if err != nil {
		return Check{ID: "rbac", Status: "warn", Message: "unable to list groups: " + err.Error()}
	}

	users, err := crdstore.List[v1alpha1.User](ctx, deps, opts.OperatorNamespace, "")
	if err != nil {
		return Check{ID: "rbac", Status: "warn", Message: "unable to list users: " + err.Error()}
	}

	localGroups := make(map[string]int)
	for _, g := range groups {
		localGroups[g.Name] = len(g.Spec.Members)
	}

	idpGroups := make(map[string]int)
	for _, u := range users {
		for _, g := range u.Status.ObservedGroups {
			idpGroups[g]++
		}
	}

	for _, g := range draft.Spec.RBACSpec.Groups {
		local := localGroups[g.Name]
		idp := idpGroups[g.Name]
		if local == 0 && idp == 0 {
			return Check{
				ID:      "rbac",
				Status:  "warn",
				Message: "group " + g.Name + " has no members seen yet",
			}
		}
	}

	return Check{ID: "rbac", Status: "pass", Message: "RBAC groups are valid"}
}
