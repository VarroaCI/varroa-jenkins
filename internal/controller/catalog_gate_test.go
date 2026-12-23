package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// gateSource is a synced OCI source with no pending work. Its status reads
// the spec at Generation 2 and handles request "a".
func gateSource(now time.Time) *v1alpha1.CatalogSource {
	last := metav1.NewTime(now.Add(-time.Minute))
	return &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "oci-src",
			Namespace:   testOperatorNS,
			Generation:  2,
			Annotations: map[string]string{syncRequestedAtAnno: "a"},
		},
		Spec: v1alpha1.CatalogSourceSpec{OCIRef: "localhost:9999/none:v1"},
		Status: v1alpha1.CatalogSourceStatus{
			Phase:                  v1alpha1.CatalogSyncReady,
			ObservedRevision:       "r",
			LastSyncTime:           &last,
			LastHandledSyncRequest: "a",
			ObservedGeneration:     2,
		},
	}
}

func TestSyncCause(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		change func(src *v1alpha1.CatalogSource)
		want   v1alpha1.CatalogSyncTrigger
	}{
		{"handled request", func(*v1alpha1.CatalogSource) {}, ""},
		{"new request", func(s *v1alpha1.CatalogSource) { s.Annotations[syncRequestedAtAnno] = "b" }, v1alpha1.CatalogSyncTriggerRequest},
		{"text that is not a time", func(s *v1alpha1.CatalogSource) { s.Annotations[syncRequestedAtAnno] = "now-please" }, v1alpha1.CatalogSyncTriggerRequest},
		{"webhook", func(s *v1alpha1.CatalogSource) {
			s.Annotations[syncRequestedAtAnno] = "b"
			s.Annotations[webhookSyncRequestedAtAnno] = "b"
		}, v1alpha1.CatalogSyncTriggerWebhook},
		{"manual after webhook", func(s *v1alpha1.CatalogSource) {
			s.Annotations[webhookSyncRequestedAtAnno] = "b"
			s.Annotations[syncRequestedAtAnno] = "c"
		}, v1alpha1.CatalogSyncTriggerRequest},
		{"changed spec", func(s *v1alpha1.CatalogSource) { s.Generation = 3 }, v1alpha1.CatalogSyncTriggerSpec},
		{"first sync", func(s *v1alpha1.CatalogSource) {
			delete(s.Annotations, syncRequestedAtAnno)
			s.Status = v1alpha1.CatalogSourceStatus{}
		}, v1alpha1.CatalogSyncTriggerSpec},
		{"interval over", func(s *v1alpha1.CatalogSource) {
			past := metav1.NewTime(now.Add(-301 * time.Second))
			s.Status.LastSyncTime = &past
		}, v1alpha1.CatalogSyncTriggerPoll},
		{"no revision", func(s *v1alpha1.CatalogSource) { s.Status.ObservedRevision = "" }, v1alpha1.CatalogSyncTriggerPoll},
		{"annotation removed", func(s *v1alpha1.CatalogSource) { delete(s.Annotations, syncRequestedAtAnno) }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := gateSource(now)
			tc.change(src)
			if got := syncCause(src, now); got != tc.want {
				t.Errorf("syncCause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestDuringSyncStaysPending(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	seedSingleton(tc)
	src := reservedSource(testOperatorNS)
	src.Generation = 2
	src.Annotations = map[string]string{syncRequestedAtAnno: "a"}
	crdstore.MustSeed(tc.store, src)

	// The inventory read stands for a request that arrives during the sync.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = crdstore.Mutate[v1alpha1.CatalogSource](ctx, tc.store, updateCenterSourceName, testOperatorNS,
			func(cr *v1alpha1.CatalogSource) (bool, error) {
				cr.Annotations[syncRequestedAtAnno] = "b"
				return true, nil
			})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"plugins":[]}`))
	}))
	t.Cleanup(srv.Close)

	r := newUCReconciler(t, tc, srv.URL)
	r.Reconcile(ctx, src)

	stored, err := crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, updateCenterSourceName, testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status.LastHandledSyncRequest != "a" {
		t.Errorf("lastHandledSyncRequest = %q, want a", stored.Status.LastHandledSyncRequest)
	}
	if stored.Status.ObservedGeneration != 2 {
		t.Errorf("observedGeneration = %d, want 2", stored.Status.ObservedGeneration)
	}
	if !syncRequestPending(stored) {
		t.Error("the request that arrived during the sync must stay pending")
	}
}

func TestFailedSyncKeepsRequest(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	src := gateSource(time.Now())
	src.Generation = 4
	src.Status.ObservedGeneration = 3
	crdstore.MustSeed(tc.store, src)
	r := newUCReconciler(t, tc, "http://unused")

	r.Reconcile(ctx, src)
	if src.Status.Phase != v1alpha1.CatalogSyncError {
		t.Fatalf("phase = %q, want Error", src.Status.Phase)
	}
	if src.Status.LastSyncTrigger != v1alpha1.CatalogSyncTriggerSpec {
		t.Errorf("lastSyncTrigger = %q, want spec", src.Status.LastSyncTrigger)
	}
	if src.Status.ObservedGeneration != 3 {
		t.Errorf("observedGeneration = %d, want 3", src.Status.ObservedGeneration)
	}
	if got := syncCause(src, time.Now()); got != v1alpha1.CatalogSyncTriggerSpec {
		t.Errorf("syncCause after the failure = %q, want spec", got)
	}

	src.Annotations[syncRequestedAtAnno] = "b"
	if got := syncCause(src, time.Now()); got != v1alpha1.CatalogSyncTriggerRequest {
		t.Errorf("syncCause with a new request = %q, want request", got)
	}
	r.Reconcile(ctx, src)
	if src.Status.LastSyncTrigger != v1alpha1.CatalogSyncTriggerRequest {
		t.Errorf("lastSyncTrigger = %q, want request", src.Status.LastSyncTrigger)
	}
	if src.Status.LastHandledSyncRequest != "a" {
		t.Errorf("a failed sync must not move lastHandledSyncRequest, got %q", src.Status.LastHandledSyncRequest)
	}
}

func TestOCISourceWaitsForInterval(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	src := gateSource(time.Now())
	crdstore.MustSeed(tc.store, src)
	r := newUCReconciler(t, tc, "http://unused")

	r.Reconcile(ctx, src)

	gvr, err := crdstore.GVRFor[v1alpha1.CatalogSource]()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tc.store.StatusPatches(gvr)); n != 0 {
		t.Errorf("status patches = %d, want 0: nothing is due", n)
	}
}

func TestReadyWithWarningsClearsRequest(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{ObjectMeta: metav1.ObjectMeta{
		Name: "src", Namespace: testOperatorNS, Generation: 3,
		Annotations: map[string]string{syncRequestedAtAnno: "b"},
	}}
	crdstore.MustSeed(tc.store, src)
	r := newUCReconciler(t, tc, "http://unused")

	r.setReady(ctx, src, "r2", 1, []string{"warn"})
	if src.Status.LastHandledSyncRequest != "b" || src.Status.ObservedGeneration != 3 {
		t.Fatalf("status = handled %q, generation %d; want b, 3", src.Status.LastHandledSyncRequest, src.Status.ObservedGeneration)
	}
	stored, err := crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, "src", testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status.LastHandledSyncRequest != "b" || stored.Status.ObservedGeneration != 3 {
		t.Errorf("stored status = handled %q, generation %d; want b, 3", stored.Status.LastHandledSyncRequest, stored.Status.ObservedGeneration)
	}

	delete(src.Annotations, syncRequestedAtAnno)
	r.setReady(ctx, src, "r3", 1, nil)
	if src.Status.LastHandledSyncRequest != "b" {
		t.Errorf("a later ready without an annotation must keep handled %q, got %q", "b", src.Status.LastHandledSyncRequest)
	}
}

func TestNewLeaderRunsPendingRequest(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	src := gateSource(time.Now())
	src.Generation = 4
	src.Status.ObservedGeneration = 3
	crdstore.MustSeed(tc.store, src)

	// The first replica fails a spec sync.
	first := newUCReconciler(t, tc, "http://unused")
	first.Reconcile(ctx, src)

	// A request arrives after that failure.
	if _, err := crdstore.Mutate[v1alpha1.CatalogSource](ctx, tc.store, "oci-src", testOperatorNS,
		func(cr *v1alpha1.CatalogSource) (bool, error) {
			cr.Annotations[syncRequestedAtAnno] = "b"
			return true, nil
		}); err != nil {
		t.Fatal(err)
	}

	// A new leader reads the object from the store.
	stored, err := crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, "oci-src", testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	gvr, err := crdstore.GVRFor[v1alpha1.CatalogSource]()
	if err != nil {
		t.Fatal(err)
	}
	before := len(tc.store.StatusPatches(gvr))

	second := newUCReconciler(t, tc, "http://unused")
	second.Reconcile(ctx, stored)

	if stored.Status.LastSyncTrigger != v1alpha1.CatalogSyncTriggerRequest {
		t.Errorf("lastSyncTrigger = %q, want request", stored.Status.LastSyncTrigger)
	}
	if n := len(tc.store.StatusPatches(gvr)); n <= before {
		t.Error("the new leader must write a status patch for the pending request")
	}
}

func TestManyRequestsMakeOneSync(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	seedSingleton(tc)
	uc := newUCTestServer(t)
	uc.entries = []inventoryEntry{{Name: "a", Version: "1.0", SHA256: "sha256:a", DependenciesKnown: true}}
	r := newUCReconciler(t, tc, uc.URL)
	src := reservedSource(testOperatorNS)
	crdstore.MustSeed(tc.store, src)

	r.Reconcile(ctx, src)
	base := uc.calls

	body, err := json.Marshal(bus.CatalogSyncRequest{Namespace: testOperatorNS, Name: updateCenterSourceName})
	if err != nil {
		t.Fatal(err)
	}
	crud := &ConfigCRUD{Store: tc.store, Logger: discardLogger()}
	for i := 0; i < 20; i++ {
		crud.HandleSourceSync(body)
	}

	stored, err := crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, updateCenterSourceName, testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	r.Reconcile(ctx, stored)

	stored, err = crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, updateCenterSourceName, testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	r.Reconcile(ctx, stored)

	if got := uc.calls - base; got != 1 {
		t.Errorf("20 requests made %d inventory reads, want 1", got)
	}
}
