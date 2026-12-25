package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// storeCreateClient stores the Controller that CommandCRUD.HandleCreate makes.
type storeCreateClient struct {
	controller.CommandCRUDClient
	store crdstore.Backend
}

func (c storeCreateClient) CreateControllerSpecSSA(ctx context.Context, namespace, name string, spec map[string]any, _ string) (*v1alpha1.Controller, error) {
	cr := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &cr.Spec); err != nil {
		return nil, err
	}
	return cr, crdstore.Create(ctx, c.store, cr)
}

// The rendered file and the create give the same objects for each bundle choice
// of the wizard.
func TestRenderController_MatchesCreate(t *testing.T) {
	const inline = `,"bundle":{"inputs":[{"itemRef":{"name":"theme","namespace":"varroa-system"}}],"variables":{"zone":"utc"}}`
	cases := []struct {
		name, cluster, spec, bundle string
		wantKinds                   []string
		wantRef                     *v1alpha1.ComposedBundleRef
	}{
		{name: "existing bundle", cluster: "core", spec: `,"composedBundleRef":{"name":"platform","namespace":"varroa-system"}`,
			wantKinds: []string{"Controller"}, wantRef: &v1alpha1.ComposedBundleRef{Name: "platform", Namespace: "varroa-system"}},
		{name: "no bundle", cluster: "core", wantKinds: []string{"Controller"}},
		{name: "inline bundle", cluster: "core", bundle: inline,
			wantKinds: []string{"ComposedBundle", "Controller"}, wantRef: &v1alpha1.ComposedBundleRef{Name: "ci-bundle"}},
		{name: "inline bundle on a member", cluster: "member-b", bundle: inline,
			wantKinds: []string{"ComposedBundle", "Controller"}, wantRef: &v1alpha1.ComposedBundleRef{Name: "ci-bundle"}},
		{name: "inline bundle replaces a reference", cluster: "core", spec: `,"composedBundleRef":{"name":"platform","namespace":"varroa-system"}`, bundle: inline,
			wantKinds: []string{"ComposedBundle", "Controller"}, wantRef: &v1alpha1.ComposedBundleRef{Name: "ci-bundle"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The body has no apiVersion and no kind, as the API contract allows.
			// The create drops the finalizer, so the file must not have it.
			ctrl := `"metadata":{"name":"ci","labels":{"tier":"web"},"annotations":{"note":"a"},"finalizers":["example.com/x"]},"spec":{"version":"2.555.1"` + tc.spec + `}`

			deps, _, _ := clusterRouteDeps(t)
			deps.Brood = newStoreBrood(deps.Store, "member-b")
			w := serveClusterRoute(deps, http.MethodPost, "/api/v1/clusters/"+tc.cluster+"/controllers/ns/render", "{"+ctrl+tc.bundle+"}")
			if w.Code != http.StatusOK {
				t.Fatalf("render status = %d: %s", w.Code, w.Body.String())
			}
			var kinds []string
			var gotCR v1alpha1.Controller
			var gotCB v1alpha1.ComposedBundle
			for _, doc := range strings.Split(w.Body.String(), "---\n") {
				var tm metav1.TypeMeta
				if err := yaml.Unmarshal([]byte(doc), &tm); err != nil {
					t.Fatalf("decode %q: %v", doc, err)
				}
				if tm.APIVersion != "varroa.dev/v1alpha1" {
					t.Errorf("apiVersion = %q in %q", tm.APIVersion, doc)
				}
				kinds = append(kinds, tm.Kind)
				var into any = &gotCR
				if tm.Kind == "ComposedBundle" {
					into = &gotCB
				}
				if err := yaml.UnmarshalStrict([]byte(doc), into); err != nil {
					t.Fatalf("decode %q: %v", doc, err)
				}
			}
			if !reflect.DeepEqual(kinds, tc.wantKinds) {
				t.Fatalf("kinds = %v, want %v", kinds, tc.wantKinds)
			}
			if !reflect.DeepEqual(gotCR.Spec.ComposedBundleRef, tc.wantRef) {
				t.Errorf("composedBundleRef = %+v, want %+v", gotCR.Spec.ComposedBundleRef, tc.wantRef)
			}

			store := crdstore.NewFake()
			crdstore.MustSeed(store, &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: "varroa-system"}})
			crud := &controller.CommandCRUD{Client: storeCreateClient{store: store}, Store: store, OperatorNamespace: "varroa-system", Logger: slog.Default()}
			req := bus.ControllersCreateRequest{Namespace: "ns", Controller: json.RawMessage("{" + ctrl + "}")}
			if tc.bundle != "" {
				req.Bundle = json.RawMessage(strings.TrimPrefix(tc.bundle, `,"bundle":`))
			}
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			var resp bus.ControllersCreateResponse
			if err := json.Unmarshal(crud.HandleCreate(raw), &resp); err != nil || resp.Error != "" {
				t.Fatalf("create: %v %s", err, resp.Error)
			}
			made, err := crdstore.Get[v1alpha1.Controller](context.Background(), store, "ci", "ns")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotCR.Spec, made.Spec) {
				t.Errorf("file spec = %+v, created spec = %+v", gotCR.Spec, made.Spec)
			}
			if gotCR.Name != made.Name || gotCR.Namespace != made.Namespace ||
				!reflect.DeepEqual(gotCR.Labels, made.Labels) || !reflect.DeepEqual(gotCR.Annotations, made.Annotations) ||
				!reflect.DeepEqual(gotCR.Finalizers, made.Finalizers) {
				t.Errorf("file metadata = %+v, created metadata = %+v", gotCR.ObjectMeta, made.ObjectMeta)
			}
			if tc.bundle == "" {
				return
			}
			madeCB, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), store, "ci-bundle", "ns")
			if err != nil {
				t.Fatal(err)
			}
			if gotCB.Name != madeCB.Name || gotCB.Namespace != madeCB.Namespace || !reflect.DeepEqual(gotCB.Spec, madeCB.Spec) {
				t.Errorf("file bundle = %+v, created bundle = %+v", gotCB, madeCB)
			}
			// Only the create can make the mark, because the Controller has no UID before.
			if len(gotCB.Annotations) != 0 {
				t.Errorf("file bundle annotations = %v, want none", gotCB.Annotations)
			}
		})
	}
}

// A body of another kind makes no Controller. Its spec decodes to an empty
// Controller spec, so the create would use the starter bundle.
func TestControllerBody_RefusesAnotherKind(t *testing.T) {
	for _, suffix := range []string{"", "/preflight", "/render"} {
		t.Run("create"+suffix, func(t *testing.T) {
			deps, _, _ := clusterRouteDeps(t)
			brood := &countingCreateBrood{storeBrood: newStoreBrood(deps.Store)}
			deps.Brood = brood
			w := serveClusterRoute(deps, http.MethodPost, "/api/v1/clusters/core/controllers/ns"+suffix,
				`{"apiVersion":"varroa.dev/v1alpha1","kind":"ComposedBundle","metadata":{"name":"ci-bundle"},"spec":{"inputs":[{"itemRef":{"name":"theme"}}]}}`)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "must be a Controller, not a ComposedBundle") {
				t.Errorf("status = %d, body %s; want 400 that names the kind", w.Code, w.Body.String())
			}
			if brood.calls != 0 {
				t.Errorf("operator calls = %d, want 0", brood.calls)
			}
		})
	}
}

// countingCreateBrood counts the create and preflight calls to the operator.
type countingCreateBrood struct {
	*storeBrood
	calls int
}

func (b *countingCreateBrood) Create(context.Context, string, ControllersCreateArgs) (*v1alpha1.Controller, []bus.Check, error) {
	b.calls++
	return &v1alpha1.Controller{}, nil, nil
}

func (b *countingCreateBrood) Preflight(context.Context, string, ControllersCreateArgs) ([]bus.Check, error) {
	b.calls++
	return nil, nil
}
