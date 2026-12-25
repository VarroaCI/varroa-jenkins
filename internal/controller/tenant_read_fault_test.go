package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
)

// tenantCell is a Connected cell that hosts the tenants payments and search.
// Each tenant has jobs, and the mite holds the desired state of both.
type tenantCell struct {
	t      *testing.T
	client *testClient
	rec    *Reconciler
	tr     *podTransport
}

func newTenantCell(t *testing.T) *tenantCell {
	t.Helper()
	client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
	tr := &podTransport{captureTransport: &captureTransport{}, epoch: 1}
	rec.miteTransport = tr
	rec.cellsConfig = CellsConfig{NetworkPolicyEnabled: true, CellIsolation: CellIsolation{Enabled: true}}
	rec.SetRecordsFunc(func(context.Context, cells.RecordsRequest) (cells.RecordsResult, error) {
		return cells.RecordsResult{}, nil
	})
	seedAgentToken(client, "payments", "search")
	for _, name := range []string{"payments", "search"} {
		tenant := pipelinesTenant(name)
		seedTenantBundleContent(client, tenant, name+"-bundle", nil)
		crdstore.MustSeed(client.store, tenant)
	}
	cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments", "search"}}
	crdstore.MustSeed(client.store, cr)

	c := &tenantCell{t: t, client: client, rec: rec, tr: tr}
	c.failRead(0)
	c.tick()
	if got := c.pushedTenants(); !slices.Equal(got, []string{"payments", "search"}) {
		t.Fatalf("setup: pushed folders = %v, want both tenants", got)
	}
	// The mite reports the pushed state, so an unchanged state needs no push.
	tr.applied = tr.lastDesired
	c.reset()
	return c
}

// failRead makes read n of a Tenant fail. The zero read fails nothing.
func (c *tenantCell) failRead(n int) *readFault {
	fault := &readFault{n: n}
	c.rec.store = objectReadFault{c.client.store, fault, "tenants"}
	return fault
}

func (c *tenantCell) tick() {
	c.t.Helper()
	if _, err := c.rec.Reconcile(context.Background(), mineRequest); err != nil {
		c.t.Fatalf("reconcile: %v", err)
	}
}

func (c *tenantCell) reset() {
	c.tr.lastDesired = nil
	c.client.createdCellNetworkPolicies = nil
}

// pushedTenants returns the top-level folders of the last push, or nil when
// there was no push.
func (c *tenantCell) pushedTenants() []string {
	c.t.Helper()
	if c.tr.lastDesired == nil {
		return nil
	}
	manifest, err := items.ParseStrict(c.tr.lastDesired.ItemsYaml)
	if err != nil {
		c.t.Fatalf("parse the pushed items: %v", err)
	}
	var names []string
	for _, item := range manifest.Items {
		names = append(names, item.Name)
	}
	return names
}

// TestReconcile_TenantReadFaultKeepsTheCell pins that no failed read of a
// Tenant removes a tenant from the pushed state or from the NetworkPolicy of
// its cell. The mite deletes the jobs of a folder that a push leaves out.
func TestReconcile_TenantReadFaultKeepsTheCell(t *testing.T) {
	c := newTenantCell(t)
	both := []string{"payments", "search"}
	held := 0
	// Every read of the tick fails in turn, until a tick has no such read.
	for n := 1; ; n++ {
		c.reset()
		fault := c.failRead(n)
		// A new stream gets a push on each tick that can build one.
		c.tr.epoch++
		c.tick()
		if fault.calls < n {
			break
		}
		if got := c.pushedTenants(); got != nil && !slices.Equal(got, both) {
			t.Errorf("read %d: pushed folders = %v, want both tenants or no push", n, got)
		}
		if d := c.tr.lastDesired; d != nil && len(d.TenantHomes) != 2 {
			t.Errorf("read %d: %d tenant homes, want both tenants", n, len(d.TenantHomes))
		}
		for _, policy := range c.client.createdCellNetworkPolicies {
			if !slices.Equal(policy.AgentNamespaces, []string{"payments-ns", "search-ns"}) {
				t.Errorf("read %d: agent namespaces = %v, want both tenants or no write", n, policy.AgentNamespaces)
			}
		}
		got := storedController(t, c.client)
		if got.Status.Phase != v1alpha1.ControllerPhaseConnected {
			t.Fatalf("read %d: phase = %s, want Connected", n, got.Status.Phase)
		}
		if len(got.Status.Cell.Rehydration) != 2 {
			t.Errorf("read %d: %d rehydration entries, want both tenants", n, len(got.Status.Cell.Rehydration))
		}
		if c.tr.lastDesired != nil {
			continue
		}

		held++
		cond := findCondition(got.Status.Conditions, v1alpha1.ConditionBundleFailed)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "BundleResolutionFailed" ||
			!strings.Contains(cond.Message, `tenant "`) || !strings.Contains(cond.Message, "etcdserver: request timed out") {
			t.Errorf("read %d: BundleFailed = %+v, want True with the tenant and the cause", n, cond)
		}
		// The held tick records no delivery, so the next tick pushes.
		c.failRead(0)
		c.tick()
		if got := c.pushedTenants(); !slices.Equal(got, both) {
			t.Errorf("read %d: pushed folders after the fault = %v, want both tenants", n, got)
		}
		if cond := findCondition(storedController(t, c.client).Status.Conditions, v1alpha1.ConditionBundleFailed); cond != nil {
			t.Errorf("read %d: BundleFailed after the fault = %+v, want none", n, cond)
		}
	}
	if held != 2 {
		t.Errorf("%d ticks sent no push, want one for each tenant", held)
	}

	// A Tenant that does not exist leaves the cell.
	if err := crdstore.Delete[v1alpha1.Tenant](context.Background(), c.client.store, "search", ""); err != nil {
		t.Fatal(err)
	}
	c.reset()
	c.failRead(0)
	c.tick()
	if got := c.pushedTenants(); !slices.Equal(got, []string{"payments"}) {
		t.Errorf("pushed folders = %v, want only payments after the delete of search", got)
	}
	for _, policy := range c.client.createdCellNetworkPolicies {
		if !slices.Equal(policy.AgentNamespaces, []string{"payments-ns"}) {
			t.Errorf("agent namespaces = %v, want only payments-ns", policy.AgentNamespaces)
		}
	}
}

// TestCheckPluginRollFailed_TenantReadFaultGivesNoVerdict pins that a failed
// read of a Tenant leaves a recorded plugin roll failure as it is.
func TestCheckPluginRollFailed_TenantReadFaultGivesNoVerdict(t *testing.T) {
	c := newTenantCell(t)
	cr := storedController(t, c.client)
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type: v1alpha1.ConditionPluginRollFailed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPluginRollFailed,
	})
	verdict := func() metav1.ConditionStatus {
		c.rec.checkPluginRollFailed(context.Background(), cr, nil, testLogger())
		return findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginRollFailed).Status
	}

	c.failRead(everyCall)
	if got := verdict(); got != metav1.ConditionTrue {
		t.Errorf("PluginRollFailed = %s during the fault, want it kept", got)
	}
	c.failRead(0)
	if got := verdict(); got != metav1.ConditionFalse {
		t.Errorf("PluginRollFailed = %s after the fault, want False", got)
	}
}

// TestReconcile_ReadFaultWithTheApplyResultOnlyDelaysTheNextWave pins that a
// pass that drains the apply result of a new version, and then cannot resolve
// the bundle, stores the result. The next clean pass counts the version from
// the stored result, and the next wave opens.
func TestReconcile_ReadFaultWithTheApplyResultOnlyDelaysTheNextWave(t *testing.T) {
	for _, resource := range []string{"tenants", "composedbundles"} {
		t.Run(resource, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			seedAgentToken(s.client, "payments")
			tenant := pipelinesTenant("payments")
			seedTenantBundleContent(s.client, tenant, "payments-bundle", nil)
			crdstore.MustSeed(s.client.store, tenant)
			// The cell passes its configuration gate and rolls to a cell pod.
			s.client.existingSecrets["abase-mine"] = map[string][]byte{"access-key-id": []byte("a"), "secret-access-key": []byte("b")}
			s.rec.SetClaimGate("1")
			s.rec.SetArtifactSecretBase("abase")
			s.rec.SetBlobstoreURL("s3://my-bucket?region=us-east-1")
			s.update(func(cr *v1alpha1.Controller) {
				pinnedProfile(s.client, cr)
				cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
				cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}
			})
			seedClientCRDs(s.client)
			s.tick()
			s.tr.epoch++
			s.toConnected()
			s.apply()

			s.setBundle("waiting", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
			s.tick()
			s.checkWave("the version is pushed", false)
			sends := s.tr.sends

			fault := &readFault{n: everyCall}
			s.rec.store = objectReadFault{s.client.store, fault, resource}
			s.apply()
			s.rec.store = s.client.store
			if fault.calls == 0 || !s.conditionTrue(v1alpha1.ConditionBundleFailed) {
				t.Fatalf("%d failed reads and no BundleFailed, so the fault did not happen", fault.calls)
			}
			s.checkWave("the pass with the fault", false)

			s.tick()
			s.checkWave("the next clean pass", true)
			if s.tr.sends != sends {
				t.Errorf("sends = %d, want %d: the clean pass needs no push", s.tr.sends, sends)
			}
		})
	}
}
