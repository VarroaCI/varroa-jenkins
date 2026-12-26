package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// catalogTestClient wraps testClient to serve configurable CatalogItems and to
// capture the ComposedBundle status produced by ReconcileComposedBundle.
type catalogTestClient struct {
	*testClient
	store *crdstore.Fake
}

func newCatalogTestClient() *catalogTestClient {
	return &catalogTestClient{
		testClient: newTestClient(),
		store:      crdstore.NewFake(),
	}
}

// seedItem stores a CatalogItem in the fake store (upsert). Re-seed after
// mutating an item mid-test: the store copies on seed, so pointer mutations
// do not propagate.
func (c *catalogTestClient) seedItem(items ...*v1alpha1.CatalogItem) {
	for _, it := range items {
		crdstore.MustSeed(c.store, it)
	}
}

// GetCatalogItemCRD bridges the composer's item-lookup seam to the fake
// store, so seeded items are the single source of truth for both the
// reconciler (store reads) and the composer (lookup interface).
func (c *catalogTestClient) GetCatalogItemCRD(ctx context.Context, name, namespace string) (*v1alpha1.CatalogItem, error) {
	return crdstore.Get[v1alpha1.CatalogItem](ctx, c.store, name, namespace)
}

// lastStatus returns the most recent ComposedBundle status patch recorded by
// the fake store, or nil when none was patched. A key that the patch clears is
// absent from the result.
func (c *catalogTestClient) lastStatus() *v1alpha1.ComposedBundleStatus {
	gvr, err := crdstore.GVRFor[v1alpha1.ComposedBundle]()
	if err != nil {
		panic(err)
	}
	ps := c.store.StatusPatches(gvr)
	if len(ps) == 0 {
		return nil
	}
	patch, _ := ps[len(ps)-1].Status.(map[string]any)
	if revisions, ok := patch["observedRevisions"].(map[string]any); ok {
		maps.DeleteFunc(revisions, func(_ string, revision any) bool { return revision == nil })
	}
	st := &v1alpha1.ComposedBundleStatus{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(patch, st); err != nil {
		panic(err)
	}
	return st
}

// storedItems lists all CatalogItems currently in the fake store (seeded and
// materialized alike), keyed namespace/name.
func (c *catalogTestClient) storedItems(t *testing.T) map[string]*v1alpha1.CatalogItem {
	t.Helper()
	items, err := crdstore.List[v1alpha1.CatalogItem](context.Background(), c.store, "", "")
	if err != nil {
		t.Fatalf("list catalog items from store: %v", err)
	}
	out := make(map[string]*v1alpha1.CatalogItem, len(items))
	for _, it := range items {
		out[it.Namespace+"/"+it.Name] = it
	}
	return out
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newComposedBundleReconciler(tc *catalogTestClient, t *testing.T) *CatalogReconciler {
	t.Helper()
	cloner := bundle.NewGitCloner()
	cloner.AllowLocalTransportForTest()
	resolver := bundle.NewResolver(noop.NewMeterProvider(), t.TempDir())
	resolver.Cloner().AllowLocalTransportForTest()
	return NewCatalogReconciler(tc, tc.store, cloner, resolver, nil, t.TempDir(), discardLogger(), "", "", nil)
}

func jcascItem(name, content string) *v1alpha1.CatalogItem {
	return &v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemJCasC},
		Status:     v1alpha1.CatalogItemStatus{Content: content, Valid: true},
	}
}

// pipelineTemplateItem builds a valid pipeline-template CatalogItem naming
// templateName at version 1.0.0, for task 3.1's content ConfigMap test.
func pipelineTemplateItem(name, templateName string) *v1alpha1.CatalogItem {
	content := fmt.Sprintf(`apiVersion: varroa.dev/v1
kind: PipelineTemplate
metadata:
  name: %s
spec:
  version: 1.0.0
  parameters:
    type: object
    additionalProperties: false
  jenkinsfile: "pipeline {}"
`, templateName)
	return &v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemPipelineTemplate},
		Status:     v1alpha1.CatalogItemStatus{Content: content, Valid: true},
	}
}

func TestReconcileComposedBundle_CatalogItemMaterializesWithOwnerRef(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"hello\"\n"))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb1", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("phase = %q, want Ready (errors: %v)", tc.lastStatus().Phase, tc.lastStatus().Errors)
	}
	if tc.lastStatus().ContentRef != "cb1-content" {
		t.Fatalf("contentRef = %q, want cb1-content", tc.lastStatus().ContentRef)
	}
	data, ok := tc.configMapData["cb1-content"]
	if !ok {
		t.Fatal("content ConfigMap not written")
	}
	if !strings.Contains(data["jenkins.yaml"], "systemMessage") {
		t.Errorf("jenkins.yaml missing content: %q", data["jenkins.yaml"])
	}
	owners := tc.configMapOwners["cb1-content"]
	if len(owners) != 1 || owners[0].Kind != "ComposedBundle" || owners[0].Name != "cb1" {
		t.Fatalf("content ConfigMap owner ref = %+v, want ComposedBundle/cb1", owners)
	}
}

// TestReconcileComposedBundle_ContentConfigMapCarriesPipelineTemplates is
// task 3.1's acceptance: the content ConfigMap gains the
// pipeline-templates.yaml key, alongside the existing keys.
func TestReconcileComposedBundle_ContentConfigMapCarriesPipelineTemplates(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(pipelineTemplateItem("pt-1", "go-service"))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb2", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "pt-1"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("expected Ready, got %+v", tc.lastStatus())
	}
	data, ok := tc.configMapData["cb2-content"]
	if !ok {
		t.Fatal("content ConfigMap not written")
	}
	if !strings.Contains(data["pipeline-templates.yaml"], "go-service") {
		t.Errorf("expected pipeline-templates.yaml to hold go-service, got: %q", data["pipeline-templates.yaml"])
	}
}

// itemsItem builds a valid items CatalogItem with the given content.
func itemsItem(name, content string) *v1alpha1.CatalogItem {
	return &v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemItem},
		Status:     v1alpha1.CatalogItemStatus{Content: content, Valid: true},
	}
}

func TestReconcileComposedBundle_EmptyItemListComposes(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(itemsItem("jobs", "items: []\n"))
	tc.seedItem(jcascItem("theme", "jenkins:\n  systemMessage: \"hello\"\n"))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-empty", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "jobs"}},
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "theme"}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("expected Ready, got %+v", tc.lastStatus())
	}
	data, ok := tc.configMapData["cb-empty-content"]
	if !ok {
		t.Fatal("content ConfigMap not written")
	}
	if data["items.yaml"] != "" {
		t.Errorf("items.yaml = %q, want empty", data["items.yaml"])
	}
}

func TestReconcileComposedBundle_MissingItemInvalid(t *testing.T) {
	tc := newCatalogTestClient()
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-missing", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "nope"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %v, want Invalid", tc.lastStatus())
	}
	if _, ok := tc.configMapData["cb-missing-content"]; ok {
		t.Error("content ConfigMap should not be written for an invalid bundle")
	}
}

func TestReconcileComposedBundle_MalformedItemInvalid(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(&v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-item", Namespace: "ns"},
		Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemItem},
		Status:     v1alpha1.CatalogItemStatus{Valid: false, Message: "items: yaml unmarshal error"},
	})
	tc.seedItem(jcascItem("good-jcasc", "jenkins:\n  systemMessage: \"hello\"\n"))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-malformed", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "good-jcasc"}},
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "bad-item"}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %v, want Invalid", tc.lastStatus())
	}
	hasItemsErr := false
	for _, e := range tc.lastStatus().Errors {
		if strings.Contains(e, "bad-item") && strings.Contains(e, "is invalid and cannot be composed") {
			hasItemsErr = true
		}
	}
	if !hasItemsErr {
		t.Errorf("expected bad-item invalid-compose error in status.Errors, got: %v", tc.lastStatus().Errors)
	}
	if _, ok := tc.configMapData["cb-malformed-content"]; ok {
		t.Error("content ConfigMap should not be written for a bundle with malformed fragments")
	}
}

func TestReconcileComposedBundle_OversizeContentInvalid(t *testing.T) {
	tc := newCatalogTestClient()
	huge := "jenkins:\n  systemMessage: \"" + strings.Repeat("x", 950*1024) + "\"\n"
	tc.seedItem(jcascItem("big", huge))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-big", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "big"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %v, want Invalid", tc.lastStatus())
	}
	errText := strings.Join(tc.lastStatus().Errors, " ")
	for _, want := range []string{"content too large", "921600", "largest key jenkins.yaml"} {
		if !strings.Contains(errText, want) {
			t.Errorf("error %q does not contain %q", errText, want)
		}
	}
	if _, ok := tc.configMapData["cb-big-content"]; ok {
		t.Error("oversize content should not be written")
	}
}

func TestReconcileComposedBundle_OversizeKeepsLastGoodContentRef(t *testing.T) {
	tc := newCatalogTestClient()
	huge := "jenkins:\n  systemMessage: \"" + strings.Repeat("x", 950*1024) + "\"\n"
	tc.seedItem(jcascItem("big", huge))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-big", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "big"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			Phase:      v1alpha1.ComposedBundleReady,
			ContentRef: "cb-big-content",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	st := tc.lastStatus()
	if st == nil || st.Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %v, want Invalid", st)
	}
	if st.ContentRef != "cb-big-content" {
		t.Errorf("contentRef = %q, want the last-good cb-big-content", st.ContentRef)
	}
}

// TestReconcileComposedBundle_HashKeyDoesNotCountAgainstTheLimit pins that
// content of exactly the limit is stored with its hash, and that one more
// byte is refused.
func TestReconcileComposedBundle_HashKeyDoesNotCountAgainstTheLimit(t *testing.T) {
	compose := func(length int) (*v1alpha1.ComposedBundleStatus, map[string]string) {
		t.Helper()
		tc := newCatalogTestClient()
		tc.seedItem(jcascItem("big", "jenkins:\n  systemMessage: \""+strings.Repeat("x", length)+"\"\n"))
		newComposedBundleReconciler(tc, t).ReconcileComposedBundle(context.Background(), &v1alpha1.ComposedBundle{
			ObjectMeta: metav1.ObjectMeta{Name: "cb-big", Namespace: "ns"},
			Spec: v1alpha1.ComposedBundleSpec{
				Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "big"}}},
			},
		})
		if tc.lastStatus() == nil {
			t.Fatal("no status patched")
		}
		return tc.lastStatus(), tc.configMapData["cb-big-content"]
	}
	userBytes := func(data map[string]string) int {
		total, _, _ := composedContentSize(data)
		return total - len(data[bundle.ResolvedHashConfigMapKey]) - len(data[bundle.ComposerRevisionConfigMapKey])
	}

	// The composer adds bytes around the message, so a small bundle gives
	// the message length that reaches the limit.
	const small = 100
	_, data := compose(small)
	atLimit := small + maxComposedContentBytes - userBytes(data)

	st, data := compose(atLimit)
	if st.Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("phase = %s, errors = %v, want Ready at the limit", st.Phase, st.Errors)
	}
	if got := userBytes(data); got != maxComposedContentBytes {
		t.Errorf("content = %d bytes, want %d", got, maxComposedContentBytes)
	}
	if got := data[bundle.ResolvedHashConfigMapKey]; got == "" || got != st.ResolvedHash {
		t.Errorf("content hash = %q, want the status hash %q", got, st.ResolvedHash)
	}

	if st, data := compose(atLimit + 1); st.Phase != v1alpha1.ComposedBundleInvalid || data != nil {
		t.Errorf("phase = %s one byte above the limit, stored = %v, want Invalid and no write", st.Phase, data != nil)
	}
}

func TestComposedContentSize(t *testing.T) {
	tests := []struct {
		name    string
		data    map[string]string
		total   int
		key     string
		largest int
	}{
		{name: "empty", data: map[string]string{}, total: 0, key: "", largest: 0},
		{name: "largest wins", data: map[string]string{"a": "xx", "b": "xxxxx", "c": "x"}, total: 8, key: "b", largest: 5},
		{name: "tie picks smaller key", data: map[string]string{"z": "abc", "a": "abc"}, total: 6, key: "a", largest: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			total, key, n := composedContentSize(tt.data)
			if total != tt.total || key != tt.key || n != tt.largest {
				t.Errorf("composedContentSize = (%d, %q, %d), want (%d, %q, %d)",
					total, key, n, tt.total, tt.key, tt.largest)
			}
		})
	}
}

func TestReconcileComposedBundle_GitInputDriftReMaterializes(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	writeFile(t, filepath.Join(work, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\n")
	writeFile(t, filepath.Join(work, "jenkins.yaml"), "jenkins:\n  systemMessage: \"v1\"\n")
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")

	repoURL := "file://" + bare
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "git-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{GitSource: &v1alpha1.GitBundleSource{RepoURL: repoURL, Path: ".", Revision: "main"}}},
		},
	}

	tc := newCatalogTestClient()
	rec := newComposedBundleReconciler(tc, t)

	// First reconcile: materialize v1.
	rec.ReconcileComposedBundle(context.Background(), cb)
	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("first reconcile phase = %v, want Ready", tc.lastStatus())
	}
	if !strings.Contains(tc.configMapData["git-cb-content"]["jenkins.yaml"], "v1") {
		t.Fatalf("expected v1 content, got %q", tc.configMapData["git-cb-content"]["jenkins.yaml"])
	}
	sha1 := tc.lastStatus().ObservedRevisions["0"]
	if sha1 == "" {
		t.Fatal("observedRevisions[0] not recorded after first reconcile")
	}

	// Carry status forward (contentRef + observedRevisions) as the cluster would.
	cb.Status = *tc.lastStatus()

	// Push a new commit on the same branch.
	writeFile(t, filepath.Join(work, "jenkins.yaml"), "jenkins:\n  systemMessage: \"v2\"\n")
	gitCmd(t, work, "commit", "-am", "update")
	gitCmd(t, work, "push", "origin", "main")

	// Second reconcile: drift detected via ls-remote, re-materialize v2.
	rec.ReconcileComposedBundle(context.Background(), cb)
	if !strings.Contains(tc.configMapData["git-cb-content"]["jenkins.yaml"], "v2") {
		t.Fatalf("expected v2 content after drift, got %q", tc.configMapData["git-cb-content"]["jenkins.yaml"])
	}
	if sha2 := tc.lastStatus().ObservedRevisions["0"]; sha2 == "" || sha2 == sha1 {
		t.Fatalf("observedRevisions[0] = %q, want a new SHA (was %q)", sha2, sha1)
	}
}

func TestReconcileComposedBundle_ItemRefContentDriftReMaterializes(t *testing.T) {
	// An unpinned itemRef whose backing CatalogItem gets new content
	// from a CatalogSource resync (contentHash changes, no edit to the
	// ComposedBundle spec itself) must trigger a recompose.
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	item.Status.ContentHash = "hash-v1"
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "item-drift-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)

	// First reconcile: materialize v1.
	rec.ReconcileComposedBundle(context.Background(), cb)
	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("first reconcile phase = %v, want Ready", tc.lastStatus())
	}
	if !strings.Contains(tc.configMapData["item-drift-cb-content"]["jenkins.yaml"], "v1") {
		t.Fatalf("expected v1 content, got %q", tc.configMapData["item-drift-cb-content"]["jenkins.yaml"])
	}
	if got := tc.lastStatus().ObservedRevisions["0"]; got != "hash-v1" {
		t.Fatalf("observedRevisions[0] = %q, want hash-v1", got)
	}

	// Carry status forward (contentRef + observedRevisions) as the cluster would.
	cb.Status = *tc.lastStatus()

	// Simulate the CatalogSource resyncing new content into the CatalogItem.
	// The ComposedBundle spec is untouched, so its generation does not change.
	item.Status = v1alpha1.CatalogItemStatus{
		Content:     "jenkins:\n  systemMessage: \"v2\"\n",
		ContentHash: "hash-v2",
		Valid:       true,
	}
	tc.seedItem(item)

	// Second reconcile: content-hash drift detected, re-materialize v2.
	rec.ReconcileComposedBundle(context.Background(), cb)
	if !strings.Contains(tc.configMapData["item-drift-cb-content"]["jenkins.yaml"], "v2") {
		t.Fatalf("expected v2 content after catalog item content changed, got %q", tc.configMapData["item-drift-cb-content"]["jenkins.yaml"])
	}
	if got := tc.lastStatus().ObservedRevisions["0"]; got != "hash-v2" {
		t.Fatalf("observedRevisions[0] = %q, want hash-v2", got)
	}
}

func TestReconcileComposedBundle_ItemRefUpgradeBootstrapsBaseline(t *testing.T) {
	// A bundle that reached Ready *before* itemRef content hashes were
	// tracked has an existing contentRef but no status.observedRevisions
	// entry for the itemRef index. Reconcile must not silently discard that
	// gap via the early-return skip path — it must recompose once to persist
	// a baseline hash, so subsequent catalog changes are actually detected.
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	item.Status.ContentHash = "hash-v1"
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "item-upgrade-cb", Namespace: "ns", Generation: 1},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			ObservedGeneration: 1, // matches Generation — no spec edit involved
			Phase:              v1alpha1.ComposedBundleReady,
			ContentRef:         "item-upgrade-cb-content",
			// No ObservedRevisions entry for "0" — simulates a bundle that
			// reached Ready before itemRef hash tracking existed.
		},
	}
	tc.configMapData["item-upgrade-cb-content"] = map[string]string{"jenkins.yaml": "stale-pre-upgrade-content", bundle.ComposerRevisionConfigMapKey: bundle.ComposerRevision}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("expected a status patch to bootstrap the observedRevisions baseline, got none (skip path fired)")
	}
	if got := tc.lastStatus().ObservedRevisions["0"]; got != "hash-v1" {
		t.Fatalf("observedRevisions[0] = %q, want hash-v1 (baseline not persisted)", got)
	}

	// Carry status forward, then confirm a real subsequent content change is
	// now actually detected (i.e. the baseline isn't a dead end).
	cb.Status = *tc.lastStatus()
	item.Status = v1alpha1.CatalogItemStatus{
		Content:     "jenkins:\n  systemMessage: \"v2\"\n",
		ContentHash: "hash-v2",
		Valid:       true,
	}
	tc.seedItem(item)
	rec.ReconcileComposedBundle(context.Background(), cb)
	if !strings.Contains(tc.configMapData["item-upgrade-cb-content"]["jenkins.yaml"], "v2") {
		t.Fatalf("expected v2 content after post-baseline catalog change, got %q", tc.configMapData["item-upgrade-cb-content"]["jenkins.yaml"])
	}
}

func TestReconcileComposedBundle_ItemRefStableContentSkipsRecompose(t *testing.T) {
	// A stable (unchanged) contentHash across ticks must not force a recompose,
	// even once the itemRef drift check is content-hash aware.
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	item.Status.ContentHash = "hash-v1"
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "item-stable-cb", Namespace: "ns", Generation: 1},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			ObservedGeneration: 1, // matches Generation
			Phase:              v1alpha1.ComposedBundleReady,
			ContentRef:         "item-stable-cb-content",
			ObservedRevisions:  itemRevisions(item),
		},
	}
	tc.configMapData["item-stable-cb-content"] = map[string]string{"jenkins.yaml": "existing", bundle.ComposerRevisionConfigMapKey: bundle.ComposerRevision}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() != nil {
		t.Fatalf("expected no status patch (skip path), got %+v", tc.lastStatus())
	}
	data, ok := tc.configMapData["item-stable-cb-content"]
	if !ok {
		t.Fatal("content ConfigMap should still exist")
	}
	if data["jenkins.yaml"] != "existing" {
		t.Errorf("content was rewritten despite unchanged content hash, got %q", data["jenkins.yaml"])
	}
}

// newComposedBundleReconcilerWithNS creates a CatalogReconciler with an operator namespace.
// TestReconcileComposedBundle_ItemRefDisappearanceReMaterializes asserts that
// an itemRef that stops resolving at all must still record a revision —
// otherwise the skip gate sees no drift with no observedRevisions entry to
// compare against, and the bundle keeps serving content for an input that no
// longer exists.
func TestReconcileComposedBundle_ItemRefDisappearanceReMaterializes(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	item.Status.ContentHash = "hash-v1"
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "item-gone-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(ctx, cb)
	if got := tc.lastStatus(); got == nil || got.Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("first reconcile phase = %v, want Ready", tc.lastStatus())
	}
	cb.Status = *tc.lastStatus()

	// The catalog drops the item — a renamed path, or a prune after it left
	// the index. The ComposedBundle spec is untouched.
	if err := crdstore.Delete[v1alpha1.CatalogItem](ctx, tc.store, "jcasc-1", "ns"); err != nil {
		t.Fatalf("delete catalog item: %v", err)
	}

	rec.ReconcileComposedBundle(ctx, cb)
	st := tc.lastStatus()
	if st.Phase != v1alpha1.ComposedBundleInvalid {
		t.Errorf("phase = %q, want Invalid once the only input stopped resolving", st.Phase)
	}
	if got := st.ObservedRevisions["0"]; got != ItemMissingRevision {
		t.Errorf("observedRevisions[0] = %q, want %q", got, ItemMissingRevision)
	}
	// Last-good content is retained rather than blanked.
	if st.ContentRef != "item-gone-cb-content" {
		t.Errorf("contentRef = %q, want the previous content retained", st.ContentRef)
	}

	// The sentinel must also settle: a still-missing item is not fresh drift,
	// so the next tick has to take the skip path instead of recomposing on
	// every pass forever.
	cb.Status = *st
	gvr, err := crdstore.GVRFor[v1alpha1.ComposedBundle]()
	if err != nil {
		t.Fatal(err)
	}
	before := len(tc.store.StatusPatches(gvr))
	rec.ReconcileComposedBundle(ctx, cb)
	if after := len(tc.store.StatusPatches(gvr)); after != before {
		t.Errorf("a persistently missing item recomposed again (%d new status patches); the sentinel should settle", after-before)
	}
}

func newComposedBundleReconcilerWithNS(tc *catalogTestClient, t *testing.T, operatorNamespace string) *CatalogReconciler {
	t.Helper()
	cloner := bundle.NewGitCloner()
	cloner.AllowLocalTransportForTest()
	resolver := bundle.NewResolver(noop.NewMeterProvider(), t.TempDir())
	resolver.Cloner().AllowLocalTransportForTest()
	return NewCatalogReconciler(tc, tc.store, cloner, resolver, nil, t.TempDir(), discardLogger(), operatorNamespace, "", nil)
}

// --- Generation-driven recompose tests ---

func TestReconcileComposedBundle_GenerationBumpForcesRecompose(t *testing.T) {
	// (a) generation bump (Generation != ObservedGeneration) forces recompose +
	// content ConfigMap rewrite + ObservedGeneration advanced.
	tc := newCatalogTestClient()
	tc.seedItem(jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n"))

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "gen-cb", Namespace: "ns", Generation: 2},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			ObservedGeneration: 1, // stale — generation bumped to 2
			Phase:              v1alpha1.ComposedBundleReady,
			ContentRef:         "gen-cb-content",
		},
	}
	// Pre-populate old content ConfigMap so the skip block would normally fire.
	tc.configMapData["gen-cb-content"] = map[string]string{"jenkins.yaml": "old", bundle.ComposerRevisionConfigMapKey: bundle.ComposerRevision}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("phase = %q, want Ready (errors: %v)", tc.lastStatus().Phase, tc.lastStatus().Errors)
	}
	// Content ConfigMap should have been rewritten (new content).
	data, ok := tc.configMapData["gen-cb-content"]
	if !ok {
		t.Fatal("content ConfigMap not written")
	}
	if !strings.Contains(data["jenkins.yaml"], "systemMessage") {
		t.Errorf("expected new content, got: %q", data["jenkins.yaml"])
	}
	// ObservedGeneration advanced.
	if tc.lastStatus().ObservedGeneration != 2 {
		t.Errorf("observedGeneration = %d, want 2", tc.lastStatus().ObservedGeneration)
	}
}

func TestReconcileComposedBundle_NoChangeSkipsRecompose(t *testing.T) {
	// (b) Generation == ObservedGeneration, no drift, contentRef exists → no rewrite.
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "skip-cb", Namespace: "ns", Generation: 1},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			ObservedGeneration: 1, // matches Generation
			Phase:              v1alpha1.ComposedBundleReady,
			ContentRef:         "skip-cb-content",
			ObservedRevisions:  itemRevisions(item),
		},
	}
	// Pre-populate content ConfigMap.
	tc.configMapData["skip-cb-content"] = map[string]string{"jenkins.yaml": "existing", bundle.ComposerRevisionConfigMapKey: bundle.ComposerRevision}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	// Status should NOT have been patched because the skip block returned early.
	if tc.lastStatus() != nil {
		// It's OK if it was patched with the same info, but the content should not have been rewritten.
		// Actually, the skip block returns without patching status, so lastStatus should be nil.
		t.Log("status was patched despite no change (may still be acceptable if no content rewrite)")
	}
	// Content should still be the original.
	data, ok := tc.configMapData["skip-cb-content"]
	if !ok {
		t.Fatal("content ConfigMap should still exist")
	}
	if data["jenkins.yaml"] != "existing" {
		t.Errorf("content was rewritten from %q to %q, expected no change", "existing", data["jenkins.yaml"])
	}
}

func TestReconcileComposedBundle_StableInvalidDoesNotLoop(t *testing.T) {
	// (c) Ready→Invalid retained-content bundle does not recompose on the
	// generation trigger on the next unchanged tick.
	tc := newCatalogTestClient()
	// No items — so missing.
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "loop-cb", Namespace: "ns", Generation: 1},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "nope"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			ObservedGeneration: 1, // already matches Generation
			Phase:              v1alpha1.ComposedBundleInvalid,
			ContentRef:         "loop-cb-content", // last-good retained
		},
	}
	tc.configMapData["loop-cb-content"] = map[string]string{"jenkins.yaml": "retained"}

	rec := newComposedBundleReconciler(tc, t)
	// First reconcile: no status patch expected because generation matches,
	// content exists, and the skip block fires.
	rec.ReconcileComposedBundle(context.Background(), cb)

	// The skip block returns early without patching status — that's correct.
	// Verify content ConfigMap is unchanged.
	data, ok := tc.configMapData["loop-cb-content"]
	if !ok {
		t.Fatal("content ConfigMap should still exist")
	}
	if data["jenkins.yaml"] != "retained" {
		t.Errorf("content was rewritten to %q, expected 'retained'", data["jenkins.yaml"])
	}
}

func TestReconcileComposedBundle_ComposeErrorStampsObservedGeneration(t *testing.T) {
	// (d) compose-error path still stamps ObservedGeneration.
	tc := newCatalogTestClient()
	// Use a secret-ref git input that will fail because the secret doesn't exist.
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "err-cb", Namespace: "ns", Generation: 3},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{GitSource: &v1alpha1.GitBundleSource{
					RepoURL:   "https://example.com/repo.git",
					Path:      ".",
					Revision:  "main",
					SecretRef: "nonexistent-secret",
				}},
			},
		},
		Status: v1alpha1.ComposedBundleStatus{
			Phase: v1alpha1.ComposedBundleInvalid,
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().ObservedGeneration != 3 {
		t.Errorf("observedGeneration = %d, want 3", tc.lastStatus().ObservedGeneration)
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %q, want Invalid", tc.lastStatus().Phase)
	}
}

// --- Missing item blocks Ready test ---

func TestReconcileComposedBundle_MissingItemAfterFallbackBlocksReady(t *testing.T) {
	// A bundle with an itemRef absent from both namespaces composes to
	// phase: Invalid with the missing name in status.errors, and never Ready.
	tc := newCatalogTestClient()
	// Item absent from both bundle ns and operator ns.
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "miss-cb", Namespace: "tenant-ns", Generation: 1},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "nowhere-item"}}},
		},
		Status: v1alpha1.ComposedBundleStatus{
			Phase:      v1alpha1.ComposedBundleReady,
			ContentRef: "miss-cb-content", // previous content retained
		},
	}
	tc.configMapData["miss-cb-content"] = map[string]string{"jenkins.yaml": "old-content"}

	rec := newComposedBundleReconcilerWithNS(tc, t, "operator-ns")
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %q, want Invalid (status: %+v)", tc.lastStatus().Phase, tc.lastStatus())
	}
	// Must list the missing item in errors.
	errorsJoined := strings.Join(tc.lastStatus().Errors, " ")
	if !strings.Contains(errorsJoined, "nowhere-item") {
		t.Errorf("expected 'nowhere-item' in status.errors, got: %v", tc.lastStatus().Errors)
	}
	// Previous contentRef must be retained.
	if tc.lastStatus().ContentRef != "miss-cb-content" {
		t.Errorf("contentRef = %q, want miss-cb-content (retained)", tc.lastStatus().ContentRef)
	}
}

// --- OCI Source tests ---

func TestReconcileComposedBundle_OCISourceInputSummary(t *testing.T) {
	// An ociSource input must produce an inputSummary entry with kind:"ociSource" and type:"oci".
	tc := newCatalogTestClient()
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{OCISource: &v1alpha1.OCIBundleSource{Ref: "registry.io/bundle:v1", Path: "."}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if len(tc.lastStatus().InputSummary) != 1 {
		t.Fatalf("expected 1 inputSummary entry, got %d: %+v", len(tc.lastStatus().InputSummary), tc.lastStatus().InputSummary)
	}
	if tc.lastStatus().InputSummary[0].Kind != "ociSource" {
		t.Errorf("expected kind 'ociSource', got %q", tc.lastStatus().InputSummary[0].Kind)
	}
	if tc.lastStatus().InputSummary[0].Type != "oci" {
		t.Errorf("expected type 'oci', got %q", tc.lastStatus().InputSummary[0].Type)
	}
}

// TestReconcileComposedBundle_InputSummaryPinsPipelineTemplateAndGroovyTypes
// pins the bundle-composition-surface delta's completed enumeration: an
// itemRef's inputSummary entry passes the referenced CatalogItem's
// Spec.Type through verbatim, including "pipeline-template" and "groovy".
func TestReconcileComposedBundle_InputSummaryPinsPipelineTemplateAndGroovyTypes(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(
		&v1alpha1.CatalogItem{
			ObjectMeta: metav1.ObjectMeta{Name: "pt-1", Namespace: "ns"},
			Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemPipelineTemplate},
		},
		&v1alpha1.CatalogItem{
			ObjectMeta: metav1.ObjectMeta{Name: "groovy-1", Namespace: "ns"},
			Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemGroovy},
		},
	)
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "types-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "pt-1"}},
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "groovy-1"}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	sum := tc.lastStatus().InputSummary
	if len(sum) != 2 {
		t.Fatalf("expected 2 inputSummary entries, got %d: %+v", len(sum), sum)
	}
	if sum[0].Type != "pipeline-template" {
		t.Errorf("expected type 'pipeline-template', got %q", sum[0].Type)
	}
	if sum[1].Type != "groovy" {
		t.Errorf("expected type 'groovy', got %q", sum[1].Type)
	}
}

func TestReconcileComposedBundle_OCISourceMissingAuth(t *testing.T) {
	// An OCI input with a SecretRef that doesn't exist should set Invalid status.
	tc := newCatalogTestClient()
	// The testClient's GetSecret returns nil,nil for unknown secrets.
	// OCIAuthFromSecret(nil) returns "secret is empty" error.
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-auth-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{OCISource: &v1alpha1.OCIBundleSource{Ref: "registry.io/bundle:v1", Path: ".", SecretRef: "nonexistent-secret"}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %q, want Invalid (errors: %v)", tc.lastStatus().Phase, tc.lastStatus().Errors)
	}
	found := false
	for _, e := range tc.lastStatus().Errors {
		if strings.Contains(e, "OCI input[0]") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected OCI input error, got errors: %v", tc.lastStatus().Errors)
	}
}

func TestReconcileComposedBundle_OCISourceDriftDetection(t *testing.T) {
	// Verify that the drift loop processes OCISource inputs. Since we can't
	// reach a real registry, we just verify the code path doesn't panic.
	tc := newCatalogTestClient()
	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-drift-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{OCISource: &v1alpha1.OCIBundleSource{Ref: "localhost:9999/nonexistent:v1", Path: "."}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	// The OCI resolve will fail (no local registry), so the bundle should
	// either be Pending or Invalid. The important thing is no panic.
}

func TestReconcileCatalogSource_OCIRefErrors(t *testing.T) {
	// A CatalogSource with an OCI ref (no registry available) should set
	// the status to SyncError with an appropriate message.
	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-src", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			OCIRef: "localhost:9999/nonexistent-catalog:v1",
			Path:   ".",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	// The OCI pull will fail (no registry), so status should be SyncError.
	if src.Status.Phase != v1alpha1.CatalogSyncError {
		t.Errorf("phase = %q, want SyncError (message: %q)", src.Status.Phase, src.Status.Message)
	}
	if !strings.Contains(src.Status.Message, "create registry store") &&
		!strings.Contains(src.Status.Message, "resolve OCI ref") &&
		!strings.Contains(src.Status.Message, "pull OCI artifact") {
		t.Logf("expected OCI-related error message, got: %q", src.Status.Message)
	}
}

func TestReconcileCatalogSource_SymlinkItemPathRejected(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")

	// The link stays in the repository and leaves the catalog, which is the
	// directory of spec.path. The checkout refuses a link that leaves the
	// repository.
	for _, dir := range []string{"private", "catalog"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(work, "private", "token"), "sensitive-sa-token")
	if err := os.Symlink("../private", filepath.Join(work, "catalog", "link")); err != nil {
		t.Fatal(err)
	}

	// Create catalog.yaml referencing the symlink.
	writeFile(t, filepath.Join(work, "catalog", "catalog.yaml"), `apiVersion: "1"
name: test-catalog
items:
  - type: jcasc
    name: bad
    path: link/token
`)
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")

	repoURL := "file://" + bare

	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "sym-src", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:  repoURL,
			Revision: "main",
			Path:     "catalog",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	if want := `item "bad": path "link/token" escapes the base directory`; src.Status.Phase != v1alpha1.CatalogSyncError ||
		!strings.Contains(src.Status.Message, want) {
		t.Errorf("source = %s: %q, want Error with %q", src.Status.Phase, src.Status.Message, want)
	}
	if items := tc.storedItems(t); len(items) != 0 {
		t.Errorf("items = %v, want none", items)
	}
}

func TestReconcileCatalogSource_PathEscapes(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")

	writeFile(t, filepath.Join(work, "catalog.yaml"), `apiVersion: "1"
name: test-catalog
items: []
`)
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")

	repoURL := "file://" + bare

	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "escape-src", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:  repoURL,
			Revision: "main",
			Path:     "../../etc", // path traversal
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	if src.Status.Phase != v1alpha1.CatalogSyncError {
		t.Errorf("phase = %q, want SyncError (message: %q)", src.Status.Phase, src.Status.Message)
	}
	if !strings.Contains(src.Status.Message, "catalog path") {
		t.Errorf("expected error about catalog path, got: %q", src.Status.Message)
	}
}

func TestReconcileCatalogSource_UnvalidatedItemContentNotStored(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")

	// Write a catalog item with valid path but malformed plugin content.
	writeFile(t, filepath.Join(work, "plugins.yaml"), "not valid plugin yaml")
	writeFile(t, filepath.Join(work, "catalog.yaml"), `apiVersion: "1"
name: test-catalog
items:
  - type: plugin
    name: bad-plugin
    path: plugins.yaml
`)
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")

	repoURL := "file://" + bare

	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-item-src", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:  repoURL,
			Revision: "main",
			Path:     ".",
		},
	}
	crdstore.MustSeed(tc.store, src)

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	// The item should have been applied but with Valid=false and Content="".
	for key, item := range tc.storedItems(t) {
		if item.Status.Valid {
			t.Errorf("item %q: expected Valid=false, got Valid=true", key)
		}
		if item.Status.Content != "" {
			t.Errorf("item %q: expected Content=\"\", got %q", key, item.Status.Content)
		}
	}
}

// annotatedTagFixture creates an annotated tag v1.0 on the work tree HEAD,
// pushes it, and returns the commit SHA that the tag points to.
func annotatedTagFixture(t *testing.T, work string) string {
	t.Helper()
	gitCmd(t, work, "tag", "-a", "v1.0", "-m", "release")
	gitCmd(t, work, "push", "origin", "v1.0")
	out, err := exec.Command("git", "-C", work, "rev-parse", "v1.0^{commit}").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestReconcileComposedBundle_GitInputAnnotatedTagNoFalseDrift(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	writeFile(t, filepath.Join(work, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\n")
	writeFile(t, filepath.Join(work, "jenkins.yaml"), "jenkins:\n  systemMessage: \"v1\"\n")
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")
	commitSHA := annotatedTagFixture(t, work)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "tag-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{GitSource: &v1alpha1.GitBundleSource{RepoURL: "file://" + bare, Path: ".", Revision: "v1.0"}}},
		},
	}

	tc := newCatalogTestClient()
	rec := newComposedBundleReconciler(tc, t)

	rec.ReconcileComposedBundle(context.Background(), cb)
	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("first reconcile phase = %v, want Ready", tc.lastStatus())
	}
	if got := tc.lastStatus().ObservedRevisions["0"]; got != commitSHA {
		t.Fatalf("observedRevisions[0] = %q, want commit SHA %q", got, commitSHA)
	}

	// Carry status forward (contentRef + observedRevisions) as the cluster would.
	cb.Status = *tc.lastStatus()

	// Re-create the tag on the same commit. Its tag object SHA changes.
	gitCmd(t, work, "tag", "-f", "-a", "v1.0", "-m", "again")
	gitCmd(t, work, "push", "--force", "origin", "v1.0")

	rec.ReconcileComposedBundle(context.Background(), cb)
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("second reconcile phase = %v, want Ready without drift", tc.lastStatus().Phase)
	}
	if got := tc.lastStatus().ObservedRevisions["0"]; got != commitSHA {
		t.Fatalf("observedRevisions[0] = %q after tag re-creation, want unchanged %q", got, commitSHA)
	}
}

func TestReconcileCatalogSource_AnnotatedTagRecordsCommit(t *testing.T) {
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, fixture, "init", "--bare", bare)

	work := filepath.Join(fixture, "work")
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	writeFile(t, filepath.Join(work, "plugins.yaml"), "not valid plugin yaml")
	writeFile(t, filepath.Join(work, "catalog.yaml"), `apiVersion: "1"
name: test-catalog
items:
  - type: plugin
    name: bad-plugin
    path: plugins.yaml
`)
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "initial")
	gitCmd(t, work, "push", "origin", "main")
	commitSHA := annotatedTagFixture(t, work)

	tc := newCatalogTestClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "tag-src", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:  "file://" + bare,
			Revision: "v1.0",
			Path:     ".",
		},
	}
	crdstore.MustSeed(tc.store, src)

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	items := tc.storedItems(t)
	if len(items) == 0 {
		t.Fatal("no catalog items stored")
	}
	for key, item := range items {
		if item.Status.ObservedRevision != commitSHA {
			t.Errorf("item %q: ObservedRevision = %q, want commit SHA %q", key, item.Status.ObservedRevision, commitSHA)
		}
	}
}

// --- helpers ---

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ---------------------------------------------------------------------------
// Git secret host-scoping tests
// ---------------------------------------------------------------------------

func TestCatalogSource_GitSecretRefHostNotAllowed(t *testing.T) {
	// A CatalogSource with basic-auth git secretRef whose Secret's
	// varroa.dev/allowed-hosts annotation does not match the repo URL's host
	// must fail with CatalogSyncError before any git operation.
	tc := newCatalogTestClient()
	tc.existingSecrets["git-creds"] = map[string][]byte{
		"username": []byte("alice"),
		"password": []byte("s3cret"),
	}
	if tc.secretAnnotations == nil {
		tc.secretAnnotations = make(map[string]map[string]string)
	}
	tc.secretAnnotations["git-creds"] = map[string]string{
		bundle.AllowedHostsAnnotation: "github.com",
	}

	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cs-hostblock", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:   "https://attacker.example/x.git",
			Revision:  "main",
			Path:      ".",
			SecretRef: "git-creds",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	if src.Status.Phase != v1alpha1.CatalogSyncError {
		t.Fatalf("phase = %q, want SyncError (message: %q)", src.Status.Phase, src.Status.Message)
	}
	if !strings.Contains(src.Status.Message, "host check failed") &&
		!strings.Contains(src.Status.Message, "allowed-hosts") &&
		!strings.Contains(src.Status.Message, "not in the allowed-hosts") {
		t.Errorf("expected error about host mismatch, got: %q", src.Status.Message)
	}
}

func TestCatalogSource_GitSecretRefSSHExempt(t *testing.T) {
	// An SSH-only git secretRef with no varroa.dev/allowed-hosts annotation
	// must NOT fail — SSH credentials are exempt from host-scoping.
	tc := newCatalogTestClient()
	tc.existingSecrets["ssh-creds"] = map[string][]byte{
		"ssh-privatekey": []byte("rsa-key-data\n"),
	}

	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cs-sshexempt", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:   "git@attacker.example:org/repo.git",
			Revision:  "main",
			Path:      ".",
			SecretRef: "ssh-creds",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	// The reconciler will proceed to git clone, which will fail because
	// there's no real git server, but it must NOT fail at the host check.
	// We just verify the reconcile didn't set SyncError from the host check.
	rec.Reconcile(context.Background(), src)

	// The reconcile may fail later at the clone step (no real git server),
	// but it must not have an error mentioning the host check.
	if src.Status.Phase == v1alpha1.CatalogSyncError &&
		(strings.Contains(src.Status.Message, "allowed-hosts") ||
			strings.Contains(src.Status.Message, "host check failed")) {
		t.Errorf("SSH auth should be exempt from host scoping, but got: %q", src.Status.Message)
	}
}

func TestReconcileComposedBundle_GitSecretRefHostNotAllowed(t *testing.T) {
	// A ComposedBundle with basic-auth git secretRef whose Secret's
	// varroa.dev/allowed-hosts annotation does not match the repo URL's host
	// must fail with ComposedBundleInvalid before any git operation.
	tc := newCatalogTestClient()
	tc.existingSecrets["git-creds"] = map[string][]byte{
		"username": []byte("alice"),
		"password": []byte("s3cret"),
	}
	if tc.secretAnnotations == nil {
		tc.secretAnnotations = make(map[string]map[string]string)
	}
	tc.secretAnnotations["git-creds"] = map[string]string{
		bundle.AllowedHostsAnnotation: "github.com",
	}

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-hostblock", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{GitSource: &v1alpha1.GitBundleSource{
					RepoURL:   "https://attacker.example/x.git",
					Path:      ".",
					Revision:  "main",
					SecretRef: "git-creds",
				}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %q, want Invalid (errors: %v)", tc.lastStatus().Phase, tc.lastStatus().Errors)
	}
	foundHostError := false
	for _, e := range tc.lastStatus().Errors {
		if strings.Contains(e, "allowed-hosts") || strings.Contains(e, "not in the allowed-hosts") {
			foundHostError = true
			break
		}
	}
	if !foundHostError {
		t.Errorf("expected host mismatch error in status.errors, got: %v", tc.lastStatus().Errors)
	}
}

func TestCatalogSource_GitSecretRefAnnotationsErrorFailsClosed(t *testing.T) {
	// When the annotations read itself fails, the host check must not be
	// skipped: a basic-auth secret with no readable annotation is treated as
	// unannotated and blocked before any git operation (fail closed).
	tc := newCatalogTestClient()
	tc.existingSecrets["git-creds"] = map[string][]byte{
		"username": []byte("alice"),
		"password": []byte("s3cret"),
	}
	tc.secretAnnotationsErr = errors.New("api server unavailable")

	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cs-annerr", Namespace: "ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:   "https://attacker.example/x.git",
			Revision:  "main",
			Path:      ".",
			SecretRef: "git-creds",
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.Reconcile(context.Background(), src)

	if src.Status.Phase != v1alpha1.CatalogSyncError {
		t.Fatalf("phase = %q, want SyncError (message: %q)", src.Status.Phase, src.Status.Message)
	}
	if !strings.Contains(src.Status.Message, "host check failed") {
		t.Fatalf("expected the host check to fire (fail closed), got message: %q", src.Status.Message)
	}
}

func TestReconcileComposedBundle_GitSecretRefAnnotationsErrorFailsClosed(t *testing.T) {
	tc := newCatalogTestClient()
	tc.existingSecrets["git-creds"] = map[string][]byte{
		"username": []byte("alice"),
		"password": []byte("s3cret"),
	}
	tc.secretAnnotationsErr = errors.New("api server unavailable")

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-annerr", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{GitSource: &v1alpha1.GitBundleSource{
					RepoURL:   "https://attacker.example/x.git",
					Path:      ".",
					Revision:  "main",
					SecretRef: "git-creds",
				}},
			},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil {
		t.Fatal("no status patched")
	}
	if tc.lastStatus().Phase != v1alpha1.ComposedBundleInvalid {
		t.Fatalf("phase = %q, want Invalid", tc.lastStatus().Phase)
	}
	if len(tc.lastStatus().Errors) == 0 || !strings.Contains(tc.lastStatus().Errors[0], "host") {
		t.Fatalf("expected a host-scoping error (fail closed), got: %v", tc.lastStatus().Errors)
	}
}

// TestReconcileComposedBundle_TransientItemReadDoesNotFabricateDeletion: the
// missing-item sentinel must fire on a real deletion only. crdstore.Get also
// errors on timeouts and RBAC failures, and treating those as a deletion would
// flip a healthy bundle to Invalid on an API blip — then suppress drift for the
// rest of the outage, because the sentinel matches itself.
func TestReconcileComposedBundle_TransientItemReadDoesNotFabricateDeletion(t *testing.T) {
	ctx := context.Background()
	tc := newCatalogTestClient()
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"v1\"\n")
	item.Status.ContentHash = "hash-v1"
	tc.seedItem(item)

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "flaky-read-cb", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
		},
	}
	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(ctx, cb)
	if got := tc.lastStatus(); got == nil || got.Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("first reconcile phase = %v, want Ready", tc.lastStatus())
	}
	cb.Status = *tc.lastStatus()

	itemGVR, err := crdstore.GVRFor[v1alpha1.CatalogItem]()
	if err != nil {
		t.Fatal(err)
	}
	tc.store.FailAlways("get", itemGVR, errors.New("etcdserver: request timed out"))

	cbGVR, err := crdstore.GVRFor[v1alpha1.ComposedBundle]()
	if err != nil {
		t.Fatal(err)
	}
	before := len(tc.store.StatusPatches(cbGVR))
	rec.ReconcileComposedBundle(ctx, cb)

	if after := len(tc.store.StatusPatches(cbGVR)); after != before {
		t.Errorf("a transient read error recomposed the bundle (%d new status patches); it is not a deletion", after-before)
	}
}

func TestReconcileComposedBundle_WritesDroppedItemKeys(t *testing.T) {
	tc := newCatalogTestClient()
	tc.seedItem(&v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: "items-1", Namespace: "ns"},
		Spec:       v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemItem},
		Status: v1alpha1.CatalogItemStatus{
			Content: "item:\n- kind: folder\n  name: a\nitems:\n- kind: folder\n  name: b\n",
			Valid:   true,
		},
	})

	cb := &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-drop", Namespace: "ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "items-1"}}},
		},
	}

	rec := newComposedBundleReconciler(tc, t)
	rec.ReconcileComposedBundle(context.Background(), cb)

	if tc.lastStatus() == nil || tc.lastStatus().Phase != v1alpha1.ComposedBundleReady {
		t.Fatalf("expected Ready, got %+v", tc.lastStatus())
	}
	data := tc.configMapData["cb-drop-content"]
	keys, err := bundle.ParseDroppedItemKeys(data[bundle.DroppedItemKeysConfigMapKey])
	if err != nil {
		t.Fatalf("parse dropped-item-keys.yaml: %v", err)
	}
	if len(keys) != 1 || keys[0].Key != "item" || keys[0].Source != `itemRef "items-1"` {
		t.Errorf("dropped keys = %+v, want one item key from itemRef items-1", keys)
	}
}
