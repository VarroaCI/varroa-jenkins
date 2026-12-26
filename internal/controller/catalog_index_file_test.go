package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const missingIndexText = " is absent, and an earlier sync used an index file. No item changed. " +
	"Put the file back or correct the source location. " +
	"To use the directory convention, delete this source and make it again"

// indexSource is a stored git source. Each sync starts from the stored source,
// as a new leader does.
type indexSource struct {
	*groovySource
	p *passBundle
}

func newIndexSource(t *testing.T) *indexSource {
	t.Helper()
	s := &indexSource{groovySource: newGroovySource(t)}
	s.p = &passBundle{t: t, tc: s.tc, rec: s.rec}
	return s
}

// write puts files in the work tree.
func (s *indexSource) write(files map[string]string) {
	s.t.Helper()
	for name, content := range files {
		file := filepath.Join(s.work, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			s.t.Fatal(err)
		}
		writeFile(s.t, file, content)
	}
}

func (s *indexSource) remove(name string) {
	s.t.Helper()
	if err := os.Remove(filepath.Join(s.work, name)); err != nil {
		s.t.Fatal(err)
	}
}

// commit pushes the work tree and returns the stored status after one sync at
// specPath.
func (s *indexSource) commit(message, specPath string) v1alpha1.CatalogSourceStatus {
	s.t.Helper()
	s.src = s.stored()
	s.src.Spec.Path = specPath
	s.push(message)
	return s.stored().Status
}

func (s *indexSource) stored() *v1alpha1.CatalogSource {
	s.t.Helper()
	src, err := crdstore.Get[v1alpha1.CatalogSource](context.Background(), s.tc.store, "src", "ns")
	if err != nil {
		s.t.Fatal(err)
	}
	return src
}

// dropCondition makes the stored source look like one of an operator that did
// not write the condition IndexFile.
func (s *indexSource) dropCondition() {
	s.t.Helper()
	src := s.stored()
	src.Status.Conditions = nil
	crdstore.MustSeed(s.tc.store, src)
}

func (s *indexSource) checkReady(st v1alpha1.CatalogSourceStatus, items int) {
	s.t.Helper()
	if st.Phase != v1alpha1.CatalogSyncReady || st.Message != "" || st.ItemCount != items || len(s.tc.storedItems(s.t)) != items {
		s.t.Fatalf("source = %s: %q with %d items, %d stored; want Ready with %d",
			st.Phase, st.Message, st.ItemCount, len(s.tc.storedItems(s.t)), items)
	}
}

func (s *indexSource) checkStopped(st v1alpha1.CatalogSourceStatus, file string, items int) {
	s.t.Helper()
	if want := `parse catalog index: the file "` + file + `"` + missingIndexText; st.Phase != v1alpha1.CatalogSyncError || st.Message != want {
		s.t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, want)
	}
	c := findTemplateCatalogCondition(st.Conditions, indexFileCondition)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != indexFileReasonMissing {
		s.t.Errorf("condition = %+v, want False with %s", c, indexFileReasonMissing)
	}
	if n := len(s.tc.storedItems(s.t)); n != items {
		s.t.Errorf("stored items = %d, want %d", n, items)
	}
}

func themeText(version string) string { return "jenkins:\n  systemMessage: " + version + "\n" }

// TestReconcileCatalogSource_MissingIndexFileStopsTheSync pins that a source
// that synced with catalog.yaml stops when the file is gone. Each item and its
// bundle stay, also when the convention finds other items. The file ends the
// error when it comes back.
func TestReconcileCatalogSource_MissingIndexFileStopsTheSync(t *testing.T) {
	const (
		// custom has a path that the directory convention cannot give.
		custom = "items:\n  - {type: jcasc, name: theme, path: shared/theme.yaml}\n"
		// plain is equal to the result of the directory convention.
		plain = "items:\n  - {type: jcasc, name: theme, path: jcasc/theme.yaml}\n"
	)
	for _, tt := range []struct {
		name, index, itemPath string
		legacy                bool // the last sync wrote no condition
		specPath, wantFile    string
		edit                  func(s *indexSource)
	}{
		{name: "removed", index: custom, itemPath: "shared/theme.yaml", wantFile: "catalog.yaml",
			edit: func(s *indexSource) { s.remove("catalog.yaml") }},
		{name: "renamed", index: custom, itemPath: "shared/theme.yaml", wantFile: "catalog.yaml",
			edit: func(s *indexSource) {
				renameFile(s.t, filepath.Join(s.work, "catalog.yaml"), filepath.Join(s.work, "catalog.yml"))
			}},
		{name: "spec.path without an index", index: plain, itemPath: "jcasc/theme.yaml",
			specPath: "./other", wantFile: "other/catalog.yaml", edit: func(*indexSource) {}},
		{name: "removed before the first sync after an upgrade", index: custom, itemPath: "shared/theme.yaml", legacy: true,
			wantFile: "catalog.yaml", edit: func(s *indexSource) { s.remove("catalog.yaml") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newIndexSource(t)
			s.write(map[string]string{"catalog.yaml": tt.index, tt.itemPath: themeText("one")})
			first := s.commit("one", "")
			s.checkReady(first, 1)
			itemName := deterministicName("src", tt.itemPath)
			crdstore.MustSeed(s.tc.store, &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns", Generation: 1},
				Spec:       v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: itemName}}}},
			})
			s.p.checkVersion(s.p.pass(), "one")
			if tt.legacy {
				s.dropCondition()
			}

			index := filepath.Join(s.work, "catalog.yaml")
			s.write(map[string]string{tt.itemPath: themeText("two"), "jcasc/extra.yaml": themeText("extra"), "other/note.txt": "x"})
			tt.edit(s)
			for _, message := range []string{"two", "three"} {
				s.write(map[string]string{"note.txt": message})
				st := s.commit(message, tt.specPath)
				s.checkStopped(st, tt.wantFile, 1)
				if st.ObservedRevision != first.ObservedRevision || st.ItemCount != 1 {
					t.Errorf("source = revision %s with %d items, want those of the last sync", st.ObservedRevision, st.ItemCount)
				}
				if c := s.item(itemName).Status.Content; !strings.Contains(c, "one") {
					t.Errorf("item = %q, want the last synced content", c)
				}
				s.p.checkVersion(s.p.pass(), "one")
			}

			writeFile(t, index, tt.index+"# back\n")
			st := s.commit("four", "")
			s.checkReady(st, 1)
			if c := findTemplateCatalogCondition(st.Conditions, indexFileCondition); c == nil || c.Status != metav1.ConditionTrue {
				t.Errorf("condition = %+v, want True", c)
			}
			s.p.checkVersion(s.p.pass(), "two")
		})
	}
}

// TestReconcileCatalogSource_EmptyIndexFileIsRecorded pins that the record does
// not need an item: an index with no entry counts as an index file.
func TestReconcileCatalogSource_EmptyIndexFileIsRecorded(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": "items: []\n", "jcasc/theme.yaml": themeText("one")})
	s.checkReady(s.commit("one", ""), 0)
	s.remove("catalog.yaml")
	s.checkStopped(s.commit("two", ""), "catalog.yaml", 0)
}

// TestReconcileCatalogSource_DirectoryConventionNeedsNoIndexFile pins that a
// source that never had catalog.yaml syncs and prunes by the directory
// convention, also with items of an operator that wrote no condition.
func TestReconcileCatalogSource_DirectoryConventionNeedsNoIndexFile(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"jcasc/theme.yaml": themeText("one"), "plugins/base.yml": "plugins:\n  - artifactId: git\n"})
	st := s.commit("one", "")
	s.checkReady(st, 2)
	if len(st.Conditions) != 0 {
		t.Errorf("conditions = %+v, want none", st.Conditions)
	}
	s.remove("plugins/base.yml")
	s.checkReady(s.commit("two", ""), 1)
	s.write(map[string]string{"catalog.yaml": "items:\n  - {type: jcasc, name: theme, path: jcasc/theme.yaml}\n"})
	s.checkReady(s.commit("three", ""), 1)
	s.remove("catalog.yaml")
	s.checkStopped(s.commit("four", ""), "catalog.yaml", 1)
}

// TestReconcileCatalogSource_UnreadItemsStopTheSync pins that a source with no
// condition does not prune while the operator cannot read its items.
func TestReconcileCatalogSource_UnreadItemsStopTheSync(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": "items:\n  - {type: jcasc, name: theme, path: shared/theme.yaml}\n", "shared/theme.yaml": themeText("one")})
	s.checkReady(s.commit("one", ""), 1)
	s.dropCondition()
	s.remove("catalog.yaml")
	s.tc.store.FailNext("list", gvrOf[v1alpha1.CatalogItem](t), errAPIFault)
	st := s.commit("two", "")
	if want := "parse catalog index: list the items of the source: "; st.Phase != v1alpha1.CatalogSyncError || !strings.HasPrefix(st.Message, want) {
		t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, want)
	}
	if n := len(s.tc.storedItems(t)); n != 1 {
		t.Errorf("stored items = %d, want 1", n)
	}
	s.write(map[string]string{"note.txt": "x"})
	s.checkStopped(s.commit("three", ""), "catalog.yaml", 1)
}

// TestReconcileCatalogSource_FaultyIndexFileIsNotMissing pins that a file that
// comes back with a fault ends the condition of the absent file, and that a
// faulty file makes no first record.
func TestReconcileCatalogSource_FaultyIndexFileIsNotMissing(t *testing.T) {
	s := newIndexSource(t)
	faulty := map[string]string{"catalog.yaml": "items: [\n", "shared/theme.yaml": themeText("one")}
	s.write(faulty)
	if st := s.commit("one", ""); st.Phase != v1alpha1.CatalogSyncError || len(st.Conditions) != 0 {
		t.Fatalf("source = %s with conditions %+v, want Error with none", st.Phase, st.Conditions)
	}
	s.write(map[string]string{"catalog.yaml": "items:\n  - {type: jcasc, name: theme, path: shared/theme.yaml}\n"})
	s.checkReady(s.commit("two", ""), 1)
	s.remove("catalog.yaml")
	s.checkStopped(s.commit("three", ""), "catalog.yaml", 1)
	s.write(faulty)
	st := s.commit("four", "")
	if want := "parse catalog index: parse catalog.yaml: "; st.Phase != v1alpha1.CatalogSyncError || !strings.HasPrefix(st.Message, want) {
		t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, want)
	}
	if c := findTemplateCatalogCondition(st.Conditions, indexFileCondition); c == nil || c.Status != metav1.ConditionTrue || c.Reason != indexFileReasonFound {
		t.Errorf("condition = %+v, want True with %s", c, indexFileReasonFound)
	}
}

// TestReconcileCatalogSource_ScanFaultKeepsTheIndexMessage pins that a fault in
// a convention directory does not hide the absent index file.
func TestReconcileCatalogSource_ScanFaultKeepsTheIndexMessage(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": "items:\n  - {type: jcasc, name: theme, path: jcasc/theme.yaml}\n", "jcasc/theme.yaml": themeText("one")})
	if err := os.Symlink("gone.yaml", filepath.Join(s.work, "jcasc", "unused.yaml")); err != nil {
		t.Fatal(err)
	}
	s.checkReady(s.commit("one", ""), 1)
	s.remove("catalog.yaml")
	s.checkStopped(s.commit("two", ""), "catalog.yaml", 1)
}

// TestReconcileCatalogSource_FailedRecordWritesNoItem pins that no item exists
// before the record of the index file does.
func TestReconcileCatalogSource_FailedRecordWritesNoItem(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": "items:\n  - {type: jcasc, name: theme, path: jcasc/theme.yaml}\n", "jcasc/theme.yaml": themeText("one")})
	s.tc.store.FailAlways("patchstatus", gvrOf[v1alpha1.CatalogSource](t), errAPIFault)
	s.commit("one", "")
	if n := len(s.tc.storedItems(t)); n != 0 {
		t.Fatalf("stored items = %d, want none", n)
	}
	s.tc.store.FailAlways("patchstatus", gvrOf[v1alpha1.CatalogSource](t), nil)
	s.write(map[string]string{"note.txt": "x"})
	s.checkReady(s.commit("two", ""), 1)
}

// TestReconcileCatalogSource_OldSyncOfAnAbsentSourceWritesNothing pins that a
// sync of a deleted source sends no status write, which a new source could get.
func TestReconcileCatalogSource_OldSyncOfAnAbsentSourceWritesNothing(t *testing.T) {
	s := newIndexSource(t)
	s.write(map[string]string{"catalog.yaml": "items: []\n"})
	s.checkReady(s.commit("one", ""), 0)
	gvr := gvrOf[v1alpha1.CatalogSource](t)
	if err := crdstore.Delete[v1alpha1.CatalogSource](context.Background(), s.tc.store, "src", "ns"); err != nil {
		t.Fatal(err)
	}
	before := len(s.tc.store.StatusPatches(gvr))
	s.remove("catalog.yaml")
	s.write(map[string]string{"note.txt": "x"})
	s.push("two")
	if after := len(s.tc.store.StatusPatches(gvr)); after != before {
		t.Errorf("status writes = %d, want none", after-before)
	}
}

// TestReconcileCatalogSource_OldSyncLeavesTheNewSourceAlone pins that a sync of
// a deleted source writes no status to a new source with its name. The new
// source then uses the directory convention.
func TestReconcileCatalogSource_OldSyncLeavesTheNewSourceAlone(t *testing.T) {
	const index = "items:\n  - {type: jcasc, name: theme, path: jcasc/theme.yaml}\n"
	for name, indexGone := range map[string]bool{"index gone": true, "index present": false} {
		t.Run(name, func(t *testing.T) {
			s := newIndexSource(t)
			s.write(map[string]string{"catalog.yaml": index, "jcasc/theme.yaml": themeText("one")})
			s.checkReady(s.commit("one", ""), 1)

			old, renewed := s.stored(), s.stored()
			renewed.UID, renewed.Status = "new-uid", v1alpha1.CatalogSourceStatus{}
			crdstore.MustSeed(s.tc.store, renewed)
			if err := crdstore.Delete[v1alpha1.CatalogItem](context.Background(), s.tc.store, "src-jcasc-theme", "ns"); err != nil {
				t.Fatal(err)
			}
			if indexGone {
				s.remove("catalog.yaml")
			}
			s.write(map[string]string{"note.txt": "old"})
			s.src = old
			s.push("old")
			if st := s.stored().Status; st.Phase != "" || len(st.Conditions) != 0 {
				t.Fatalf("new source = %s with conditions %+v, want an empty status", st.Phase, st.Conditions)
			}
			if !indexGone {
				return
			}
			s.write(map[string]string{"note.txt": "new"})
			s.checkReady(s.commit("new", ""), 1)
		})
	}
}
