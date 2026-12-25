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
	bare string
	work string
}

func newGroovySource(t *testing.T) *groovySource {
	t.Helper()
	fixture := t.TempDir()
	s := &groovySource{t: t, tc: newCatalogTestClient(), bare: filepath.Join(fixture, "bare.git"), work: filepath.Join(fixture, "work")}
	s.rec = newComposedBundleReconciler(s.tc, t)
	gitCmd(t, fixture, "init", "--bare", s.bare)
	gitCmd(t, fixture, "clone", s.bare, s.work)
	gitCmd(t, s.work, "checkout", "-b", "main")
	if err := os.Mkdir(filepath.Join(s.work, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

// sync pushes the files with a catalog.yaml whose second entry is entry, and
// returns the status of one source sync.
func (s *groovySource) sync(theme, script, entry string) v1alpha1.CatalogSourceStatus {
	s.t.Helper()
	writeFile(s.t, filepath.Join(s.work, "theme.yaml"), "jenkins:\n  systemMessage: "+theme+"\n")
	writeFile(s.t, filepath.Join(s.work, "scripts", "greet.groovy"), script)
	writeFile(s.t, filepath.Join(s.work, "catalog.yaml"),
		"items:\n  - {type: jcasc, name: theme, path: theme.yaml}\n  - "+entry+"\n")
	gitCmd(s.t, s.work, "add", ".")
	gitCmd(s.t, s.work, "commit", "-m", theme)
	gitCmd(s.t, s.work, "push", "origin", "main")
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "ns", UID: "src-uid"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "file://" + s.bare, Revision: "main"},
	}
	s.rec.Reconcile(context.Background(), src)
	return src.Status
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
// that catalog.yaml cannot declare stops the sync of the whole source. The
// message names the entry, and each item keeps the content of the last sync.
func TestReconcileCatalogSource_IndexErrorKeepsTheLastSync(t *testing.T) {
	s := newGroovySource(t)
	if st := s.sync("one", "println 1\n", greetEntry); st.Phase != v1alpha1.CatalogSyncReady {
		t.Fatalf("source = %s: %s", st.Phase, st.Message)
	}
	for _, tt := range []struct{ entry, want string }{
		{"{type: groovyscript, name: greet, path: scripts/greet.groovy}", `item "greet": unknown type "groovyscript"`},
		{"{type: groovy, name: greet, path: ../greet.groovy}", `item "greet": `},
	} {
		st := s.sync("two", "println 2\n", tt.entry)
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
}

// TestReconcileCatalogSource_InvalidGroovyItem pins that a groovy file that
// breaks a rule makes only that item invalid. No status text holds the script.
func TestReconcileCatalogSource_InvalidGroovyItem(t *testing.T) {
	s := newGroovySource(t)
	secret := "def token = 'hunter2'\n"
	for _, tt := range []struct{ theme, script, entry, want string }{
		{"big", secret + strings.Repeat("/", bundle.MaxGroovyItemBytes), greetEntry, "the limit is"},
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
