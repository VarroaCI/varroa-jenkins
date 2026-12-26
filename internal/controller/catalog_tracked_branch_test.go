package controller

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func newLocalCloneCache(t *testing.T) *bundle.CloneCache {
	t.Helper()
	cache, err := bundle.NewCloneCache(noop.NewMeterProvider(), t.TempDir(), 10, 100, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	cache.AllowLocalTransportForTest()
	return cache
}

// TestReconcileComposedBundle_FollowsTheTrackedBranch pins that a push to the
// tracked branch composes the bundle while another branch ends with its name.
func TestReconcileComposedBundle_FollowsTheTrackedBranch(t *testing.T) {
	for name, cached := range map[string]bool{"clone cache": true, "direct clone": false} {
		t.Run(name, func(t *testing.T) {
			p, bare := newGitBundle(t, "")
			if cached {
				p.rec.resolver.UseCloneCache(newLocalCloneCache(t))
			}
			gitCmd(t, bare, "branch", "feature/main", "main")
			// The compose of generation 2 puts the commit of both branches in the cache.
			cb := p.get()
			cb.Generation = 2
			crdstore.MustSeed(p.tc.store, cb)
			p.checkSteady(p.pass())
			p.setV2()
			st := p.pass()
			p.checkVersion(st, "v2")
			p.checkSteady(st)
		})
	}
}

// TestReconcileCatalogSource_FollowsTheTrackedBranch pins that a sync reads the
// tracked branch while the cache holds the commit of a branch that ends with
// its name.
func TestReconcileCatalogSource_FollowsTheTrackedBranch(t *testing.T) {
	fixture := t.TempDir()
	bare, work := filepath.Join(fixture, "bare.git"), filepath.Join(fixture, "work")
	gitCmd(t, fixture, "init", "--bare", bare)
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	writeFile(t, filepath.Join(work, "catalog.yaml"), "apiVersion: \"1\"\nname: c\nitems:\n  - type: jcasc\n    name: theme\n    path: theme.yaml\n")

	tc := newCatalogTestClient()
	rec := newComposedBundleReconciler(tc, t)
	rec.cloneCache = newLocalCloneCache(t)
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "ns"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "file://" + bare, Revision: "main"},
	}
	crdstore.MustSeed(tc.store, src)
	sync := func(version string) {
		t.Helper()
		writeFile(t, filepath.Join(work, "theme.yaml"), "jenkins:\n  systemMessage: \""+version+"\"\n")
		gitCmd(t, work, "add", ".")
		gitCmd(t, work, "commit", "-m", version)
		gitCmd(t, work, "push", "origin", "main")
		src.Status.LastSyncTime = nil // The sync is due.
		rec.Reconcile(context.Background(), src)
		items := tc.storedItems(t)
		if len(items) != 1 {
			t.Fatalf("stored items = %d, want 1", len(items))
		}
		for _, item := range items {
			if !strings.Contains(item.Status.Content, version) {
				t.Errorf("content = %q after the push of %s", item.Status.Content, version)
			}
		}
	}
	sync("v1")
	gitCmd(t, bare, "branch", "feature/main", "main")
	sync("v2")
}
