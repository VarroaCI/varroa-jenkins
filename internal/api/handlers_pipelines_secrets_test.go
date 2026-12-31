package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

func init() {
	registerContractCases(contractCase{
		Name:       "getTenantSecrets-recordStoreDisabled",
		Method:     "GET",
		Path:       "/api/v1/pipelines/contract-tenant/secrets",
		Claims:     adminClaims,
		WantStatus: http.StatusServiceUnavailable,
	})
}

// secretUsesReader answers ListSecretUses from a list of events, with the filters
// of the record store.
type secretUsesReader struct {
	recordstore.Reader
	events []activity.Event
	// runs maps a build number to its stored run.
	runs map[int64]*recordstore.SecretRun
}

func (r *secretUsesReader) ListSecretUses(_ context.Context, q recordstore.SecretUseQuery) (recordstore.SecretUses, error) {
	uses := recordstore.SecretUses{}
	for _, e := range r.events {
		inJob := q.ItemPath == "" || e.ItemPath == q.ItemPath || strings.HasPrefix(e.ItemPath, q.ItemPath+"/")
		if e.Cluster != q.Cluster || e.Tenant != q.Tenant || !inJob || !slices.Contains(q.Names, e.SecretName) || !q.Scope.Admits(e) {
			continue
		}
		use, kept := uses[e.SecretName], &e
		if e.Type == activity.SecretReadType {
			if use.Read == nil || use.Read.Timestamp.Before(e.Timestamp) {
				use.Read, use.ReadRun = kept, r.runs[e.BuildNumber]
			}
		} else if use.Refused == nil || use.Refused.Timestamp.Before(e.Timestamp) {
			use.Refused, use.RefusedRun = kept, r.runs[e.BuildNumber]
		}
		uses[e.SecretName] = use
	}
	return uses, nil
}

// secretsBrood answers the ask to a member cluster.
type secretsBrood struct {
	ConfigBrood
	reply bus.TenantSecretsResponse
	err   error
	asked string
}

func (b *secretsBrood) TenantSecrets(_ context.Context, cluster, tenant string) (bus.TenantSecretsResponse, error) {
	b.asked = cluster + "/" + tenant
	return b.reply, b.err
}

func testSecretsEngine(ready, identity bool, reason string) *v1alpha1.SecretsEngine {
	status := func(ok bool) metav1.ConditionStatus {
		if ok {
			return metav1.ConditionTrue
		}
		return metav1.ConditionFalse
	}
	return &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "main"},
		Spec: v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{
			Address: "https://hidden-address.example.org", KVMounts: []v1alpha1.KVMount{{Path: "kv", Version: 2}},
		}},
		Status: v1alpha1.SecretsEngineStatus{Conditions: []metav1.Condition{
			{Type: v1alpha1.SecretsEngineCondReady, Status: status(ready), Reason: reason, Message: "hidden-message"},
			{Type: v1alpha1.SecretsEngineCondIdentityReady, Status: status(identity), Reason: "KeySecretInvalid", Message: "hidden-message"},
		}},
	}
}

func testCredential(id, path string) v1alpha1.EngineCredential {
	return v1alpha1.EngineCredential{ID: id, Kind: v1alpha1.EngineCredentialSecretText, From: v1alpha1.EngineRef{
		Engine: "main", Role: "hidden-role", Path: path, Fields: map[string]string{"secret": "hidden-field"},
	}}
}

// tenantSecretsDeps returns the dependencies of the tenant tenantCellTenant with two
// declarations on the local cluster core.
func tenantSecretsDeps(authorizer *Authorizer, engine *v1alpha1.SecretsEngine, events ...activity.Event) *Dependencies {
	client := newFakeResourceClient()
	store := storeFromFake(client)
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: tenantCellTenant},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{Secrets: &v1alpha1.TenantSecretsSpec{
			Credentials: []v1alpha1.EngineCredential{testCredential("deploy-key", "kv/hidden-path"), testCredential("bad", "hidden-mount/x")},
		}}},
	})
	brood := newFakeBrood(client)
	return &Dependencies{
		Store: store, Client: client, Brood: brood, Authorizer: authorizer, RecordStore: &secretUsesReader{events: events},
		TenantResolver: NewTenantTenantResolver(store, brood, authorizer), Logger: slog.New(slog.DiscardHandler),
		SecretsEngine: true, SecretsEngines: func() []*v1alpha1.SecretsEngine {
			if engine == nil {
				return nil
			}
			return []*v1alpha1.SecretsEngine{engine}
		},
	}
}

func secretEvent(kind, job string, build int64, at time.Time, reason, message string) activity.Event {
	return activity.Event{
		Timestamp: at, Type: kind, Cluster: "core", Namespace: "cells", Controller: "cell-a", Tenant: tenantCellTenant,
		ItemPath: strings.TrimSuffix(tenantCellTenant+"/"+job, "/"), BuildNumber: build, SecretName: "deploy-key", Reason: reason, Message: message,
	}
}

func getTenantSecrets(t *testing.T, deps *Dependencies, tenant, job string) (*httptest.ResponseRecorder, tenantSecretsJSON) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pipelines/"+tenant+"/secrets?job="+url.QueryEscape(job), nil)
	rec := httptest.NewRecorder()
	NewRouter(deps).ServeHTTP(rec, req.WithContext(auth.ContextWithClaims(req.Context(), tenantCellClaims)))
	var body tenantSecretsJSON
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec, body
}

// TestTenantSecrets covers the scenarios "A reader sees a refusal", "The answer holds
// no reference", and "A reader of one job sees no other job" on the route.
func TestTenantSecrets(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	read, refused := activity.SecretReadType, activity.SecretRefusedType
	events := []activity.Event{
		secretEvent(read, "release", 7, now, "", "The secrets engine gave deploy-key."),
		secretEvent(read, "deploy", 3, now.Add(-time.Hour), "", "The secrets engine gave deploy-key."),
		secretEvent(refused, "deploy", 4, now, "LoginRefused", "The read of deploy-key failed: LoginRefused (ref)."),
	}
	whole := tenantCellAuthorizer([]string{tenantCellTenant}, nil)
	engine := testSecretsEngine(true, true, "EngineReady")

	rec, body := getTenantSecrets(t, tenantSecretsDeps(whole, engine, events...), tenantCellTenant, "")
	if rec.Code != http.StatusOK || body.Engine != "ready" || body.Cluster != "core" || len(body.Credentials) != 2 {
		t.Fatalf("status %d, body %s; want 200, ready, core, and two credentials", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "hidden") {
		t.Errorf("the answer holds a part of a reference or of the engine: %s", rec.Body)
	}
	matchSchema(t, rec, "TenantSecretsView")
	key, bad := body.Credentials[0], body.Credentials[1]
	if key.ID != "deploy-key" || key.Kind != "secretText" || key.Use != "pipeline" || !key.ReferenceValid || bad.ReferenceValid {
		t.Errorf("credentials = %+v, want a valid deploy-key and an invalid bad", body.Credentials)
	}
	if key.LastUse == nil || key.LastUse.JobPath != "payments/release" || key.LastUse.BuildNumber != 7 || !key.LastUse.At.Equal(now) {
		t.Errorf("lastUse = %+v, want build 7 of payments/release", key.LastUse)
	}
	want := secretRefusalJSON{secretUseJSON{At: now, JobPath: "payments/deploy", BuildNumber: 4}, "LoginRefused", "The engine refuses the role for this build. The rule on ref does not match."}
	if key.LastRefusal == nil || *key.LastRefusal != want {
		t.Errorf("lastRefusal = %+v, want %+v", key.LastRefusal, want)
	}
	if bad.LastUse != nil || bad.LastRefusal != nil {
		t.Errorf("bad has events: %+v", bad)
	}

	for name, c := range map[string]struct {
		authorizer    *Authorizer
		tenant, job   string
		status        int
		build         int64
		lastRefusalOf int64
	}{
		"the short job form":              {whole, tenantCellTenant, "deploy", 200, 3, 4},
		"the long job form":               {whole, tenantCellTenant, "payments/release", 200, 7, 0},
		"a reader of deploy alone":        {narrowedTenantCellAuthorizer("deploy"), tenantCellTenant, "", 200, 3, 4},
		"a reader of deploy asks release": {narrowedTenantCellAuthorizer("deploy"), tenantCellTenant, "release", 404, 0, 0},
		"a caller with no tenant read":    {tenantCellAuthorizer([]string{"other"}, nil), tenantCellTenant, "", 404, 0, 0},
		"an unknown tenant":               {whole, "none", "", 404, 0, 0},
	} {
		rec, body := getTenantSecrets(t, tenantSecretsDeps(c.authorizer, engine, events...), c.tenant, c.job)
		if rec.Code != c.status {
			t.Errorf("%s: status = %d, want %d (%s)", name, rec.Code, c.status, rec.Body)
			continue
		}
		if c.status != http.StatusOK {
			continue
		}
		var use, refusal int64
		if u := body.Credentials[0].LastUse; u != nil {
			use = u.BuildNumber
		}
		if r := body.Credentials[0].LastRefusal; r != nil {
			refusal = r.BuildNumber
		}
		if use != c.build || refusal != c.lastRefusalOf {
			t.Errorf("%s: last use build %d, last refusal build %d; want %d, %d", name, use, refusal, c.build, c.lastRefusalOf)
		}
	}
}

// TestTenantSecretsRunID covers the scenario "A use names the run of its build": the
// run read check decides the field, and a run that is gone gives none.
func TestTenantSecretsRunID(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	deps := tenantSecretsDeps(tenantCellAuthorizer([]string{tenantCellTenant}, nil), testSecretsEngine(true, true, "EngineReady"),
		secretEvent(activity.SecretReadType, "deploy", 3, now, "", ""),
		secretEvent(activity.SecretRefusedType, "deploy", 4, now, "ReadRefused", ""))
	reader := deps.RecordStore.(*secretUsesReader)
	born := now.Add(-time.Hour)
	deps.Authorizer.SetMemberTenantClock(fakeMemberClock{tenantCellTenant: born})
	var raw string
	runIDs := func(runs map[int64]*recordstore.SecretRun) (use, refusal string) {
		reader.runs = runs
		rec, body := getTenantSecrets(t, deps, tenantCellTenant, "")
		if rec.Code != http.StatusOK || body.Credentials[0].LastUse == nil || body.Credentials[0].LastRefusal == nil {
			t.Fatalf("status %d, body %s; want one use and one refusal", rec.Code, rec.Body)
		}
		matchSchema(t, rec, "TenantSecretsView")
		raw = rec.Body.String()
		return body.Credentials[0].LastUse.RunID, body.Credentials[0].LastRefusal.RunID
	}
	if use, refusal := runIDs(map[int64]*recordstore.SecretRun{3: {RunID: "run-3", CreatedAt: now}, 4: {RunID: "run-4", CreatedAt: now}}); use != "run-3" || refusal != "run-4" {
		t.Errorf("run ids = %q, %q; want run-3, run-4", use, refusal)
	}
	// Run 3 began before the present Tenant object, and run 4 is gone.
	if use, refusal := runIDs(map[int64]*recordstore.SecretRun{3: {RunID: "run-3", CreatedAt: born.Add(-time.Hour)}}); use != "" || refusal != "" {
		t.Errorf("run ids = %q, %q; want none", use, refusal)
	}
	if strings.Contains(raw, `"runId"`) {
		t.Errorf("body %s; want no key runId", raw)
	}
}

// TestTenantSecretsOfASelectorReader asserts that a newer event of a cell that a
// selector binding does not admit hides no older event of a readable job.
func TestTenantSecretsOfASelectorReader(t *testing.T) {
	role := &v1alpha1.VarroaRole{ObjectMeta: metav1.ObjectMeta{Name: "viewer"}, Spec: v1alpha1.VarroaRoleSpec{
		APIRules: []v1alpha1.APIRule{{Resources: []string{"controllers", "pipelines"}, Verbs: []string{"read"}}},
	}}
	bind := func(name string, scope v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
		return &v1alpha1.VarroaRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: tenantCellClaims.Subject}}, RoleRef: "viewer", Scope: &scope,
		}}
	}
	authorizer := NewAuthorizer(testResolver([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{
		bind("one-job", v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: tenantCellTenant, Jobs: []string{"deploy"}}}}),
		bind("selector", v1alpha1.VarroaRoleBindingScope{ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "x"}}}),
	}), false)
	if !authorizer.ActivityScope(tenantCellClaims).All {
		t.Fatal("the feed scope of the caller is not All, so the test proves nothing")
	}
	now := time.Now().UTC()
	_, body := getTenantSecrets(t, tenantSecretsDeps(authorizer, testSecretsEngine(true, true, "EngineReady"),
		secretEvent(activity.SecretReadType, "release", 7, now, "", ""),
		secretEvent(activity.SecretReadType, "deploy", 3, now.Add(-time.Hour), "", "")), tenantCellTenant, "")
	if len(body.Credentials) != 2 || body.Credentials[0].LastUse == nil || body.Credentials[0].LastUse.BuildNumber != 3 {
		t.Errorf("credentials = %+v, want the last use in build 3", body.Credentials)
	}
}

// TestEngineStateNeedsBothConditions covers the scenario "An engine with no identity
// is not ready" on the route.
func TestEngineStateNeedsBothConditions(t *testing.T) {
	authorizer := tenantCellAuthorizer([]string{tenantCellTenant}, nil)
	for name, c := range map[string]struct {
		engine *v1alpha1.SecretsEngine
		want   string
	}{
		"both conditions":  {testSecretsEngine(true, true, "EngineReady"), "ready"},
		"no identity":      {testSecretsEngine(true, false, "EngineReady"), "not_ready"},
		"locked":           {testSecretsEngine(false, true, v1alpha1.SecretsEngineReasonEngineLocked), "locked"},
		"no engine object": {nil, "not_ready"},
	} {
		if rec, body := getTenantSecrets(t, tenantSecretsDeps(authorizer, c.engine), tenantCellTenant, ""); body.Engine != c.want || len(body.Credentials) != 2 {
			t.Errorf("%s: status %d, body %s; want engine %s and two credentials", name, rec.Code, rec.Body, c.want)
		}
	}
}

// TestTenantSecretsOfAMember covers the scenario "A member cluster does not answer"
// on the route, and the read of the events of that member.
func TestTenantSecretsOfAMember(t *testing.T) {
	authorizer := tenantCellAuthorizer([]string{tenantCellTenant}, nil)
	event := secretEvent(activity.SecretReadType, "deploy", 5, time.Now().UTC(), "", "")
	event.Cluster = "member-b"
	declared := []bus.TenantDeclaration{{ID: "deploy-key", Kind: "secretText", Use: "pipeline", ReferenceValid: true}}
	for name, c := range map[string]struct {
		brood  *secretsBrood
		status int
		engine string
		count  int
	}{
		"ready":     {&secretsBrood{reply: bus.TenantSecretsResponse{Engine: "ready", Declarations: declared}}, 200, "ready", 1},
		"no answer": {&secretsBrood{reply: bus.TenantSecretsResponse{Engine: "no_answer"}}, 200, "no_answer", 0},
		"off":       {&secretsBrood{reply: bus.TenantSecretsResponse{Engine: "off"}}, 200, "off", 0},
		"not found": {&secretsBrood{err: &BroodError{Code: bus.CodeNotFound, Msg: "tenant not found"}}, 404, "", 0},
	} {
		deps := tenantSecretsDeps(authorizer, nil, event)
		deps.Store = crdstore.NewFake()
		deps.ConfigBrood = c.brood
		deps.TenantResolver = NewTenantTenantResolver(deps.Store, deps.Brood, authorizer, WithMemberPlacements(
			&fakePlacementReader{rows: map[string][]recordstore.TenantPlacement{
				tenantCellTenant: {{Cluster: "member-b", Namespace: "cells", Cell: "cell-a", Generation: 1}},
			}}))
		rec, body := getTenantSecrets(t, deps, tenantCellTenant, "")
		if rec.Code != c.status || body.Engine != c.engine || len(body.Credentials) != c.count || c.brood.asked != "member-b/payments" {
			t.Errorf("%s: status %d, asked %q, body %s", name, rec.Code, c.brood.asked, rec.Body)
			continue
		}
		if c.status == http.StatusOK {
			matchSchema(t, rec, "TenantSecretsView")
		}
		if c.count == 1 && (body.Cluster != "member-b" || body.Credentials[0].LastUse == nil || body.Credentials[0].LastUse.BuildNumber != 5) {
			t.Errorf("%s: body %s, want cluster member-b and the use in build 5", name, rec.Body)
		}
	}
}

// TestTenantSecretsShareOneDeadline covers the scenario "A member cluster does not
// answer" from the route to the bus. The ask and the probe have one deadline, so the
// route answers in at most 2 seconds and not in 2 seconds for each.
func TestTenantSecretsShareOneDeadline(t *testing.T) {
	authorizer := tenantCellAuthorizer([]string{tenantCellTenant}, nil)
	deps := tenantSecretsDeps(authorizer, nil)
	deps.Store = crdstore.NewFake()
	deps.TenantResolver = NewTenantTenantResolver(deps.Store, deps.Brood, authorizer, WithMemberPlacements(
		&fakePlacementReader{rows: map[string][]recordstore.TenantPlacement{
			tenantCellTenant: {{Cluster: "member-b", Namespace: "cells", Cell: "cell-a", Generation: 1}},
		}}))
	var subjects []string
	var deadlines []time.Time
	deps.ConfigBrood = &busConfigBrood{
		localCluster: "core", logger: slog.New(slog.DiscardHandler),
		requestWithCtx: func(ctx context.Context, subject string, _ []byte, _ time.Duration) ([]byte, error) {
			deadline, ok := ctx.Deadline()
			// Both times have a monotonic part, so a step of the wall clock has no effect.
			if left := time.Until(deadline); !ok || left > 2*time.Second {
				t.Errorf("%s: deadline set %t, %s left, want at most 2s", subject, ok, left)
			}
			subjects, deadlines = append(subjects, subject), append(deadlines, deadline)
			if len(subjects) == 1 {
				return nil, nats.ErrNoResponders
			}
			return nil, context.DeadlineExceeded
		},
	}
	rec, body := getTenantSecrets(t, deps, tenantCellTenant, "")
	if rec.Code != http.StatusOK || body.Engine != bus.TenantEngineNoAnswer || len(body.Credentials) != 0 {
		t.Errorf("status %d, body %s; want 200, no_answer, and no credential", rec.Code, rec.Body)
	}
	if want := []string{"operator.member-b.tenants.secrets", "operator.member-b.tenants.door"}; !slices.Equal(subjects, want) {
		t.Fatalf("subjects = %v, want %v", subjects, want)
	}
	if !deadlines[0].Equal(deadlines[1]) {
		t.Errorf("the ask ends at %s and the probe at %s, want one deadline", deadlines[0], deadlines[1])
	}
}

// TestTenantSecretsWithFeatureOff covers the scenario "HTTP routes": the path is
// unknown without the feature.
func TestTenantSecretsWithFeatureOff(t *testing.T) {
	deps := tenantSecretsDeps(tenantCellAuthorizer([]string{tenantCellTenant}, nil), testSecretsEngine(true, true, "EngineReady"))
	deps.SecretsEngine = false
	off, _ := getTenantSecrets(t, deps, tenantCellTenant, "")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pipelines/"+tenantCellTenant+"/never-existed", nil)
	unknown := httptest.NewRecorder()
	NewRouter(deps).ServeHTTP(unknown, req.WithContext(auth.ContextWithClaims(req.Context(), tenantCellClaims)))
	if off.Code != http.StatusNotFound || off.Body.String() != unknown.Body.String() {
		t.Errorf("feature off: %d %q, want the answer of an unknown path: %d %q", off.Code, off.Body, unknown.Code, unknown.Body)
	}
}

// TestSecretRefusalText asserts the text comes from the reason table, and that no
// other word of the message reaches the answer.
func TestSecretRefusalText(t *testing.T) {
	for _, c := range []struct{ reason, message, wantReason, wantText string }{
		{"EngineLocked", "The read of deploy-key failed: EngineLocked.", "EngineLocked", "The secrets engine is locked. An administrator must unlock it."},
		{"LoginRefused", "The read of deploy-key failed: LoginRefused.", "LoginRefused", "The engine refuses the role for this build. The audit log of the engine gives the cause."},
		{"LoginRefused", "The read of x for the task (fork). failed: LoginRefused (fork).", "LoginRefused", "The engine refuses the role for this build. The rule on fork does not match."},
		{"LoginRefused", "The read of x failed: LoginRefused (not_a_claim).", "LoginRefused", "The engine refuses the role for this build. The audit log of the engine gives the cause."},
		{"FieldMissing", "", "FieldMissing", "The secret lacks a field of the reference."},
		{"HostRefused", "", "HostRefused", "The credential deploy-key is not for this host."},
		{"Unknown", "", "Unknown", "The read failed for a cause that Varroa does not know."},
		{"script-text", "", "Unknown", "The read failed for a cause that Varroa does not know."},
	} {
		reason, text := secretRefusalText(&activity.Event{SecretName: "deploy-key", Reason: c.reason, Message: c.message})
		if reason != c.wantReason || text != c.wantText {
			t.Errorf("%s %q: %q, %q; want %q, %q", c.reason, c.message, reason, text, c.wantReason, c.wantText)
		}
	}
	use := NewServer(&Dependencies{}).secretUse(nil, TenantRef{Tenant: "payments"}, &activity.Event{ItemPath: "payments"}, nil)
	if use.JobPath != "" {
		t.Errorf("a read of no job names the job %q", use.JobPath)
	}
}
