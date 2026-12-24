package controller

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestApplyCellContent_ProjectsTenantAgentTokenAsSystemCredential is task
// 8.9's "the credential" acceptance clause: once the tenant agent's token
// Secret (created by the placement pass) carries a token value, the
// controller reconciler reads it and carries it on
// mat.CellCloudCredentials as the SYSTEM-scope secret-text credential
// varroa-cloud-<tenant> — without creating or modifying the ServiceAccount,
// its token Secret, or its RBAC. The controller reconciler only reads what
// the placement pass owns.
//
// mat.JenkinsYAML — the content the CASC ConfigMap write reads — carries no
// credential value (design D8): applyCellContent hands the credential to
// the caller through the separate field precisely so no code path that
// serializes mat.JenkinsYAML into a ConfigMap can pick it up.
// buildDesiredStateCommand is the only place that injects it, onto the
// mite-bound JcascYaml (TestBuildDesiredStateCommand_TenantCloudCredential
// covers that seam).
func TestApplyCellContent_ProjectsTenantAgentTokenAsSystemCredential(t *testing.T) {
	client := newTestClient()
	crdstore.MustSeed(client.store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Namespaces: []string{"payments-ns"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "jenkins-lts",
				AgentNamespace: "payments-ns",
			},
		},
	})
	// Simulate the placement pass's already-created, already-populated
	// token Secret.
	client.existingSecrets["varroa-agent-payments-token"] = map[string][]byte{
		"token": []byte("tok-abc123"),
	}

	rec := newTestReconciler(client)
	cr := cellControllerFixture()
	cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}
	mat := &bundle.MaterializedBundle{JenkinsYAML: ""}

	if err := rec.applyCellContent(context.Background(), cr, mat, nil); err != nil {
		t.Fatalf("applyCellContent: %v", err)
	}

	if len(mat.CellCloudCredentials) != 1 {
		t.Fatalf("expected exactly one CellCloudCredentials entry, got %d", len(mat.CellCloudCredentials))
	}
	cred := mat.CellCloudCredentials[0]
	if cred.ID != "varroa-cloud-payments" || cred.Secret != "tok-abc123" {
		t.Errorf("unexpected credential id %q, want varroa-cloud-payments", cred.ID)
		if cred.Secret != "tok-abc123" {
			t.Errorf("unexpected credential secret length %d", len(cred.Secret))
		}
	}
	if strings.Contains(mat.JenkinsYAML, "tok-abc123") || strings.Contains(mat.JenkinsYAML, "credentials:") {
		t.Errorf("expected no credential value in mat.JenkinsYAML (it feeds the CASC ConfigMap), length %d", len(mat.JenkinsYAML))
	}

	// The controller reconciler is not the owner: it must not create or
	// touch the ServiceAccount, its token Secret, or its RBAC.
	if len(client.serviceAccounts) != 0 {
		t.Errorf("controller reconciler must not create a ServiceAccount, got %v", client.serviceAccounts)
	}
	if len(client.agentRBACCalls) != 0 {
		t.Errorf("controller reconciler must not create agent RBAC, got %v", client.agentRBACCalls)
	}
}

// TestApplyCellContent_MissingTokenSkipsCredentialInjection asserts a
// tenant agent token Secret whose token key is not populated yet (the
// token controller has not caught up) is skipped, not an error.
func TestApplyCellContent_MissingTokenSkipsCredentialInjection(t *testing.T) {
	client := newTestClient()
	crdstore.MustSeed(client.store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Namespaces: []string{"payments-ns"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "jenkins-lts",
				AgentNamespace: "payments-ns",
			},
		},
	})
	// No existingSecrets entry: GetSecret returns (nil, nil) in the fake.

	rec := newTestReconciler(client)
	cr := cellControllerFixture()
	cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}
	mat := &bundle.MaterializedBundle{JenkinsYAML: ""}

	if err := rec.applyCellContent(context.Background(), cr, mat, nil); err != nil {
		t.Fatalf("applyCellContent: %v", err)
	}
	// The cloud still names credentialsId varroa-cloud-payments (it always
	// does — that is what "SYSTEM-scope credential" means to the cloud),
	// but no credentials.system.domainCredentials entry actually supplies
	// it while the token key is unpopulated.
	if strings.Contains(mat.JenkinsYAML, "credentials:") {
		t.Errorf("expected no credentials.system.domainCredentials entry while the token is unpopulated")
	}
	// With no token at all, the Tenant gets no cloud, so no build starts on it.
	if strings.Contains(mat.JenkinsYAML, tenantAgentEndpoint("payments", cr.Namespace, 0)) {
		t.Errorf("expected no cloud for payments while no token exists")
	}
}

// TestCellTenantCloudCredentialNeverReachesConfigMapButReachesMite is
// defect 4 / task 8.11's full-reconcile acceptance (design D8: "No secret
// value enters a ConfigMap"): a connected-phase reconcile of a cell with
// one placed tenant writes the tenant's cloud token into no ConfigMap the
// operator creates or updates, and into the JcascYaml of the desired-state
// command it pushes to the mite.
func TestCellTenantCloudCredentialNeverReachesConfigMapButReachesMite(t *testing.T) {
	t.Run("old token", func(t *testing.T) { runCellTenantCloudCredentialCase(t, false) })
	t.Run("cloud identity token", func(t *testing.T) { runCellTenantCloudCredentialCase(t, true) })
}

func runCellTenantCloudCredentialCase(t *testing.T, cloudIdentity bool) {
	client := newTestClientWithBundle()
	crdstore.MustSeed(client.store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Namespaces: []string{"payments-ns"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "jenkins-lts",
				AgentNamespace: "payments-ns",
			},
		},
	})
	const secretValue = "tok-cloud-secret-xyz"
	rec := newTestReconcilerWithTokenSigner(client)
	if cloudIdentity {
		rec.client = &secretObjectTestClient{testClient: client, objects: map[string]*corev1.Secret{
			"varroa-cloud-payments-token": ownedLauncherSecret("payments", secretValue),
		}}
	} else {
		client.existingSecrets["varroa-agent-payments-token"] = map[string][]byte{
			"token": []byte(secretValue),
		}
	}
	transport := &captureTransport{}
	rec.miteTransport = transport

	cr := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns", UID: testUID, CreationTimestamp: metav1.NewTime(time.Now())},
		Spec: v1alpha1.ControllerSpec{
			ComposedBundleRef: &v1alpha1.ComposedBundleRef{Name: "test-bundle"},
			Cell:              &v1alpha1.CellSpec{Enabled: true},
		},
		Status: v1alpha1.ControllerStatus{
			Phase:      v1alpha1.ControllerPhaseConnected,
			Conditions: []v1alpha1.ControllerCondition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "MiteConnected"}},
			Cell:       &v1alpha1.CellStatus{Tenants: []string{"payments"}},
		},
	}

	if err := rec.reconcileController(context.Background(), cr); err != nil {
		t.Fatalf("reconcileController: %v", err)
	}

	if transport.lastDesired == nil || !strings.Contains(transport.lastDesired.JcascYaml, secretValue) {
		t.Fatalf("expected the desired-state command's JcascYaml to carry the credential (command present: %v)", transport.lastDesired != nil)
	}
	for name, data := range client.configMapData {
		for key, val := range data {
			if strings.Contains(val, secretValue) {
				t.Errorf("credential value leaked into ConfigMap %q key %q", name, key)
			}
		}
	}
}

// secretObjectTestClient adds the whole-Secret read to the test client. Other
// tests keep a client with no such method, so the reader is absent for them.
type secretObjectTestClient struct {
	*testClient
	objects map[string]*corev1.Secret
	err     error
}

func (c *secretObjectTestClient) GetSecretObject(_ context.Context, name, _ string) (*corev1.Secret, error) {
	if c.err != nil {
		return nil, c.err
	}
	secret, ok := c.objects[name]
	if !ok {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	return secret, nil
}

func TestTenantLauncherCredentialID(t *testing.T) {
	const token = "tok-fixed-value"
	id := tenantLauncherCredentialID("payments", token)
	if again := tenantLauncherCredentialID("payments", token); again != id {
		t.Fatalf("one token gave two credential ids")
	}
	const prefix = "varroa-cloud-payments-"
	if !strings.HasPrefix(id, prefix) {
		t.Fatalf("credential id %q does not start with %q", id, prefix)
	}
	hash := strings.TrimPrefix(id, prefix)
	if len(hash) != 8 {
		t.Fatalf("credential id %q: hash part has %d characters, want 8", id, len(hash))
	}
	if _, err := hex.DecodeString(hash); err != nil {
		t.Fatalf("credential id %q: hash part is not hex: %v", id, err)
	}
	if strings.Contains(id, token) {
		t.Fatalf("credential id carries the token value")
	}
	if other := tenantLauncherCredentialID("payments", "tok-other-value"); other == id {
		t.Errorf("another token gave the same credential id")
	}
}

func TestTenantLauncherToken(t *testing.T) {
	tenant := &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "uid-payments"}}
	owned := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: "varroa-cloud-payments-token",
				Labels: map[string]string{
					v1alpha1.LabelManagedBy:  "tenant",
					v1alpha1.LabelTenantName: "payments",
				},
			},
			Data: data,
		}
	}
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments-token"},
		Data:       map[string][]byte{"token": []byte("tok-foreign")},
	}
	boom := errors.New("api server unavailable")

	cases := []struct {
		name    string
		client  *secretObjectTestClient
		want    string
		wantErr error
	}{
		{name: "absent", client: &secretObjectTestClient{objects: map[string]*corev1.Secret{}}},
		{name: "foreign owner", client: &secretObjectTestClient{objects: map[string]*corev1.Secret{"varroa-cloud-payments-token": foreign}}},
		{name: "no token yet", client: &secretObjectTestClient{objects: map[string]*corev1.Secret{"varroa-cloud-payments-token": owned(map[string][]byte{"token": nil})}}},
		{name: "present", client: &secretObjectTestClient{objects: map[string]*corev1.Secret{"varroa-cloud-payments-token": owned(map[string][]byte{"token": []byte("tok-launcher")})}}, want: "tok-launcher"},
		{name: "read error", client: &secretObjectTestClient{err: boom}, wantErr: boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newTestClient()
			tc.client.testClient = base
			rec := newTestReconciler(base)
			rec.client = tc.client
			got, err := rec.tenantLauncherToken(context.Background(), tenant)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("tenantLauncherToken: %v", err)
			}
			if got != tc.want {
				t.Errorf("token does not match the expected value for case %q", tc.name)
			}
		})
	}
}

// seedAgentToken gives each named tenant an old token Secret, so that its
// cloud keeps its credential when no cloud identity token exists.
func seedAgentToken(client *testClient, tenants ...string) {
	for _, name := range tenants {
		client.existingSecrets["varroa-agent-"+name+"-token"] = map[string][]byte{"token": []byte("tok")}
	}
}

// ownedLauncherSecret returns the token Secret of the cloud identity of
// tenant, owned by that Tenant through its labels.
func ownedLauncherSecret(tenant, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: tenantLauncherTokenSecretName(tenant),
			Labels: map[string]string{
				v1alpha1.LabelManagedBy:  "tenant",
				v1alpha1.LabelTenantName: tenant,
			},
		},
		Data: map[string][]byte{"token": []byte(token)},
	}
}

// assembleCloudsFor runs the cell assembly for the named tenants.
func assembleCloudsFor(t *testing.T, rec *Reconciler, cr *v1alpha1.Controller, tenants ...string) assembleCellState {
	t.Helper()
	list := make([]*v1alpha1.Tenant, 0, len(tenants))
	for _, name := range tenants {
		list = append(list, pipelinesTenant(name))
	}
	state, err := rec.assembleCellContent(context.Background(), cr, list, nil, "")
	if err != nil {
		t.Fatalf("assembleCellContent: %v", err)
	}
	return state
}

// credentialIDs returns the credential ids of a state. Tests print ids only,
// never a credential value.
func stateCredentialIDs(state assembleCellState) []string {
	ids := make([]string, 0, len(state.CloudCredentials))
	for _, c := range state.CloudCredentials {
		ids = append(ids, c.ID)
	}
	return ids
}

func cloudNames(state assembleCellState) []string {
	names := make([]string, 0, len(state.Clouds))
	for _, c := range state.Clouds {
		names = append(names, c.Name)
	}
	return names
}

// TestAssembleCellContent_KeepsTheOldToken is "An upgraded Tenant keeps its
// cloud": with no cloud identity token, the old token keeps its cloud and
// its old credential id.
func TestAssembleCellContent_KeepsTheOldToken(t *testing.T) {
	base := newTestClient()
	base.existingSecrets["varroa-agent-payments-token"] = map[string][]byte{"token": []byte("tok-old")}
	rec := newTestReconciler(base)

	state := assembleCloudsFor(t, rec, cellControllerFixture(), "payments")
	if got := cloudNames(state); len(got) != 1 || got[0] != "payments" {
		t.Fatalf("clouds = %v, want [payments]", got)
	}
	if id := state.Clouds[0].CredentialsID; id != "varroa-cloud-payments" {
		t.Errorf("credentials id = %q, want varroa-cloud-payments", id)
	}
	if len(state.CloudCredentials) != 1 || state.CloudCredentials[0].ID != "varroa-cloud-payments" {
		t.Errorf("credential ids = %v, want [varroa-cloud-payments]", stateCredentialIDs(state))
	}
}

// TestAssembleCellContent_UsesTheCloudToken is "A cloud token replaces the
// old token" and "The cloud and its credential carry one id". The old Secret
// is never read, and two member cells get the same id.
func TestAssembleCellContent_UsesTheCloudToken(t *testing.T) {
	base := newTestClient()
	base.existingSecrets["varroa-agent-payments-token"] = map[string][]byte{"token": []byte("tok-old")}
	rec := newTestReconciler(base)
	rec.client = &secretObjectTestClient{testClient: base, objects: map[string]*corev1.Secret{
		"varroa-cloud-payments-token": ownedLauncherSecret("payments", "tok-cloud"),
	}}

	ids := make([]string, 0, 2)
	for _, name := range []string{"cell-a", "cell-b"} {
		cr := cellControllerFixture()
		cr.Name = name
		state := assembleCloudsFor(t, rec, cr, "payments")
		if len(state.Clouds) != 1 || len(state.CloudCredentials) != 1 {
			t.Fatalf("cell %s: clouds %v, credential ids %v, want one of each", name, cloudNames(state), stateCredentialIDs(state))
		}
		if cloudID, credID := state.Clouds[0].CredentialsID, state.CloudCredentials[0].ID; cloudID != credID {
			t.Errorf("cell %s: cloud names credentials id %q, the credential has id %q", name, cloudID, credID)
		}
		ids = append(ids, state.CloudCredentials[0].ID)
	}
	if ids[0] != ids[1] {
		t.Errorf("member cells got different credential ids: %q and %q", ids[0], ids[1])
	}
	if !strings.HasPrefix(ids[0], "varroa-cloud-payments-") {
		t.Errorf("credential id %q does not name the tenant cloud", ids[0])
	}
	if n := base.getSecretCalls["varroa-agent-payments-token"]; n != 0 {
		t.Errorf("the old token Secret was read %d times, want 0", n)
	}
}

// TestAssembleCellContent_WaitsForTheToken is "A new Tenant waits for its
// token": payments has no token yet, so its cloud is absent. After its token
// exists, both clouds are present.
func TestAssembleCellContent_WaitsForTheToken(t *testing.T) {
	base := newTestClient()
	fake := &secretObjectTestClient{testClient: base, objects: map[string]*corev1.Secret{
		"varroa-cloud-search-token": ownedLauncherSecret("search", "tok-search"),
	}}
	rec := newTestReconciler(base)
	rec.client = fake
	cr := cellControllerFixture()

	if got := cloudNames(assembleCloudsFor(t, rec, cr, "payments", "search")); len(got) != 1 || got[0] != "search" {
		t.Fatalf("before the token: clouds = %v, want [search]", got)
	}

	fake.objects["varroa-cloud-payments-token"] = ownedLauncherSecret("payments", "tok-payments")
	if got := cloudNames(assembleCloudsFor(t, rec, cr, "payments", "search")); len(got) != 2 || got[0] != "payments" || got[1] != "search" {
		t.Errorf("after the token: clouds = %v, want [payments search]", got)
	}
}

// TestAssembleCellContent_ForeignSecret is "A Secret of another owner gives no
// token": a launcher Secret that the Tenant does not own counts as absent.
func TestAssembleCellContent_ForeignSecret(t *testing.T) {
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments-token"},
		Data:       map[string][]byte{"token": []byte("tok-foreign")},
	}

	t.Run("with the old token", func(t *testing.T) {
		base := newTestClient()
		base.existingSecrets["varroa-agent-payments-token"] = map[string][]byte{"token": []byte("tok-old")}
		rec := newTestReconciler(base)
		rec.client = &secretObjectTestClient{testClient: base, objects: map[string]*corev1.Secret{"varroa-cloud-payments-token": foreign}}

		state := assembleCloudsFor(t, rec, cellControllerFixture(), "payments")
		if len(state.CloudCredentials) != 1 || state.CloudCredentials[0].ID != "varroa-cloud-payments" {
			t.Fatalf("credential ids = %v, want [varroa-cloud-payments]", stateCredentialIDs(state))
		}
	})

	t.Run("without the old token", func(t *testing.T) {
		base := newTestClient()
		rec := newTestReconciler(base)
		rec.client = &secretObjectTestClient{testClient: base, objects: map[string]*corev1.Secret{"varroa-cloud-payments-token": foreign}}

		state := assembleCloudsFor(t, rec, cellControllerFixture(), "payments")
		if len(state.Clouds) != 0 || len(state.CloudCredentials) != 0 {
			t.Errorf("clouds %v, %d credentials, want none", cloudNames(state), len(state.CloudCredentials))
		}
	})
}

// TestResolveBundle_FailedTokenRead is "A failed read keeps the last pushed
// state": an API read error of the cloud identity Secret fails the bundle
// resolution. The caller maps the error to BundleFailed with reason
// BundleResolutionFailed. The message names the Tenant and the Secret.
func TestResolveBundle_FailedTokenRead(t *testing.T) {
	base := newTestClientWithBundle()
	crdstore.MustSeed(base.store, pipelinesTenant("payments"))
	rec := newTestReconciler(base)
	rec.client = &secretObjectTestClient{testClient: base, err: errors.New("internal error")}
	cr := cellControllerFixture()
	cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}

	_, _, _, _, err := rec.resolveBundleForController(context.Background(), cr)
	if err == nil {
		t.Fatalf("resolveBundleForController succeeded, want a failed token read")
	}
	if !strings.Contains(err.Error(), `tenant "payments"`) || !strings.Contains(err.Error(), "varroa-cloud-payments-token") {
		t.Errorf("error %q does not name the tenant and the Secret", err.Error())
	}
}
