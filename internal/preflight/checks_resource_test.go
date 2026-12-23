package preflight

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// rl builds a ResourceList from key/value pairs.
func rl(kv ...string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return out
}

// quota builds a ResourceQuota with the given hard limits and usage.
func quota(hard, used corev1.ResourceList) corev1.ResourceQuota {
	return corev1.ResourceQuota{Status: corev1.ResourceQuotaStatus{Hard: hard, Used: used}}
}

// quotaCR builds a Controller in namespace ns that requests cpu and 2Gi of
// memory, with a PVC of the given size.
func quotaCR(cpu, size, powerState string, hibernated bool) *v1alpha1.Controller {
	cr := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec: v1alpha1.ControllerSpec{
			PowerState: powerState,
			Resources: &corev1.ResourceRequirements{
				Requests: rl("cpu", cpu, "memory", "2Gi"),
			},
			Persistence: &v1alpha1.PersistenceSpec{Size: size},
		},
	}
	cr.Status.Hibernated = hibernated
	return cr
}

func TestCheckQuota(t *testing.T) {
	issue := []corev1.ResourceQuota{quota(
		rl("requests.cpu", "3", "requests.memory", "4Gi", "requests.storage", "15Gi"),
		rl("requests.cpu", "2", "requests.memory", "2Gi", "requests.storage", "10Gi"),
	)}

	tests := []struct {
		name   string
		quotas []corev1.ResourceQuota
		draft  *v1alpha1.Controller
		prior  *v1alpha1.Controller // nil for a create
		power  bool                 // PowerWrite
		status string
		msg    string
	}{
		{
			name:   "create fits",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), nil)},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "create exceeds",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "fail",
			msg:    "requested cpu 2 exceeds remaining 1",
		},
		{
			name:   "issue scenario: version edit of a running controller passes",
			quotas: issue,
			draft:  quotaCR("2", "10Gi", "", false),
			prior:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "power-off over quota passes",
			quotas: issue,
			draft:  quotaCR("2", "10Gi", "Stopped", false),
			prior:  quotaCR("2", "10Gi", "", false),
			power:  true,
			status: "pass",
		},
		{
			name:   "growth fits",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("3", "10Gi", "", false),
			prior:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "growth exceeds",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("4", "10Gi", "", false),
			prior:  quotaCR("2", "10Gi", "", false),
			status: "fail",
			msg:    "requested cpu increase 2 exceeds remaining 1",
		},
		{
			name:   "power-on of a stopped controller charges its full request",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("2", "10Gi", "", false),
			prior:  quotaCR("2", "10Gi", "Stopped", false),
			power:  true,
			status: "fail",
			msg:    "requested cpu increase 2 exceeds remaining 1",
		},
		{
			name:   "edit of a hibernated controller passes",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "3"))},
			draft:  quotaCR("2", "10Gi", "", true),
			prior:  quotaCR("2", "10Gi", "", true),
			status: "pass",
		},
		{
			name:   "power write wakes a hibernated controller",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("2", "10Gi", "Running", true),
			prior:  quotaCR("2", "10Gi", "", true),
			power:  true,
			status: "fail",
			msg:    "requested cpu increase 2 exceeds remaining 1",
		},
		{
			name:   "a stopped controller keeps its PVC",
			quotas: []corev1.ResourceQuota{quota(rl("requests.storage", "15Gi"), rl("requests.storage", "10Gi"))},
			draft:  quotaCR("2", "10Gi", "Stopped", false),
			prior:  quotaCR("2", "10Gi", "Stopped", false),
			status: "pass",
		},
		{
			name:   "storage growth exceeds",
			quotas: []corev1.ResourceQuota{quota(rl("requests.storage", "15Gi"), rl("requests.storage", "10Gi"))},
			draft:  quotaCR("2", "20Gi", "", false),
			prior:  quotaCR("2", "10Gi", "", false),
			status: "fail",
			msg:    "requested storage increase 10Gi exceeds remaining 5Gi",
		},
		{
			name: "compute quota with no storage key",
			quotas: []corev1.ResourceQuota{quota(
				rl("requests.cpu", "10", "requests.memory", "20Gi", "limits.cpu", "20", "limits.memory", "40Gi"),
				rl("requests.cpu", "0", "requests.memory", "0"),
			)},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "pods-only quota",
			quotas: []corev1.ResourceQuota{quota(rl("pods", "10"), rl("pods", "1"))},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "shorthand cpu key limits requests",
			quotas: []corev1.ResourceQuota{quota(rl("cpu", "3"), rl("cpu", "2"))},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "fail",
			msg:    "requested cpu 2 exceeds remaining 1",
		},
		{
			name:   "requests.cpu with empty usage",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), nil)},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "pass",
		},
		{
			name:   "create stopped charges no cpu",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "1"), rl("requests.cpu", "1"))},
			draft:  quotaCR("2", "10Gi", "Stopped", false),
			status: "pass",
		},
		{
			name: "two quotas: the second one refuses memory",
			quotas: []corev1.ResourceQuota{
				quota(rl("requests.storage", "100Gi"), rl("requests.storage", "0")),
				quota(rl("requests.memory", "4Gi"), rl("requests.memory", "3Gi")),
			},
			draft:  quotaCR("2", "10Gi", "", false),
			status: "fail",
			msg:    "requested memory 2Gi exceeds remaining 1Gi",
		},
		{
			name:   "unparseable prior size counts as zero",
			quotas: []corev1.ResourceQuota{quota(rl("requests.cpu", "3"), rl("requests.cpu", "2"))},
			draft:  quotaCR("2", "10Gi", "", false),
			prior:  quotaCR("2", "abc", "", false),
			status: "fail",
			msg:    "requested cpu increase 2 exceeds remaining 1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps := newFakeDeps()
			deps.quotas = tc.quotas
			opts := Options{}
			if tc.prior != nil {
				opts = Options{ForUpdate: true, Prior: tc.prior, PowerWrite: tc.power}
			}
			got := checkQuota(context.Background(), deps, tc.draft, nil, opts)
			if got.Status != tc.status {
				t.Fatalf("status = %q, want %q (message %q)", got.Status, tc.status, got.Message)
			}
			if tc.msg != "" && got.Message != tc.msg {
				t.Fatalf("message = %q, want %q", got.Message, tc.msg)
			}
		})
	}
}

// TestRun_QuotaChargesOnlyGrowthOnUpdate proves that Run passes the update
// options to the quota check.
func TestRun_QuotaChargesOnlyGrowthOnUpdate(t *testing.T) {
	deps := newFakeDeps()
	deps.quotas = []corev1.ResourceQuota{quota(
		rl("requests.cpu", "3", "requests.memory", "4Gi", "requests.storage", "15Gi"),
		rl("requests.cpu", "2", "requests.memory", "2Gi", "requests.storage", "10Gi"),
	)}
	draft := quotaCR("2", "10Gi", "", false)
	opts := Options{ForUpdate: true, Prior: quotaCR("2", "10Gi", "", false)}

	var found *Check
	for _, c := range Run(context.Background(), deps, draft, nil, opts) {
		if c.ID == "quota" {
			c := c
			found = &c
		}
	}
	if found == nil {
		t.Fatal("no quota check in Run result")
	}
	if found.Status != "pass" {
		t.Fatalf("quota status = %q, want pass (message %q)", found.Status, found.Message)
	}
}

// ingressCR builds a Controller "ctrl" in namespace ns with a fixed UID and
// the given ingress host.
func ingressCR(host string) *v1alpha1.Controller {
	return &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns", UID: types.UID("01234567-aaaa-bbbb-cccc-ddddeeeeffff")},
		Spec: v1alpha1.ControllerSpec{
			IngressSpec: &v1alpha1.IngressSpec{Host: host},
		},
	}
}

// TestCheckIngressHost_OwnClaimOnUpdate proves that an update does not count
// the controller's own Ingress as a claim. The Ingress name has the form
// "<controllerPrefix>-ingress", with the UID prefix "01234567".
func TestCheckIngressHost_OwnClaimOnUpdate(t *testing.T) {
	const host = "ctrl.example.com"
	own := "ns/ctrl-01234567-ingress"

	tests := []struct {
		name   string
		hosts  map[string][]string
		draft  *v1alpha1.Controller
		prior  *v1alpha1.Controller // nil for a create
		status string
		msg    string
	}{
		{
			name:   "update: host claimed only by its own Ingress passes",
			hosts:  map[string][]string{host: {own}},
			draft:  ingressCR(host),
			prior:  ingressCR(host),
			status: "pass",
		},
		{
			name:   "update: host claimed by another controller's Ingress warns",
			hosts:  map[string][]string{host: {"team-b/other-ingress"}},
			draft:  ingressCR(host),
			prior:  ingressCR(host),
			status: "warn",
			msg:    "host ctrl.example.com is already claimed by team-b/other-ingress",
		},
		{
			name:   "update: own and another claim warn with the other claimant",
			hosts:  map[string][]string{host: {own, "team-b/other-ingress"}},
			draft:  ingressCR(host),
			prior:  ingressCR(host),
			status: "warn",
			msg:    "host ctrl.example.com is already claimed by team-b/other-ingress",
		},
		{
			name:   "create: a claim by the same name is unchanged",
			hosts:  map[string][]string{host: {own}},
			draft:  ingressCR(host),
			status: "warn",
			msg:    "host ctrl.example.com is already claimed by ns/ctrl-01234567-ingress",
		},
		{
			name:   "update: a changed host that another Ingress claims warns",
			hosts:  map[string][]string{"new.example.com": {"team-b/other-ingress"}},
			draft:  ingressCR("new.example.com"),
			prior:  ingressCR(host),
			status: "warn",
			msg:    "host new.example.com is already claimed by team-b/other-ingress",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps := newFakeDeps()
			deps.hosts = tc.hosts
			opts := Options{}
			if tc.prior != nil {
				opts = Options{ForUpdate: true, Prior: tc.prior}
			}
			got := checkIngressHost(context.Background(), deps, tc.draft, nil, opts)
			if got.Status != tc.status {
				t.Fatalf("status = %q, want %q (message %q)", got.Status, tc.status, got.Message)
			}
			if tc.msg != "" && got.Message != tc.msg {
				t.Fatalf("message = %q, want %q", got.Message, tc.msg)
			}
		})
	}
}

// A failed read must not look like a free host, and its Kubernetes error text
// must not reach the user.
func TestCheckIngressHost_ReadFailureSaysNotChecked(t *testing.T) {
	deps := newFakeDeps()
	deps.hostsErr = apierrors.NewForbidden(schema.GroupResource{Group: "networking.k8s.io", Resource: "ingresses"}, "", nil)
	got := checkIngressHost(context.Background(), deps, ingressCR("ctrl.example.com"), nil, Options{})
	want := Check{
		ID:      "ingress-host",
		Status:  "warn",
		Message: "host ctrl.example.com was not checked, because Varroa could not read the ingresses of the cluster",
	}
	if got != want {
		t.Errorf("check = %+v, want %+v", got, want)
	}
}
