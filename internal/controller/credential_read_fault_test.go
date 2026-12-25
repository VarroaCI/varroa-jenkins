package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// credentialReadFault fails lists of Secrets and reads of their annotations in
// one namespace, or in each namespace when namespace is empty.
type credentialReadFault struct {
	*testClient
	namespace string
	// selector, when set, limits the fault to the lists with this selector.
	selector string
	n, calls int
	cause    error
}

func (c *credentialReadFault) fail(namespace string) error {
	if c.namespace != "" && c.namespace != namespace {
		return nil
	}
	c.calls++
	if c.n == everyCall || c.n == c.calls {
		return c.cause
	}
	return nil
}

func (c *credentialReadFault) ListSecrets(ctx context.Context, namespace, selector string) ([]map[string][]byte, error) {
	if c.selector == "" || c.selector == selector {
		if err := c.fail(namespace); err != nil {
			return nil, err
		}
	}
	return c.testClient.ListSecrets(ctx, namespace, selector)
}

func (c *credentialReadFault) GetSecretAnnotations(ctx context.Context, name, namespace string) (map[string]string, error) {
	if c.selector == "" {
		if err := c.fail(namespace); err != nil {
			return nil, err
		}
	}
	return c.testClient.GetSecretAnnotations(ctx, name, namespace)
}

// newCredentialCell is a tenant cell whose desired state holds one of each
// credential that the operator reads from a labelled Secret: a credential of
// each tenant, the key of an ssh runner of payments, the login of a pool
// library, and the login of the pool mail.
func newCredentialCell(t *testing.T) *tenantCell {
	t.Helper()
	c := newTenantCell(t)
	for _, tenant := range []string{"payments", "search"} {
		seedTenantCredentialSecretIn(t, c.client, tenant+"-ns", tenant+"-secret-name",
			map[string]string{annotationCredentialID: tenant + "-credential", annotationCredentialKind: credentialKindSecretText},
			map[string][]byte{"secret": []byte(tenant + "-value")})
	}
	for name, label := range map[string]string{
		"runner-secret-name":  "varroa.dev/runner-credential",
		"library-secret-name": "varroa.dev/pool-library-credential",
		"mail-secret-name":    "varroa.dev/pool-mail-credential",
	} {
		namespace := c.rec.getOperatorNamespace()
		if name == "runner-secret-name" {
			namespace = "payments-ns"
		}
		c.client.labeledSecrets = append(c.client.labeledSecrets, labeledSecretFixture{
			name: name, namespace: namespace, labels: map[string]string{label: "true"},
		})
		c.client.existingSecrets[name] = map[string][]byte{"username": []byte("login"), "password": []byte(name + "-value")}
	}
	c.client.existingSecrets["runner-secret-name"] = map[string][]byte{"username": []byte("login"), "privateKey": []byte("runner-value")}

	cr := storedController(t, c.client)
	payments, err := crdstore.Get[v1alpha1.Tenant](context.Background(), c.client.store, "payments", "")
	if err != nil {
		t.Fatal(err)
	}
	payments.Status.Placement = &v1alpha1.TenantPlacementStatus{Cell: cr.Name, CellNamespace: cr.Namespace}
	crdstore.MustSeed(c.client.store, payments)
	runner := runnerSSHRunner()
	runner.Spec.CredentialRef = "runner-secret-name"
	crdstore.MustSeed(c.client.store, runner)
	crdstore.MustSeed(c.client.store, &v1alpha1.CellPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
		Spec: v1alpha1.CellPoolSpec{
			Libraries: []v1alpha1.CellPoolLibrary{{
				Name: "platform-lib", Remote: "https://example.com/lib.git", DefaultVersion: "main", CredentialRef: "library-secret-name",
			}},
			Mail: &v1alpha1.CellPoolMail{Host: "smtp.example.com", From: "ci@example.com", CredentialRef: "mail-secret-name"},
		},
	})
	cr.Labels = map[string]string{cells.LabelCellPool: "pool-a", v1alpha1.LabelControllerName: cr.Name}
	crdstore.MustSeed(c.client.store, cr)
	c.client.configMapData[profileSetConfigMap] = map[string]string{"plugins.yaml": `plugins:
  - {artifactId: git, version: "1"}
  - {artifactId: pipeline-groovy-lib, version: "1"}
  - {artifactId: artifact-manager-s3, version: "1"}
  - {artifactId: mailer, version: "1"}
  - {artifactId: email-ext, version: "1"}
`}
	return c
}

// failCredentialRead makes read n of a Secret fail with cause.
func (c *tenantCell) failCredentialRead(namespace string, n int, cause error) *credentialReadFault {
	fault := &credentialReadFault{testClient: c.client, namespace: namespace, n: n, cause: cause}
	c.rec.client = fault
	return fault
}

// missingCredentials names each credential that the last push leaves out.
func (c *tenantCell) missingCredentials() []string {
	var missing []string
	d := c.tr.lastDesired
	for _, value := range []string{"payments-value", "search-value"} {
		if !strings.Contains(d.ItemsYaml, value) {
			missing = append(missing, value)
		}
	}
	for _, value := range []string{"payments-win-1", "runner-value", "library-secret-name-value", "platform-lib", "mail-secret-name-value"} {
		if !strings.Contains(d.JcascYaml, value) {
			missing = append(missing, value)
		}
	}
	return missing
}

// TestReconcile_CredentialReadFaultKeepsTheCell pins that no failed read of a
// credential Secret leaves a credential, a runner, a pool library, or the pool
// mail out of a push, or a runner out of the NetworkPolicy.
func TestReconcile_CredentialReadFaultKeepsTheCell(t *testing.T) {
	c := newCredentialCell(t)
	cause := errors.New(`Get "https://api/namespaces/payments-ns/secrets/payments-secret-name": connection refused`)
	reads := 0
	// Every read of the tick fails in turn, until a tick has no such read.
	for n := 1; ; n++ {
		c.reset()
		fault := c.failCredentialRead("", n, cause)
		// A new stream gets a push on each tick that can build one.
		c.tr.epoch++
		c.tick()
		if fault.calls < n {
			break
		}
		reads++
		if c.tr.lastDesired != nil {
			t.Errorf("read %d: the push leaves out %v, want no push", n, c.missingCredentials())
		}
		for _, policy := range c.client.createdCellNetworkPolicies {
			if len(policy.RunnerPeers) != 1 {
				t.Errorf("read %d: runner peers = %v, want one or no write", n, policy.RunnerPeers)
			}
		}
		got := storedController(t, c.client)
		cond := findCondition(got.Status.Conditions, v1alpha1.ConditionBundleFailed)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "BundleResolutionFailed" ||
			!strings.Contains(cond.Message, "credential Secret read failed") {
			t.Errorf("read %d: BundleFailed = %+v, want True with the failed read", n, cond)
		} else if strings.Contains(cond.Message, "secret-name") || strings.Contains(cond.Message, "://") {
			t.Errorf("read %d: the condition holds the text of the error: %s", n, cond.Message)
		}

		// The held tick records no delivery, so the next tick pushes.
		c.failCredentialRead("", 0, nil)
		c.tick()
		if c.tr.lastDesired == nil {
			t.Fatalf("read %d: no push after the fault", n)
		}
		if missing := c.missingCredentials(); len(missing) != 0 {
			t.Errorf("read %d: the push after the fault leaves out %v", n, missing)
		}
		if cond := findCondition(storedController(t, c.client).Status.Conditions, v1alpha1.ConditionBundleFailed); cond != nil {
			t.Errorf("read %d: BundleFailed after the fault = %+v, want none", n, cond)
		}
	}
	// One list for the runner, one list and one annotation read for each
	// tenant, and one list each for the pool library and the pool mail.
	if reads != 7 {
		t.Errorf("%d credential reads in a tick, want 7", reads)
	}
}

// TestReconcile_RefusedCredentialReadDoesNotHoldTheCell pins that a lasting
// refusal for the namespace of one tenant leaves out only the credentials of
// that tenant. The other tenant still gets its push.
func TestReconcile_RefusedCredentialReadDoesNotHoldTheCell(t *testing.T) {
	c := newCredentialCell(t)
	c.failCredentialRead("payments-ns", everyCall,
		apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "payments-secret-name", errors.New("no rule")))
	c.tr.epoch++
	c.tick()

	if c.tr.lastDesired == nil {
		t.Fatal("no push, want the state of the other tenant")
	}
	if got := c.pushedTenants(); !slices.Equal(got, []string{"payments", "search"}) {
		t.Errorf("pushed folders = %v, want both tenants", got)
	}
	if got, want := c.missingCredentials(), []string{"payments-value", "payments-win-1", "runner-value"}; !slices.Equal(got, want) {
		t.Errorf("the push leaves out %v, want %v", got, want)
	}
	status := storedController(t, c.client).Status
	if cond := findCondition(status.Conditions, v1alpha1.ConditionBundleFailed); cond != nil {
		t.Errorf("BundleFailed = %+v, want none", cond)
	}
	warnings := filterTenantWarnings(status.Cell.TenantWarnings, v1alpha1.TenantReasonCredentialSkipped)
	if len(warnings) != 1 || warnings[0].Tenant != "payments" || !strings.Contains(warnings[0].Message, "Forbidden") {
		t.Errorf("CredentialSkipped warnings = %+v, want one for payments with the refusal", warnings)
	}
}

// TestReconcile_RefusedPoolSecretReadNamesTheClassOnly pins that the
// conditions of a refused pool Secret list hold no text of the error.
func TestReconcile_RefusedPoolSecretReadNamesTheClassOnly(t *testing.T) {
	c := newCredentialCell(t)
	c.failCredentialRead(c.rec.getOperatorNamespace(), everyCall, apierrors.NewForbidden(
		schema.GroupResource{Resource: "secrets"}, "library-secret-name", errors.New("https://api/secrets/library-secret-name")))
	c.tr.epoch++
	c.tick()

	if got, want := c.missingCredentials(), []string{"library-secret-name-value", "platform-lib", "mail-secret-name-value"}; !slices.Equal(got, want) {
		t.Errorf("the push leaves out %v, want %v", got, want)
	}
	for _, conditionType := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionPoolLibraries, v1alpha1.ConditionPoolMail} {
		cond := findCondition(storedController(t, c.client).Status.Conditions, conditionType)
		if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "Forbidden") {
			t.Errorf("%s = %+v, want False with the class", conditionType, cond)
		} else if strings.Contains(cond.Message, "secret-name") || strings.Contains(cond.Message, "://") {
			t.Errorf("%s holds the text of the error: %s", conditionType, cond.Message)
		}
	}
}

// TestReconcile_ReprovisionDuringAReadFaultRollsNoPod pins that a reprovision
// writes no StatefulSet while a read fault holds the push. A new cell pod
// holds no state, so it would stay empty until the read works. A provisioning
// pass repeats each read except the one of the runners, so only a fault of
// that read must keep the controller out of Provisioning.
func TestReconcile_ReprovisionDuringAReadFaultRollsNoPod(t *testing.T) {
	fault := errors.New("connection refused")
	for _, tc := range []struct {
		name  string
		fail  func(c *tenantCell)
		phase v1alpha1.ControllerPhase
	}{
		{"runner credential", func(c *tenantCell) {
			c.failCredentialRead("payments-ns", everyCall, fault).selector = "varroa.dev/runner-credential=true"
		}, v1alpha1.ControllerPhaseConnected},
		{"tenant credential", func(c *tenantCell) {
			c.failCredentialRead("search-ns", everyCall, fault)
		}, v1alpha1.ControllerPhaseProvisioning},
		{"pool credential", func(c *tenantCell) {
			c.failCredentialRead(c.rec.getOperatorNamespace(), everyCall, fault)
		}, v1alpha1.ControllerPhaseProvisioning},
		{"Tenant", func(c *tenantCell) { c.failRead(everyCall) }, v1alpha1.ControllerPhaseProvisioning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCredentialCell(t)
			c.client.existingSecrets["abase-mine"] = map[string][]byte{"access-key-id": []byte("a"), "secret-access-key": []byte("b")}
			c.rec.SetClaimGate("1")
			c.rec.SetArtifactSecretBase("abase")
			c.rec.SetBlobstoreURL("s3://my-bucket?region=us-east-1")
			reprovision := func() {
				if err := c.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
					t.Fatal(err)
				}
			}
			c.client.statefulSets = nil

			reprovision()
			tc.fail(c)
			c.tick()
			if got := storedController(t, c.client).Status.Phase; got != tc.phase {
				t.Errorf("phase after the held pass = %s, want %s", got, tc.phase)
			}
			// The fault lasts. A provisioning pass answers its error.
			_, err := c.rec.Reconcile(context.Background(), mineRequest)
			if (err != nil) != (tc.phase == v1alpha1.ControllerPhaseProvisioning) {
				t.Errorf("second pass of the fault: %v", err)
			}
			if len(c.client.statefulSets) != 0 {
				t.Errorf("StatefulSet writes during the fault = %v, want none", c.client.statefulSets)
			}

			// The read works again. A request that the held pass lost is sent again.
			c.failRead(0)
			c.failCredentialRead("", 0, nil)
			if tc.phase == v1alpha1.ControllerPhaseConnected {
				reprovision()
				c.tick()
			}
			c.tick()
			if len(c.client.statefulSets) == 0 {
				t.Error("no StatefulSet write after the fault, want the requested one")
			}
		})
	}
}

// TestCheckPluginRollFailed_CredentialReadFaultGivesNoVerdict pins that a
// failed read of a credential Secret leaves a recorded plugin roll failure as
// it is.
func TestCheckPluginRollFailed_CredentialReadFaultGivesNoVerdict(t *testing.T) {
	c := newCredentialCell(t)
	cr := storedController(t, c.client)
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type: v1alpha1.ConditionPluginRollFailed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPluginRollFailed,
	})
	for _, namespace := range []string{"payments-ns", c.rec.getOperatorNamespace()} {
		c.failCredentialRead(namespace, everyCall, errors.New("connection refused"))
		c.rec.checkPluginRollFailed(context.Background(), cr, nil, testLogger())
		if got := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginRollFailed).Status; got != metav1.ConditionTrue {
			t.Errorf("PluginRollFailed = %s during a fault in %s, want it kept", got, namespace)
		}
	}
}
