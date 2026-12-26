package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// groovySource is a git catalog with a JCasC item and a groovy item.
type groovySource struct {
	t    *testing.T
	tc   *catalogTestClient
	rec  *CatalogReconciler
	src  *v1alpha1.CatalogSource
	work string
}

func newGroovySource(t *testing.T) *groovySource {
	t.Helper()
	fixture := t.TempDir()
	bare := filepath.Join(fixture, "bare.git")
	s := &groovySource{t: t, tc: newCatalogTestClient(), work: filepath.Join(fixture, "work")}
	s.src = &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "ns", UID: "src-uid"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "file://" + bare, Revision: "main"},
	}
	crdstore.MustSeed(s.tc.store, s.src)
	s.rec = newComposedBundleReconciler(s.tc, t)
	gitCmd(t, fixture, "init", "--bare", bare)
	gitCmd(t, fixture, "clone", bare, s.work)
	gitCmd(t, s.work, "checkout", "-b", "main")
	if err := os.Mkdir(filepath.Join(s.work, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

// sync pushes the files with a catalog.yaml whose second entry is entry, and
// returns the status of one source sync. Each call keeps the earlier status, as
// the stored source does, and asks for a sync.
func (s *groovySource) sync(theme, script, entry string) v1alpha1.CatalogSourceStatus {
	s.t.Helper()
	writeFile(s.t, filepath.Join(s.work, "theme.yaml"), "jenkins:\n  systemMessage: "+theme+"\n")
	writeFile(s.t, filepath.Join(s.work, "scripts", "greet.groovy"), script)
	writeFile(s.t, filepath.Join(s.work, "catalog.yaml"),
		"items:\n  - {type: jcasc, name: theme, path: theme.yaml}\n  - "+entry+"\n")
	return s.push(theme + entry)
}

// push commits the work tree and returns the status of one source sync. Each
// call needs another message.
func (s *groovySource) push(message string) v1alpha1.CatalogSourceStatus {
	s.t.Helper()
	gitCmd(s.t, s.work, "add", ".")
	gitCmd(s.t, s.work, "commit", "-m", message)
	gitCmd(s.t, s.work, "push", "origin", "main")
	s.src.Annotations = map[string]string{syncRequestedAtAnno: message}
	s.rec.Reconcile(context.Background(), s.src)
	return s.src.Status
}

func (s *groovySource) item(name string) *v1alpha1.CatalogItem {
	s.t.Helper()
	item, err := crdstore.Get[v1alpha1.CatalogItem](context.Background(), s.tc.store, name, "ns")
	if err != nil {
		s.t.Fatalf("get item %s: %v", name, err)
	}
	return item
}

const greetEntry = "{type: groovy, name: greet, path: scripts/greet.groovy, version: \"1\"}"

// TestReconcileCatalogSource_GroovyItem pins that a groovy item syncs with the
// exact text of its file.
func TestReconcileCatalogSource_GroovyItem(t *testing.T) {
	s := newGroovySource(t)
	script := "def who = 'x'\nprintln \"hello ${who}\"\n"
	if st := s.sync("one", script, greetEntry); st.Phase != v1alpha1.CatalogSyncReady || st.ItemCount != 2 || st.Message != "" {
		t.Fatalf("source = %s with %d items: %q, want Ready with 2", st.Phase, st.ItemCount, st.Message)
	}
	item := s.item("src-scripts-greet.groovy")
	if item.Spec.Type != v1alpha1.CatalogItemGroovy || !item.Status.Valid || item.Status.Content != script {
		t.Errorf("item = %s, valid %v, content %q", item.Spec.Type, item.Status.Valid, item.Status.Content)
	}
}

// TestReconcileCatalogSource_IndexErrorKeepsTheLastSync pins that one entry
// that catalog.yaml cannot declare, or whose file is not readable, stops the sync
// of the whole source. The message names the entry, each item keeps the content of
// the last sync, and a bundle of an item stays Ready. A correct commit clears the
// error.
func TestReconcileCatalogSource_IndexErrorKeepsTheLastSync(t *testing.T) {
	s := newGroovySource(t)
	if st := s.sync("one", "println 1\n", greetEntry); st.Phase != v1alpha1.CatalogSyncReady {
		t.Fatalf("source = %s: %s", st.Phase, st.Message)
	}
	good := s.src.Status
	crdstore.MustSeed(s.tc.store, &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns", Generation: 1},
		Spec:       v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "src-theme"}}}},
	})
	p := &passBundle{t: t, tc: s.tc, rec: s.rec}
	p.checkVersion(p.pass(), "one")
	for _, tt := range []struct{ entry, want string }{
		{"{type: groovyscript, name: greet, path: scripts/greet.groovy}", `item "greet": unknown type "groovyscript"`},
		{"{type: groovy, name: greet, path: ../greet.groovy}", `item "greet": `},
		{"{type: groovy, name: greet, path: scripts/gone.groovy}", `item "greet": path "scripts/gone.groovy": no such file or directory`},
		{"{type: groovy, name: greet, path: scripts}", `item "greet": path "scripts": is a directory`},
	} {
		st := s.sync("two", "println 2\n", tt.entry)
		if st.ObservedRevision != good.ObservedRevision || st.ItemCount != good.ItemCount {
			t.Errorf("source = revision %s with %d items, want those of the last sync", st.ObservedRevision, st.ItemCount)
		}
		p.checkVersion(p.pass(), "one")
		if st.Phase != v1alpha1.CatalogSyncError || !strings.Contains(st.Message, tt.want) {
			t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, tt.want)
		}
		if c := s.item("src-theme").Status.Content; !strings.Contains(c, "one") {
			t.Errorf("theme = %q, want the last synced content", c)
		}
		if c := s.item("src-scripts-greet.groovy").Status.Content; c != "println 1\n" {
			t.Errorf("script = %q, want the last synced content", c)
		}
	}
	if st := s.sync("three", "println 3\n", greetEntry); st.Phase != v1alpha1.CatalogSyncReady || st.Message != "" {
		t.Errorf("source = %s: %q, want Ready with no message", st.Phase, st.Message)
	}
	if c := s.item("src-scripts-greet.groovy").Status.Content; c != "println 3\n" {
		t.Errorf("script = %q, want the new content", c)
	}
	p.checkVersion(p.pass(), "three")
}

// TestReconcileCatalogSource_DirectoryFaultKeepsTheLastSync pins that a broken
// link at a name that the sync reads stops the sync and deletes no item. The
// message holds no work directory of the operator.
func TestReconcileCatalogSource_DirectoryFaultKeepsTheLastSync(t *testing.T) {
	link := func(s *groovySource, target, name string) {
		if err := os.Symlink(target, filepath.Join(s.work, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name, want string
		edit       func(s *groovySource)
	}{
		{"broken directory link", "directory jcasc is a link with no target", func(s *groovySource) {
			renameFile(t, filepath.Join(s.work, "shared"), filepath.Join(s.work, "moved"))
		}},
		{"self-loop directory link", "read directory items: too many levels of symbolic links", func(s *groovySource) {
			link(s, "items", "items")
		}},
		{"broken index link", "catalog.yaml is a link with no target", func(s *groovySource) {
			link(s, "gone.yaml", "catalog.yaml")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newGroovySource(t)
			if err := os.Mkdir(filepath.Join(s.work, "shared"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(s.work, "shared", "base.yaml"), "jenkins:\n  systemMessage: one\n")
			link(s, "shared", "jcasc")
			if st := s.push("one"); st.Phase != v1alpha1.CatalogSyncReady || st.ItemCount != 1 {
				t.Fatalf("source = %s with %d items: %q, want Ready with 1", st.Phase, st.ItemCount, st.Message)
			}
			tt.edit(s)
			st := s.push("two")
			if want := "parse catalog index: " + tt.want; st.Phase != v1alpha1.CatalogSyncError || st.Message != want {
				t.Errorf("source = %s: %q, want Error with %q", st.Phase, st.Message, want)
			}
			if c := s.item("src-jcasc-base").Status.Content; !strings.Contains(c, "one") {
				t.Errorf("item = %q, want the last synced content", c)
			}
		})
	}
}

// TestReconcileCatalogSource_InvalidGroovyItem pins that a groovy file that
// breaks a rule makes only that item invalid. No status text holds the script.
func TestReconcileCatalogSource_InvalidGroovyItem(t *testing.T) {
	s := newGroovySource(t)
	secret := "def token = 'hunter2'\n"
	for _, tt := range []struct{ theme, script, entry, want string }{
		{"big", secret + strings.Repeat("/", bundle.MaxGroovyItemBytes), greetEntry, "the limit is"},
		{"huge", secret + strings.Repeat("/", 2<<20), greetEntry, "the limit is 49149"},
		{"long", secret + strings.Repeat("#", 2<<20), "{type: jcasc, name: greet, path: scripts/greet.groovy}", "bytes; the limit is 1572864"},
		{"vars", secret, strings.TrimSuffix(greetEntry, "}") + ", variables: [{name: who}]}", "variables"},
	} {
		st := s.sync(tt.theme, tt.script, tt.entry)
		if st.Phase != v1alpha1.CatalogSyncReady || strings.Contains(st.Message, "hunter2") {
			t.Errorf("source = %s: %q, want Ready", st.Phase, st.Message)
		}
		item := s.item("src-scripts-greet.groovy")
		if item.Status.Valid || item.Status.Content != "" || !strings.Contains(item.Status.Message, tt.want) || strings.Contains(item.Status.Message, "hunter2") {
			t.Errorf("item valid = %v, message = %q, want an invalid item with %q", item.Status.Valid, item.Status.Message, tt.want)
		}
		if c := s.item("src-theme").Status.Content; !strings.Contains(c, tt.theme) {
			t.Errorf("theme = %q, want the new content", c)
		}
	}
}
