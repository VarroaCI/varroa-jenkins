package mcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// guardRecordReader is a non-nil recordstore.Reader for the one method a
// guarded tool calls before its activity emit. run_pipeline resolves the
// job's home member, so JobHome is implemented here; the two run input
// tools read the run they answer, so GetRun answers one. Every other
// method comes from the embedded nil interface and must stay uncalled.
type guardRecordReader struct{ recordstore.Reader }

// JobHome answers slot 0, which is the tenant reference the guard's own
// resolver already hands the tool. The guard asserts the activity emit,
// not the placement, so the answer only needs to leave the reference
// unchanged.
func (guardRecordReader) JobHome(_ context.Context, _, _, _ string) (recordstore.JobHome, error) {
	return recordstore.JobHome{}, nil
}

// JobInventory answers the zero inventory, which holds no known set. The
// scan's target check then passes for the guard's job.
func (guardRecordReader) JobInventory(_ context.Context, _, _ string) (recordstore.JobInventory, error) {
	return recordstore.JobInventory{}, nil
}

// guardReplayRunID names the one run the guard answers as a completed,
// replicated run, which replay_run needs. Every other identifier answers
// a RUNNING run.
const guardReplayRunID = "replay-source"

// guardFailedRunID names the one run the guard answers as a FAILURE run,
// which dismiss_run_failure needs.
const guardFailedRunID = "failed-run"

// GetRun answers one RUNNING run for any identifier. The tenant matches
// the guard resolver's fixed reference, and the build number is the one
// an input answers. guardReplayRunID answers a completed run whose record
// names one build.xml, which guardBlobStore serves.
func (guardRecordReader) GetRun(_ context.Context, runID string) (recordstore.Run, []recordstore.Stage, error) {
	buildNumber := int64(7)
	if runID == guardFailedRunID {
		failure := "FAILURE"
		return recordstore.Run{
			RunID: runID, Cluster: "core", Namespace: "team-a", Cell: "obj",
			Tenant: "team-a/obj", JobPath: "build", Status: "COMPLETED", Result: &failure, BuildNumber: &buildNumber,
		}, nil, nil
	}
	if runID == guardReplayRunID {
		return recordstore.Run{
			RunID: runID, Cluster: "core", Namespace: "team-a", Cell: "obj",
			Tenant: "team-a/obj", JobPath: "build", Status: "COMPLETED", BuildNumber: &buildNumber,
			Payload: json.RawMessage(`{"mesh":{"files":[{"relpath":"build/builds/7/build.xml","bytes":200,"seq":1,"state_gen":1,"epoch":1}]},"run.completed":{"payload":{"restart_stages":["deploy"]}}}`),
		}, nil, nil
	}
	return recordstore.Run{
		RunID: runID, Cluster: "core", Namespace: "team-a", Cell: "obj",
		Tenant: "team-a/obj", JobPath: "build", Status: "RUNNING", BuildNumber: &buildNumber,
	}, nil, nil
}

// ListAllFleetLocks answers the one lock release_fleet_lock names, so its
// pre-read finds the lock's cluster.
func (guardRecordReader) ListAllFleetLocks(_ context.Context) ([]recordstore.FleetLock, error) {
	return []recordstore.FleetLock{{Name: "team-a/obj/deploy", RunID: "obj", Cluster: "core",
		Tenant: "team-a/obj", JobPath: "build", State: recordstore.FleetLockStateReleasing}}, nil
}

// guardFleetLockReleaser answers every force release as released, so
// release_fleet_lock reaches its emit.
type guardFleetLockReleaser struct{}

func (guardFleetLockReleaser) ForceRelease(_ context.Context,
	req recordstore.FleetLockForceReleaseRequest) (recordstore.FleetLockForceReleaseResponse, error) {
	return recordstore.FleetLockForceReleaseResponse{
		Outcome: recordstore.FleetLockForceReleased, Cluster: "core", Tenant: "team-a/obj", JobPath: "build",
	}, nil
}

// guardBlobStore answers one sandboxed build.xml for every range read,
// the read a run-state object takes, so replay_run's eligibility rules
// pass.
type guardBlobStore struct{ blob.Store }

func (guardBlobStore) NewRangeReader(_ context.Context, _ string, _, _ int64) (io.ReadCloser, error) {
	doc := "<flow-build><execution><script>echo 'source'</script><sandbox>true</sandbox></execution></flow-build>"
	return io.NopCloser(strings.NewReader(doc)), nil
}

// guardTenantResolver is a fixed-answer api.TenantResolver for
// run_pipeline: every tenant resolves to the one write-admitted tenant
// guardAuthorizer's wildcard grant covers, and folder "" admits any job
// path.
type guardTenantResolver struct{ ref api.TenantRef }

func (g *guardTenantResolver) Resolve(_ context.Context, _ *auth.Claims, tenant string) ([]api.TenantRef, error) {
	if tenant == "proposal-team" {
		return []api.TenantRef{{Tenant: tenant, TenantName: tenant, Folder: tenant, Cluster: "core"}}, nil
	}
	return []api.TenantRef{g.ref}, nil
}

func (g *guardTenantResolver) ResolveRun(_ context.Context, _ *auth.Claims, _ recordstore.Run) (api.TenantRef, error) {
	return g.ref, nil
}

// guardTransport is a transport.Transport that accepts every
// SendImperative call, so run_pipeline's publish step succeeds.
type guardTransport struct{ transport.Transport }

func (g *guardTransport) SendImperative(_ context.Context, _, _ string, _ *mitev1.ImperativeCommand) error {
	return nil
}

// sourceOverride pins the expected activity Source for mutating tools whose
// underlying shared business logic stamps Source itself rather than
// delegating to emitActivity's "mcp" default. promote_version_candidate calls
// api.PromoteVersionCandidate — shared with the HTTP promote handler — which
// stamps Source: "operator" per
// specs/profile-candidate-promotion/spec.md: the event describes the
// operator-owned CRD state transition, with the actor recorded in Message
// instead, so an HTTP-triggered and an MCP-triggered promotion produce
// byte-identical events.
var sourceOverride = map[string]string{
	"promote_version_candidate": "operator",
	"post_review":               "tenant_agent", // the caller is a run, an agent principal
}

func expectedSourceFor(name string) string {
	if s, ok := sourceOverride[name]; ok {
		return s
	}
	return "mcp"
}

// guardConfigBrood implements the ConfigBrood methods the mutating tools reach.
// It embeds the interface so the rest need no body; an unexpected call
// nil-panics, which the per-tool subtest isolates to one row.
type guardConfigBrood struct{ api.ConfigBrood }

// guardAssistantOperator answers an absent AssistantConfig and stores nothing,
// so update_assistant_config reaches its emit call.
type guardAssistantOperator struct{}

func (guardAssistantOperator) GetAssistantConfig(context.Context, string) (*v1alpha1.AssistantConfig, error) {
	return nil, nil
}

func (guardAssistantOperator) UpdateAssistantConfig(_ context.Context, _ string, obj *v1alpha1.AssistantConfig) (*v1alpha1.AssistantConfig, error) {
	out := obj.DeepCopy()
	out.ResourceVersion = "1"
	return out, nil
}

func (g *guardConfigBrood) SyncCatalogSource(_ context.Context, _ string, _ bus.CatalogSyncRequest) error {
	return nil
}

// The config write tools of the four writable kinds send every write, the local
// cluster too, through these methods. Each one accepts the write.

func (g *guardConfigBrood) CreateComposedBundle(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) UpdateComposedBundle(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) DeleteComposedBundle(_ context.Context, _, _, _ string) error { return nil }

func (g *guardConfigBrood) CreateCatalogSource(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) UpdateCatalogSource(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) DeleteCatalogSource(_ context.Context, _, _, _ string) error { return nil }

func (g *guardConfigBrood) CreateJenkinsRole(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) UpdateJenkinsRole(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) DeleteJenkinsRole(_ context.Context, _, _ string) error { return nil }

func (g *guardConfigBrood) CreateJenkinsRoleBinding(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) UpdateJenkinsRoleBinding(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) DeleteJenkinsRoleBinding(_ context.Context, _, _ string) error { return nil }

func (g *guardConfigBrood) CreateVersionProfile(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) GetVersionProfile(_ context.Context, _, name string) (json.RawMessage, error) {
	return json.RawMessage(`{"apiVersion":"varroa.dev/v1alpha1","kind":"JenkinsVersionProfile","metadata":{"name":"` + name + `","resourceVersion":"1"},"spec":{}}`), nil
}

func (g *guardConfigBrood) UpdateVersionProfile(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (g *guardConfigBrood) DeleteVersionProfile(_ context.Context, _, _ string) error { return nil }

func (g *guardConfigBrood) UpdateProvisioningDefaults(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

// GetProvisioningDefaults answers not-found, so the update starts from an empty
// spec and reaches its emit call.
func (g *guardConfigBrood) GetProvisioningDefaults(_ context.Context, _, _ string) (json.RawMessage, error) {
	return nil, &api.BroodError{Code: bus.CodeNotFound, Msg: "not found"}
}

// guardReconciler implements controller.ReconcilerAPI for the two controller
// action tools. Every method is a no-op that reports success so the tool
// reaches its emit call.
type guardReconciler struct{}

func (g *guardReconciler) TriggerReconcile(_ context.Context, _, _, _ string) error { return nil }
func (g *guardReconciler) Reprovision(_ context.Context, _, _, _ string) error      { return nil }

func (g *guardReconciler) ApproveRestart(_ context.Context, _, _, _, _, _ string) error { return nil }
func (g *guardReconciler) ApproveDeletion(_ context.Context, _, _, _, _ string) error {
	return nil
}
func (g *guardReconciler) Hibernate(_ context.Context, _, _, _ string) error { return nil }
func (g *guardReconciler) Wake(_ context.Context, _, _, _ string) error {
	return nil
}

// guardTaskRun is the running run that cancel_agent_task_run ends.
var guardTaskRun = uuid.MustParse("019a0000-0000-7000-8000-000000000001")

// guardTaskStore returns a session store that holds guardTaskRun.
func guardTaskStore(t *testing.T) agentstore.Store {
	t.Helper()
	st := agentstore.NewMemory(agentstore.Options{Now: time.Now})
	if _, _, err := st.CreateSession(context.Background(), agent.Session{
		ID: guardTaskRun, Kind: agent.KindAgentTask, Principal: "agent:ns-a/proposal-team/tasks/review", Tenant: "proposal-team",
		Cluster: "core", Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning,
		Context: map[string]any{"tenantUID": "tenant-uid", "task": map[string]any{"namespace": "ns-a", "name": "review"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	return st
}

// guardEmitDeps wires every dependency a mutating tool can reach, plus the
// recording sink. Tools are driven through recordingBrood rather than the
// store fallback, which means preflight.Run is skipped for the controller
// tools — the same shape a production server takes.
func guardEmitDeps(t *testing.T, sink activity.EventSink) *api.Dependencies {
	t.Helper()
	stub := newGuardStub()
	seedGuardObjects(t, stub)
	return &api.Dependencies{
		Client:         stub,
		Store:          stub,
		Authorizer:     guardAuthorizer(),
		IdentityConfig: api.IdentityConfig{Mode: "local"},
		Brood:          &recordingBrood{},
		ConfigBrood:    &guardConfigBrood{},
		Reconciler:     &guardReconciler{},
		VersionProfileReconciler: controller.NewJenkinsVersionProfileReconciler(
			stub, stub, "varroa-system", slog.New(slog.DiscardHandler)),
		ActivityPublisher: sink,
		Assistant:         &api.AssistantRuntime{Operator: guardAssistantOperator{}, Cluster: "core", Store: guardTaskStore(t)},
		OperatorNamespace: "varroa-system",
		// run_pipeline's dependencies: a non-nil RecordStore (checked but
		// never called), a fixed tenant, and a transport that accepts the
		// publish.
		RecordStore: &guardRecordReader{},
		TenantResolver: &guardTenantResolver{ref: api.TenantRef{
			Tenant: "team-a/obj", TenantName: "obj", Namespace: "team-a", Controller: "obj",
		}},
		MiteRegistry: &guardTransport{},
		// replay_run reads the source run's script replica.
		BlobStore: guardBlobStore{},
		// release_fleet_lock asks the recorder through this seam.
		FleetLockReleaser: guardFleetLockReleaser{},
		// The Tenant agent tools answer through these seams.
		TenantAgents:     guardTenantAgents{},
		ForgeRelay:       guardForge{},
		WebhookEnqueuer:  guardWebhooks{},
		RunNotePoster:    guardNotePoster{},
		RunDismisser:     guardRunDismisser{},
		RunNoteDismisser: guardRunNoteDismisser{},
		CoreCluster:      "core",
		// The agent task writes answer through the tenant proposal-team.
		AgentTasks:       true,
		AgentTaskRelay:   &fakeTaskRelay{},
		AgentTaskOptions: agentTaskTestOptions(),
		AgentTaskStart:   func(context.Context, startreq.StartRequest) error { return nil },
		AgentTaskSource: fakeTaskSource{in: taskaccept.Input{
			MaxPerTenant: 5,
			Tenants: []v1alpha1.Tenant{{
				ObjectMeta: metav1.ObjectMeta{Name: "proposal-team", UID: "tenant-uid"},
				Spec: v1alpha1.TenantSpec{
					Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "ns-a"},
				},
			}},
			Tasks: []v1alpha1.AgentTask{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review"},
				Spec: v1alpha1.AgentTaskSpec{
					TenantRef: v1alpha1.AgentTaskTenantRef{Name: "proposal-team"},
					// guardTaskRun is running, so the policy Skip would refuse a run.
					Limits: &v1alpha1.AgentTaskLimits{ConcurrencyPolicy: v1alpha1.AgentTaskConcurrencyReplace},
				},
			}},
		}},
	}
}

// guardTenantAgents holds one accepted TenantAgent for tenant proposal-team in
// namespace team-a, with every output on.
type guardTenantAgents struct{}

func (guardTenantAgents) tenantAgent() v1alpha1.TenantAgent {
	var ta v1alpha1.TenantAgent
	ta.Name = "triage"
	ta.Namespace = "team-a"
	ta.UID = "uid-triage"
	ta.Spec.TenantRef.Name = "proposal-team"
	ta.Spec.Outputs.Notes = true
	ta.Spec.Outputs.Webhook = true
	ta.Spec.Outputs.Issues = &v1alpha1.TenantAgentIssueOutput{Repo: "https://git.example.org/x/y", Forge: "gitea"}
	return ta
}

func (g guardTenantAgents) List() []v1alpha1.TenantAgent {
	return []v1alpha1.TenantAgent{g.tenantAgent()}
}

func (g guardTenantAgents) ByUID(uid string) (*v1alpha1.TenantAgent, bool) {
	ta := g.tenantAgent()
	return &ta, string(ta.UID) == uid
}

func (g guardTenantAgents) AcceptInput() accept.Input {
	return accept.Input{TenantAgents: g.List(), ReleaseNamespace: "team-a"}
}

func (guardTenantAgents) CatalogSource(string, string) (*v1alpha1.CatalogSource, bool) {
	return nil, false
}

func (guardTenantAgents) Synced() bool { return true }

// guardForge answers every forge call with success.
type guardForge struct{}

func (guardForge) Read(context.Context, string, forgeapi.ReadRequest) (forgeapi.ReadReply, error) {
	return forgeapi.ReadReply{}, nil
}

func (guardForge) Issue(context.Context, string, forgeapi.IssueRequest) (forgeapi.IssueReply, error) {
	return forgeapi.IssueReply{Status: forgeapi.Status{OK: true}, Number: 7, URL: "https://git.example.org/x/y/issues/7"}, nil
}

func (guardForge) Review(context.Context, string, forgeapi.ReviewRequest) (forgeapi.ReviewReply, error) {
	return forgeapi.ReviewReply{Status: forgeapi.Status{OK: true}, URL: "https://git.example.org/x/y/pulls/7#review"}, nil
}

func (guardForge) Check(context.Context, string, forgeapi.CheckRequest) (forgeapi.CheckReply, error) {
	return forgeapi.CheckReply{Status: forgeapi.Status{OK: true}, Forge: "gitea", BaseBranch: "main", CredentialID: "forge-cred"}, nil
}

func (guardForge) PullRequest(context.Context, string, forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, error) {
	return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, Number: 3, URL: "https://git.example.org/x/y/pulls/3"}, nil
}

// guardWebhooks answers every enqueue with success.
type guardWebhooks struct{}

func (guardWebhooks) Enqueue(context.Context, recordstore.TenantAgentWebhookRequest) (recordstore.TenantAgentWebhookResponse, error) {
	return recordstore.TenantAgentWebhookResponse{OK: true, DeliveryID: "delivery-1"}, nil
}

// guardNotePoster answers every note post as a new note.
type guardNotePoster struct{}

func (guardNotePoster) PostRunNote(context.Context, recordstore.RunNotePostRequest) (recordstore.RunNotePostResponse, error) {
	return recordstore.RunNotePostResponse{Created: true, Note: &recordstore.RunNote{}}, nil
}

// guardRunNoteDismisser answers every note dismiss and restore as a change.
type guardRunNoteDismisser struct{}

func (guardRunNoteDismisser) DismissNote(context.Context, recordstore.RunNoteDismissRequest) (recordstore.RunNoteDismissResponse, error) {
	return recordstore.RunNoteDismissResponse{Changed: true, Note: &recordstore.RunNote{}}, nil
}

// guardRunDismisser answers every dismiss and restore as a change.
type guardRunDismisser struct{}

func (guardRunDismisser) DismissRun(context.Context, recordstore.RunDismissRequest) (recordstore.RunDismissResponse, error) {
	return recordstore.RunDismissResponse{Changed: true}, nil
}

// seedGuardObjects seeds the target object for every store-based update tool,
// each of which does a crdstore.Get and fails "not found" before reaching its
// emit call. A store-backed delete tool needs its seeded object too, because it
// answers an error for a missing name. update_provisioning_defaults also needs
// none: it substitutes a fresh object when the Get misses.
func seedGuardObjects(t *testing.T, stub *guardStub) {
	t.Helper()
	const ns, name = "team-a", "obj"
	crdstore.MustSeed(stub.Fake,
		// A stored CatalogSource always carries one source kind; the CRD rejects
		// a sourceless one under any name but the reserved update-center entry,
		// and so does update_catalog_source.
		&v1alpha1.CatalogSource{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "https://example.com/repo.git"},
		},
		&v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
		&v1alpha1.JenkinsRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&v1alpha1.JenkinsRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&v1alpha1.VarroaRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&v1alpha1.VarroaRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "varroa-system"}},
		&v1alpha1.CellPool{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.CellPoolSpec{ProfileRef: "lts-2-555", MaxTenantsPerCell: 10},
		},
	)

	// promote_version_candidate additionally needs a Ready ProfileCandidate,
	// its target JenkinsVersionProfile, and both ConfigMaps the promotion
	// sequence reads/overwrites — none of which any other guarded tool touches.
	const pluginSetName, closureName = "obj-pluginset", "obj-closure"
	stub.configMaps[pluginSetName] = map[string]string{
		"plugins.yaml": "core:\n  - \"2.500.1\"\nplugins:\n  - artifactId: git\n    version: \"5.0.0\"\n",
	}
	stub.configMaps[closureName] = map[string]string{
		"plugins.yaml": "core:\n  - \"2.500.2\"\nplugins:\n  - artifactId: git\n    version: \"5.1.0\"\n",
	}
	crdstore.MustSeed(stub.Fake,
		&v1alpha1.JenkinsVersionProfile{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.JenkinsVersionProfileSpec{
				ResolveVersion: "2.500.1",
				PluginSetRef:   &v1alpha1.ConfigMapRef{Name: pluginSetName},
			},
		},
		&v1alpha1.ProfileCandidate{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.ProfileCandidateSpec{
				ProfileRef:        name,
				ObservedVersion:   "2.500.1",
				ResolveVersion:    "2.500.2",
				ClosureContentRef: closureName,
			},
			Status: v1alpha1.ProfileCandidateStatus{Phase: v1alpha1.ProfileCandidatePhaseReady},
		},
	)
}

// guardArgsFor returns the minimal valid argument map for each mutating tool,
// matching the tool's required parameters declared in its mcp.WithX(..., mcp.Required()).
// update_controller additionally needs a field, or the handler errors "nothing
// to update" before reaching the emit. A tool with no entry panics — a missing
// row must fail loudly rather than drift through schema validation silently.
func guardArgsFor(name string) map[string]interface{} {
	ns, obj := "team-a", "obj"
	subject := []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}}
	byName := map[string]map[string]interface{}{
		// Controllers (brood path)
		"create_controller":    {"namespace": ns, "name": obj},
		"update_controller":    {"namespace": ns, "name": obj, "version": "2.500.1"},
		"delete_controller":    {"namespace": ns, "name": obj},
		"reconcile_controller": {"namespace": ns, "name": obj},
		"restart_controller":   {"namespace": ns, "name": obj},
		"approve_plugin_roll":  {"namespace": ns, "name": obj, "targetChecksum": "c1"},
		"hibernate_controller": {"namespace": ns, "name": obj},
		"wake_controller":      {"namespace": ns, "name": obj},
		// VarroaRoles (cluster-scoped)
		"create_varroa_role": {"name": "obj-new"},
		"update_varroa_role": {"name": obj},
		"delete_varroa_role": {"name": obj},
		// VarroaRoleBindings (cluster-scoped)
		"create_varroa_role_binding": {"name": "obj-new", "roleRef": "some-role", "subjects": subject},
		"update_varroa_role_binding": {"name": obj},
		"delete_varroa_role_binding": {"name": obj},
		// JenkinsRoles (cluster-scoped)
		"create_jenkins_role": {"name": "obj-new", "permissions": []interface{}{"Overall/Read"}},
		"update_jenkins_role": {"name": obj},
		"delete_jenkins_role": {"name": obj},
		// JenkinsRoleBindings (cluster-scoped)
		"create_jenkins_role_binding": {"name": "obj-new", "roleRef": "some-role", "subjects": subject},
		"update_jenkins_role_binding": {"name": obj},
		"delete_jenkins_role_binding": {"name": obj},
		// CatalogSources (namespaced)
		"create_catalog_source": {"namespace": ns, "name": "obj-new", "repoURL": "https://example.com/repo.git"},
		"update_catalog_source": {"namespace": ns, "name": obj},
		"delete_catalog_source": {"namespace": ns, "name": obj},
		"sync_catalog_source":   {"namespace": ns, "name": obj},
		// ComposedBundles (namespaced)
		"create_composed_bundle": {"namespace": ns, "name": "obj-new", "inputs": []interface{}{map[string]interface{}{"itemRef": map[string]interface{}{"name": "cat-item"}}}},
		"update_composed_bundle": {"namespace": ns, "name": obj},
		"delete_composed_bundle": {"namespace": ns, "name": obj},
		// ProvisioningDefaults + JenkinsVersionProfiles (cluster-scoped, config brood)
		"update_provisioning_defaults":   {"name": obj},
		"update_assistant_config":        {"object": `{"spec":{"approvalExpiry":"24h"}}`},
		"create_jenkins_version_profile": {"name": obj},
		"update_jenkins_version_profile": {"name": obj, "object": `{"spec":{"recommended":true}}`},
		"delete_jenkins_version_profile": {"name": obj},
		// Users (namespaced, admin-only)
		"create_user": {"namespace": "varroa-system", "name": "obj-new", "password": "pw-12345678"},
		"update_user": {"namespace": "varroa-system", "name": obj},
		"delete_user": {"namespace": "varroa-system", "name": obj},
		// Groups (cluster-scoped, admin-only)
		"create_group": {"name": "obj-new"},
		"update_group": {"name": obj},
		"delete_group": {"name": obj},
		// ProfileCandidates (cluster-scoped, direct store)
		"promote_version_candidate": {"name": obj},
		// Pipelines (record store + tenant resolver + mite transport)
		"run_pipeline":        {"tenant": "team-a", "job": "build"},
		"proceed_run_input":   {"run": obj, "input": "in-1"},
		"abort_run_input":     {"run": obj, "input": "in-1"},
		"cancel_run":          {"run": obj},
		"replay_run":          {"run": guardReplayRunID, "script": "echo 'edited'"},
		"scan_multibranch":    {"tenant": "team-a", "job": "build"},
		"restart_run":         {"run": guardReplayRunID, "stage": "deploy"},
		"release_fleet_lock":  {"name": "team-a/obj/deploy", "runId": obj, "reason": "the old pod is gone"},
		"dismiss_run_failure": {"run": guardFailedRunID},
		"restore_run_failure": {"run": obj},
		"dismiss_run_note":    {"run": obj, "note": "0190a1f0-0000-7000-8000-0000000000aa"},
		"restore_run_note":    {"run": obj, "note": "0190a1f0-0000-7000-8000-0000000000aa"},
		// CellPools (cluster-scoped, direct store)
		"update_cell_pool": {"name": obj, "warm": 2},
		// Tenant agent writes (the fakes in guardEmitDeps answer them)
		"post_note":    {"tenant": "proposal-team", "job": "build", "body": "the build failed at deploy"},
		"open_issue":   {"tenant": "proposal-team", "title": "deploy failed", "body": "see the run"},
		"send_webhook": {"tenant": "proposal-team", "body": map[string]any{"status": "failed"}},
		// The proposal tool answers through its own tenant (see guardTenantResolver).
		"open_pull_request": {"tenant": "proposal-team", "repo": "https://git.example.org/x/y", "branch": "varroa/propose-pipeline",
			"title": "t", "files": []map[string]any{{"path": "Jenkinsfile", "content": "pipeline {}"}}},
		"create_agent_task": {"tenant": "proposal-team", "name": "triage", "spec": agentTaskSpecArg()},
		"update_agent_task": {"tenant": "proposal-team", "task": "review", "spec": agentTaskSpecArg()},
		"delete_agent_task": {"tenant": "proposal-team", "task": "review"},
		"run_agent_task":    {"tenant": "proposal-team", "task": "review"},
		// The caller of this tool is a run (see TestEveryMutatingToolEmitsActivity).
		"post_review": {"body": "one finding"},
		"cancel_agent_task_run": {
			"tenant": "proposal-team", "task": "review", "run": guardTaskRun.String(),
		},
	}
	args, ok := byName[name]
	if !ok {
		panic("guardArgsFor: no arguments defined for mutating tool " + name)
	}
	return args
}

// TestEveryMutatingToolEmitsActivity is the audit guard: a mutating tool that
// does not publish an activity event fails here. It is a runtime test rather
// than a static one because deletes and action tools return
// NewToolResultText and never pass through resultJSON, so there is no shared
// return expression to inspect.
func TestEveryMutatingToolEmitsActivity(t *testing.T) {
	for name, kind := range expectedToolKinds {
		if !kind.mutates() {
			continue
		}
		t.Run(name, func(t *testing.T) {
			sink := &recordingSink{}
			deps := guardEmitDeps(t, sink)
			handler := NewHandler(deps)
			if name == "post_review" {
				handler = taskRunHandler(t, deps, reviewSnapshot())
			}

			resp := mcpRequest(t, handler, "tools/call", map[string]interface{}{
				"name":      name,
				"arguments": guardArgsFor(name),
			}, guardClaims)

			b, err := json.Marshal(resp.Result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			if strings.Contains(string(b), `"isError":true`) {
				t.Fatalf("tool returned an error, cannot assert emission: %s", b)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want exactly 1", len(sink.events))
			}
			e := sink.events[0]
			if e.Type == "" {
				t.Error("event Type is empty")
			}
			if e.Message == "" {
				t.Error("event Message is empty")
			}
			if want := expectedSourceFor(name); e.Source != want {
				t.Errorf("Source = %q, want %s", e.Source, want)
			}
			if e.Actor == "" {
				t.Error("event Actor is empty")
			}
		})
	}
}

// TestRunRequestToolsWriteARunRepeatEvent asserts that each tool which starts a
// run writes one request event that the Overview feed leaves out.
func TestRunRequestToolsWriteARunRepeatEvent(t *testing.T) {
	cases := map[string]string{
		"run_pipeline": activity.RunRequestedType,
		"replay_run":   activity.RunReplayRequestedType,
		"restart_run":  activity.RunRestartRequestedType,
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			sink := &recordingSink{}
			handler := NewHandler(guardEmitDeps(t, sink))

			resp := mcpRequest(t, handler, "tools/call", map[string]interface{}{
				"name":      name,
				"arguments": guardArgsFor(name),
			}, guardClaims)

			b, err := json.Marshal(resp.Result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			if strings.Contains(string(b), `"isError":true`) {
				t.Fatalf("tool returned an error: %s", b)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want exactly 1", len(sink.events))
			}
			e := sink.events[0]
			if e.Type != want {
				t.Fatalf("event Type = %q, want %q", e.Type, want)
			}
			if !activity.IsBuildEvent(e) {
				t.Fatalf("%s is not a build event, so the Overview feed would show it", e.Type)
			}
		})
	}
}

func (guardAssistantOperator) SetAssistantKey(context.Context, string, string, []byte) error {
	return nil
}

func (guardAssistantOperator) ClearAssistantKey(context.Context, string, string) error { return nil }
