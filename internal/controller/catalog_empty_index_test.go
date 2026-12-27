package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const (
	twoItemIndex = "items:\n  - {type: jcasc, name: theme, path: shared/theme.yaml}\n  - {type: jcasc, name: other, path: shared/other.yaml}\n"

	emptyIndexText = `parse catalog index: the file "catalog.yaml" has no entry, and this source has items (2). No item changed. ` +
		"Put the entries back. To use an index with no entry, delete this source and make it again"
	twoDocumentsText    = `parse catalog index: parse catalog.yaml: line 3: the file has more than one YAML document. Keep only one document`
	misspelledIndexText = `parse catalog index: parse catalog.yaml: line 1: the key "item" is not known. Correct or remove each unknown key`
)

// checkKept checks that the sync stopped with message and kept both items.
func (s *indexSource) checkKept(st v1alpha1.CatalogSourceStatus, message string) {
	s.t.Helper()
	if st.Phase != v1alpha1.CatalogSyncError || st.Message != message {
		s.t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, message)
	}
	if n := len(s.tc.storedItems(s.t)); n != 2 {
		s.t.Errorf("stored items = %d, want 2", n)
	}
}

// TestReconcileCatalogSource_IndexThatLosesItsEntriesStopsTheSync pins that an
// index with a misspelled key, or with no entry, stops the sync of a source with
// items. Each item and its bundle stay. The entries end the error when they come
// back.
func TestReconcileCatalogSource_IndexThatLosesItsEntriesStopsTheSync(t *testing.T) {
	for name, tt := range map[string]struct {
		index, message string
		legacy         bool // the last sync wrote no condition
	}{
		"misspelled items":              {index: strings.Replace(twoItemIndex, "items:", "item:", 1), message: misspelledIndexText},
		"misspelled items, no record":   {index: strings.Replace(twoItemIndex, "items:", "item:", 1), message: misspelledIndexText, legacy: true},
		"empty list":                    {index: "items: []\n", message: emptyIndexText},
		"empty list, no record":         {index: "items: []\n", message: emptyIndexText, legacy: true},
		"key items with no value":       {index: "name: c\nitems:\n", message: emptyIndexText},
		"no key items":                  {index: "name: c\n", message: emptyIndexText},
		"file with only a comment":      {index: "# no entry\n", message: emptyIndexText},
		"file with no byte":             {index: "", message: emptyIndexText},
		"first document with no entry":  {index: "---\n---\n" + twoItemIndex, message: twoDocumentsText},
		"second document with a key":    {index: "items: [{type: jcasc, name: theme, path: shared/theme.yaml}]\n---\nitem: []\n", message: twoDocumentsText},
		"misspelled key of one entry":   {index: strings.Replace(twoItemIndex, "name: other", "nam: other", 1), message: strings.NewReplacer("line 1", "line 3", `"item"`, `"nam"`).Replace(misspelledIndexText)},
		"unknown key beside good items": {index: twoItemIndex + "itmes: []\n", message: strings.NewReplacer("line 1", "line 4", `"item"`, `"itmes"`).Replace(misspelledIndexText)},
	} {
		t.Run(name, func(t *testing.T) {
			s := newIndexSource(t)
			s.write(map[string]string{"catalog.yaml": twoItemIndex, "shared/theme.yaml": themeText("one"), "shared/other.yaml": "unclassified: {}\n"})
			first := s.commit("one", "")
			s.checkReady(first, 2)
			crdstore.MustSeed(s.tc.store, &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns", Generation: 1},
				Spec:       v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "src-shared-theme"}}}},
			})
			s.p.checkVersion(s.p.pass(), "one")
			if tt.legacy {
				s.dropCondition()
			}

			s.write(map[string]string{"catalog.yaml": tt.index, "shared/theme.yaml": themeText("two")})
			for _, message := range []string{"two", "three"} {
				s.write(map[string]string{"note.txt": message})
				st := s.commit(message, "")
				s.checkKept(st, tt.message)
				if st.ObservedRevision != first.ObservedRevision || st.ItemCount != 2 {
					t.Errorf("source = revision %s with %d items, want those of the last sync", st.ObservedRevision, st.ItemCount)
				}
				s.p.checkVersion(s.p.pass(), "one")
			}

			s.write(map[string]string{"catalog.yaml": twoItemIndex + "# back\n"})
			s.checkReady(s.commit("four", ""), 2)
			s.p.checkVersion(s.p.pass(), "two")
		})
	}
}

// TestReconcileCatalogSource_EmptyIndexWithNoItem pins that an index with no
// entry syncs when the source has no item. The items of a deleted source with the
// same name do not count, and the sync does not delete them.
func TestReconcileCatalogSource_EmptyIndexWithNoItem(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": twoItemIndex, "shared/theme.yaml": themeText("one"), "shared/other.yaml": themeText("one")})
	s.checkReady(s.commit("one", ""), 2)

	renewed := s.stored()
	renewed.UID, renewed.Status = "new-uid", v1alpha1.CatalogSourceStatus{}
	crdstore.MustSeed(s.tc.store, renewed)
	s.write(map[string]string{"catalog.yaml": "items: []\n"})
	for _, message := range []string{"two", "three"} {
		s.write(map[string]string{"note.txt": message})
		if st := s.commit(message, ""); st.Phase != v1alpha1.CatalogSyncReady || st.Message != "" || st.ItemCount != 0 {
			t.Errorf("source = %s: %q with %d items, want Ready with none", st.Phase, st.Message, st.ItemCount)
		}
		items := s.tc.storedItems(t)
		if len(items) != 2 {
			t.Errorf("stored items = %d, want the 2 of the deleted source", len(items))
		}
		for _, item := range items {
			if uid := item.OwnerReferences[0].UID; uid != "src-uid" {
				t.Errorf("owner of %s = %s, want src-uid", item.Name, uid)
			}
		}
	}
}

// TestReconcileCatalogSource_EmptyIndexMakesNoRecord pins that a source of the
// directory convention can remove an empty index file that a commit added.
func TestReconcileCatalogSource_EmptyIndexMakesNoRecord(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"jcasc/theme.yaml": themeText("one"), "jcasc/other.yaml": themeText("one")})
	s.checkReady(s.commit("one", ""), 2)
	s.write(map[string]string{"catalog.yaml": "items: []\n"})
	st := s.commit("two", "")
	s.checkKept(st, emptyIndexText)
	if len(st.Conditions) != 0 {
		t.Errorf("conditions = %+v, want none", st.Conditions)
	}
	s.remove("catalog.yaml")
	s.checkReady(s.commit("three", ""), 2)
}

// TestReconcileCatalogSource_EmptyIndexWithUnreadItemsStopsTheSync pins that the
// sync stops while the operator cannot tell whether the source has items.
func TestReconcileCatalogSource_EmptyIndexWithUnreadItemsStopsTheSync(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": twoItemIndex, "shared/theme.yaml": themeText("one"), "shared/other.yaml": themeText("one")})
	s.checkReady(s.commit("one", ""), 2)
	s.write(map[string]string{"catalog.yaml": "items: []\n"})
	s.tc.store.FailNext("list", gvrOf[v1alpha1.CatalogItem](t), errAPIFault)
	st := s.commit("two", "")
	if want := "parse catalog index: list the items of the source: "; st.Phase != v1alpha1.CatalogSyncError || !strings.HasPrefix(st.Message, want) {
		t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, want)
	}
	if n := len(s.tc.storedItems(t)); n != 2 {
		t.Errorf("stored items = %d, want 2", n)
	}
}

// catalogRegistry is a TLS registry that answers each tag with one catalog.
type catalogRegistry struct {
	t               *testing.T
	host            string
	manifest, layer []byte
}

func newCatalogRegistry(t *testing.T) *catalogRegistry {
	t.Helper()
	reg := &catalogRegistry{t: t}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := reg.manifest
		if strings.Contains(r.URL.Path, "/blobs/") {
			body = reg.layer
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", godigest.FromBytes(body).String())
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	// The registry client of the production path uses the default transport.
	base := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = base })
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	reg.host = srv.Listener.Addr().String()
	return reg
}

// push replaces the catalog of the registry.
func (r *catalogRegistry) push(files map[string]string) {
	r.t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			r.t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		r.t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		r.t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"layers": []any{map[string]any{
			"mediaType": bundle.CatalogLayerMediaType, "digest": godigest.FromBytes(buf.Bytes()), "size": buf.Len(),
		}},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.manifest, r.layer = manifest, buf.Bytes()
}

// TestReconcileCatalogSource_OCIIndexThatLosesItsEntries pins that an OCI source
// follows the same rules as a git source.
func TestReconcileCatalogSource_OCIIndexThatLosesItsEntries(t *testing.T) {
	reg := newCatalogRegistry(t)
	s := &indexSource{groovySource: &groovySource{t: t, tc: newCatalogTestClient()}}
	crdstore.MustSeed(s.tc.store, &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "ns", UID: "src-uid"},
		Spec:       v1alpha1.CatalogSourceSpec{OCIRef: reg.host + "/catalog:v1"},
	})
	s.rec = newComposedBundleReconciler(s.tc, t)
	sync := func(message, index string) v1alpha1.CatalogSourceStatus {
		t.Helper()
		reg.push(map[string]string{"catalog.yaml": index, "shared/theme.yaml": themeText(message), "shared/other.yaml": themeText(message)})
		src := s.stored()
		src.Annotations = map[string]string{syncRequestedAtAnno: message}
		s.rec.Reconcile(context.Background(), src)
		return s.stored().Status
	}
	s.checkReady(sync("one", twoItemIndex), 2)
	s.checkKept(sync("two", strings.Replace(twoItemIndex, "items:", "item:", 1)), misspelledIndexText)
	s.checkKept(sync("three", "items: []\n"), emptyIndexText)
	s.checkReady(sync("four", twoItemIndex), 2)
}
