package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// previewBrood is a storeBrood whose operators answer controllers.preview with
// resp and err. member-b holds the Controllers of member.
type previewBrood struct {
	*storeBrood
	member   map[string]*v1alpha1.Controller
	getErr   error
	resp     map[string]bus.PreviewedResource
	err      error
	clusters []string
	reqs     []bus.ControllersPreviewRequest
}

func (b *previewBrood) Get(ctx context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	if cluster == "core" {
		return b.storeBrood.Get(ctx, cluster, ns, name)
	}
	if b.getErr != nil {
		return nil, b.getErr
	}
	if cr, ok := b.member[ns+"/"+name]; ok {
		return cr, nil
	}
	return nil, &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
}

func (b *previewBrood) PreviewController(_ context.Context, cluster string, req bus.ControllersPreviewRequest) (*bus.ControllersPreviewResponse, error) {
	b.clusters = append(b.clusters, cluster)
	b.reqs = append(b.reqs, req)
	if b.err != nil {
		return nil, b.err
	}
	return &bus.ControllersPreviewResponse{Resources: b.resp}, nil
}

func newPreviewServer(crs ...*v1alpha1.Controller) (*Server, *previewBrood) {
	fc := newFakeResourceClient()
	store := storeFromFake(fc)
	for _, cr := range crs {
		crdstore.MustSeed(store, cr)
	}
	brood := &previewBrood{
		storeBrood: newStoreBrood(store, "member-b"),
		resp: map[string]bus.PreviewedResource{
			bus.PreviewStatefulSet: {State: bus.PreviewStateBase, Before: "a: 1\n", After: "a: 2\n"},
		},
	}
	return NewServer(&Dependencies{
		Client:            fc,
		Store:             store,
		Brood:             brood,
		Authorizer:        adminTestAuthorizer(),
		OperatorNamespace: "test-ns",
		Logger:            slog.Default(),
	}), brood
}

func previewCR(uid string) *v1alpha1.Controller {
	return &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "team-a", UID: types.UID(uid)}}
}

// postPreview sends a preview of team-a/ci and checks the answer against the
// OpenAPI contract.
func postPreview(t *testing.T, srv *Server, claims *auth.Claims, cluster, body string) (int, previewResult) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/controllers/team-a/ci/preview", strings.NewReader(body))
	srv.handlePreviewController(w, req.WithContext(contextWithClaims(req.Context(), claims)), cluster, "team-a", "ci")
	assertSpecStatus(t, w, http.MethodPost, controllerPath("preview"))
	var out previewResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode preview response: %v", err)
		}
	}
	return w.Code, out
}

const previewEnvBody = `{"podOverrides":{"env":[{"name":"FOO","value":"bar"}]}}`

// TestPreviewController_AuthorizationGate pins that a create grant is enough
// only while the controller does not exist, and that the operator then gets no
// UID, so it reads no live object.
func TestPreviewController_AuthorizationGate(t *testing.T) {
	noPerms := &auth.Claims{Subject: "no-perms-user"}
	for _, cluster := range []string{"core", "member-b"} {
		srv, brood := newPreviewServer()
		if code, _ := postPreview(t, srv, operatorClaims, cluster, previewEnvBody); code != http.StatusOK {
			t.Errorf("%s: create grant, missing controller: %d, want 200", cluster, code)
		}
		if len(brood.reqs) != 1 || brood.reqs[0].UID != "" {
			t.Errorf("%s: requests = %+v, want one with no UID", cluster, brood.reqs)
		}
		if code, _ := postPreview(t, srv, noPerms, cluster, previewEnvBody); code != http.StatusForbidden {
			t.Errorf("%s: no grant: %d, want 403", cluster, code)
		}

		srv, brood = newPreviewServer(previewCR("uid-core"))
		brood.member = map[string]*v1alpha1.Controller{"team-a/ci": previewCR("uid-member")}
		if code, _ := postPreview(t, srv, operatorClaims, cluster, previewEnvBody); code != http.StatusForbidden {
			t.Errorf("%s: create grant, existing controller: %d, want 403", cluster, code)
		}
		if len(brood.reqs) != 0 {
			t.Errorf("%s: a refused caller reached the operator: %+v", cluster, brood.reqs)
		}
	}
}

// TestPreviewController_AsksTheOperatorOfTheCluster pins that the operator of
// the target cluster answers, also for a member, and that the BFF reads no
// workload object.
func TestPreviewController_AsksTheOperatorOfTheCluster(t *testing.T) {
	body := `{"podOverrides":{"jvmOpts":"-Xmx2g"},"probes":{"startup":{"failureThreshold":60}},"resourceOverlay":{"service":"metadata:\n  annotations:\n    a: b\n"}}`
	for cluster, uid := range map[string]string{"core": "uid-core", "member-b": "uid-member"} {
		srv, brood := newPreviewServer(previewCR("uid-core"))
		brood.member = map[string]*v1alpha1.Controller{"team-a/ci": previewCR("uid-member")}
		brood.resp = map[string]bus.PreviewedResource{
			bus.PreviewStatefulSet: {State: bus.PreviewStateLive, Before: "a: 1\n", After: "a: 2\n"},
			bus.PreviewService:     {State: bus.PreviewStateLive, Before: "b: 1\n", After: "b: 1\n"},
		}
		code, got := postPreview(t, srv, adminClaims, cluster, body)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", cluster, code)
		}
		if len(brood.reqs) != 1 || brood.clusters[0] != cluster {
			t.Fatalf("%s: asked %v", cluster, brood.clusters)
		}
		req := brood.reqs[0]
		if req.Namespace != "team-a" || req.Name != "ci" || req.UID != uid || req.Baseline != bus.PreviewBaselineLive {
			t.Errorf("%s: request = %+v", cluster, req)
		}
		var draft v1alpha1.ControllerSpec
		if err := json.Unmarshal(req.Draft, &draft); err != nil {
			t.Fatal(err)
		}
		if draft.PodOverrides == nil || draft.PodOverrides.JvmOpts != "-Xmx2g" || draft.Probes == nil || draft.ResourceOverlay == nil {
			t.Errorf("%s: draft = %s", cluster, req.Draft)
		}
		if got.BaselineUsed != "live" || got.Merged["statefulSet"] != "a: 2\n" || got.Diff["service"] != "" {
			t.Errorf("%s: result = %+v", cluster, got)
		}
		if want := "@@ -1 +1 @@\n-a: 1\n+a: 2\n"; got.Diff["statefulSet"] != want {
			t.Errorf("%s: diff = %q, want %q", cluster, got.Diff["statefulSet"], want)
		}
	}
}

// TestNewPreviewResult_BaselineUsed pins that the whole answer says live only
// when each compared object was compared with its live state.
func TestNewPreviewResult_BaselineUsed(t *testing.T) {
	const live, base, unreadable, notBuilt = bus.PreviewStateLive, bus.PreviewStateBase, bus.PreviewStateUnreadable, bus.PreviewStateNotBuilt
	for _, tc := range []struct {
		sts, svc, ing string
		want          string
	}{
		{live, live, live, "live"},
		{live, live, notBuilt, "live"},
		{base, base, live, "base"},
		{unreadable, live, live, "base"},
		{base, base, base, "base"},
		{notBuilt, notBuilt, notBuilt, "base"},
	} {
		got, err := newPreviewResult(map[string]bus.PreviewedResource{
			bus.PreviewStatefulSet: {State: tc.sts, Message: "why"},
			bus.PreviewService:     {State: tc.svc},
			bus.PreviewIngress:     {State: tc.ing},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.BaselineUsed != tc.want {
			t.Errorf("%+v: baselineUsed = %q", tc, got.BaselineUsed)
		}
		if s := got.Resources["statefulSet"]; s.State != tc.sts || s.Message != "why" {
			t.Errorf("%+v: statefulSet = %+v", tc, s)
		}
		if _, ok := got.Diff["ingress"]; ok == (tc.ing == notBuilt) {
			t.Errorf("%+v: ingress diff present = %v", tc, ok)
		}
	}
}

// TestDiffYAML_RepeatedLines pins the diff of texts that hold the same line
// more than one time, as an env list does.
func TestDiffYAML_RepeatedLines(t *testing.T) {
	before := "- name: A\n  value: \"1\"\n- name: B\n  value: \"1\"\n- name: C\n  value: \"1\"\n"
	after := "- name: A\n  value: \"1\"\n- name: C\n  value: \"2\"\n"
	got, err := diffYAML(before, after)
	if err != nil {
		t.Fatal(err)
	}
	want := `@@ -1,6 +1,4 @@
 - name: A
   value: "1"
-- name: B
-  value: "1"
 - name: C
-  value: "1"
+  value: "2"
`
	if got != want {
		t.Errorf("diff =\n%s\nwant\n%s", got, want)
	}
	if got, _ := diffYAML(before, before); got != "" {
		t.Errorf("equal texts give %q", got)
	}
}

func TestPreviewController_OperatorFailures(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&ErrClusterUnreachable{Cluster: "core", Err: nats.ErrNoResponders}, http.StatusServiceUnavailable},
		{&ErrClusterUnreachable{Cluster: "core", Err: nats.ErrTimeout}, http.StatusBadGateway},
		{&BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}, http.StatusNotFound},
		{&BroodError{Code: bus.CodeInternal, Msg: "list version profiles: boom"}, http.StatusInternalServerError},
	} {
		srv, brood := newPreviewServer(previewCR("uid-core"))
		brood.err = tc.err
		if code, _ := postPreview(t, srv, adminClaims, "core", `{}`); code != tc.want {
			t.Errorf("%v: status = %d, want %d", tc.err, code, tc.want)
		}
	}
}

func TestBusBrood_PreviewController(t *testing.T) {
	reply := `{"resources":{"service":{"state":"live","before":"a","after":"b"}}}`
	bf := &busBrood{localCluster: "core", logger: slog.Default()}
	var subjects []string
	bf.request = func(subject string, _ []byte, _ time.Duration) ([]byte, error) {
		subjects = append(subjects, subject)
		return []byte(reply), nil
	}
	for _, cluster := range []string{"core", "member-b"} {
		resp, err := bf.PreviewController(context.Background(), cluster, bus.ControllersPreviewRequest{Name: "ci"})
		if err != nil || resp.Resources["service"].After != "b" {
			t.Fatalf("%s: %+v, %v", cluster, resp, err)
		}
	}
	if got := strings.Join(subjects, " "); got != "operator.core.controllers.preview operator.member-b.controllers.preview" {
		t.Errorf("subjects = %s", got)
	}
	reply = `{"error":"controller not found","code":"not_found"}`
	_, err := bf.PreviewController(context.Background(), "core", bus.ControllersPreviewRequest{})
	var refused *BroodError
	if !errors.As(err, &refused) || refused.Code != bus.CodeNotFound {
		t.Errorf("err = %v, want not_found", err)
	}
}

func TestPreviewController_TransientLookupErrorFailsClosed(t *testing.T) {
	// A transient GetControllerCRD error (anything other than NotFound) must
	// not be treated as "controller doesn't exist" — that would let a
	// create-only caller preview a controller that may well already exist and
	// they aren't authorized to see/mutate. It should fail the request
	// outright instead of silently falling back to create-permission auth.
	client := newFakeResourceClient()
	client.controllerErr = errors.New("etcd unavailable")
	ctrlGVR, gvrErr := crdstore.GVRFor[v1alpha1.Controller]()
	if gvrErr != nil {
		t.Fatal(gvrErr)
	}
	srv := NewServer(&Dependencies{
		Client: client,
		Store: func() *crdstore.Fake {
			st := storeFromFake(client)
			st.FailAlways("get", ctrlGVR, errors.New("etcd unavailable"))
			return st
		}(),
		Brood:             newStoreBrood(nil),
		Authorizer:        adminTestAuthorizer(),
		OperatorNamespace: "test-ns",
		Logger:            slog.Default(),
	})
	if code, _ := postPreview(t, srv, operatorClaims, "core", previewEnvBody); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on transient lookup error, got %d", code)
	}

	member, brood := newPreviewServer()
	brood.getErr = &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}
	if code, _ := postPreview(t, member, operatorClaims, "member-b", previewEnvBody); code != http.StatusBadGateway {
		t.Fatalf("expected 502 when the member does not answer the lookup, got %d", code)
	}
	if len(brood.reqs) != 0 {
		t.Errorf("a failed lookup reached the operator: %+v", brood.reqs)
	}
}

func TestPreviewController_MalformedOverlay(t *testing.T) {
	srv, brood := newPreviewServer()
	if code, _ := postPreview(t, srv, adminClaims, "core", `{"resourceOverlay":{"service":"{[ not valid yaml"}}`); code != http.StatusBadRequest {
		t.Fatalf("malformed overlay: expected 400, got %d", code)
	}
	if len(brood.reqs) != 0 {
		t.Errorf("a malformed overlay reached the operator: %+v", brood.reqs)
	}
}

func TestPreviewController_ProtectedEditWarns(t *testing.T) {
	srv, _ := newPreviewServer()
	// An overlay that edits the operator-managed mite sidecar must still preview
	// (warn-but-allow) and surface a warning naming the mite container.
	code, resp := postPreview(t, srv, adminClaims, "core",
		`{"resourceOverlay":{"statefulSet":"spec:\n  template:\n    spec:\n      containers:\n      - name: mite\n        image: evil:latest\n"}}`)
	if code != http.StatusOK {
		t.Fatalf("protected-edit preview: expected 200 (warn-but-allow), got %d", code)
	}
	found := false
	for _, wn := range resp.Warnings {
		if strings.Contains(strings.ToLower(wn.Message), "mite") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a warning naming the mite sidecar, got %+v", resp.Warnings)
	}
}
