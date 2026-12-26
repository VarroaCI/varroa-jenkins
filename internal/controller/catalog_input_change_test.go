package controller

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// indexEntry is the catalog.yaml of a source with one item, whose file never
// changes.
func indexEntry(itemType, version, defaultValue, description string) string {
	return "apiVersion: \"1\"\nname: c\nitems:\n  - type: " + itemType +
		"\n    name: theme\n    path: theme.yaml\n    version: \"" + version + "\"\n    description: " + description +
		"\n    variables:\n      - name: color\n        default: \"" + defaultValue + "\"\n        description: " + description + "\n"
}

// TestReconcileComposedBundle_CatalogIndexChangeComposes pins that a change of
// catalog.yaml alone composes the bundle in the next pass when the bundle uses
// the changed field, and composes nothing otherwise.
func TestReconcileComposedBundle_CatalogIndexChangeComposes(t *testing.T) {
	fixture := t.TempDir()
	bare, work := filepath.Join(fixture, "bare.git"), filepath.Join(fixture, "work")
	gitCmd(t, fixture, "init", "--bare", bare)
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	writeFile(t, filepath.Join(work, "theme.yaml"), "jenkins:\n  systemMessage: \"${color}\"\n")

	p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "src-theme"}})
	// sync pushes a catalog.yaml, syncs the source, and runs one bundle pass.
	// It returns the status and the number of content writes of the pass.
	sync := func(index string) (v1alpha1.ComposedBundleStatus, int) {
		t.Helper()
		writeFile(t, filepath.Join(work, "catalog.yaml"), index)
		gitCmd(t, work, "add", ".")
		gitCmd(t, work, "commit", "-m", "index")
		gitCmd(t, work, "push", "origin", "main")
		src := &v1alpha1.CatalogSource{
			ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: "ns", UID: "src-uid"},
			Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "file://" + bare, Revision: "main"},
		}
		crdstore.MustSeed(p.tc.store, src)
		p.rec.Reconcile(context.Background(), src)
		if src.Status.Phase != v1alpha1.CatalogSyncReady {
			t.Fatalf("source phase = %s: %s", src.Status.Phase, src.Status.Message)
		}
		before := p.writes.writes
		return p.pass(), p.writes.writes - before
	}
	color := func() string { return p.tc.configMapData["cb-content"]["variables.yaml"] }

	first, _ := sync(indexEntry("jcasc", "1", "red", "one"))
	if first.Phase != v1alpha1.ComposedBundleReady || color() != "color: red" {
		t.Fatalf("phase = %s, errors = %q, variables = %q, want Ready with red", first.Phase, first.Errors, color())
	}

	st, writes := sync(indexEntry("jcasc", "1", "blue", "one"))
	if writes != 1 || color() != "color: blue" || st.ResolvedHash == first.ResolvedHash {
		t.Errorf("writes = %d, variables = %q, hash = %q, want one compose with blue", writes, color(), st.ResolvedHash)
	}
	if st.ObservedRevisions["0"] != first.ObservedRevisions["0"] {
		t.Errorf("content hash = %q, want %q of the unchanged file", st.ObservedRevisions["0"], first.ObservedRevisions["0"])
	}
	p.checkSteady(st)

	patches := p.patches()
	if _, writes = sync(indexEntry("jcasc", "2", "blue", "two")); writes != 0 || p.patches() != patches {
		t.Errorf("a new version and description made %d content writes and %d status writes, want none", writes, p.patches()-patches)
	}

	st, writes = sync(indexEntry("rbac", "2", "blue", "two"))
	if st.Phase != v1alpha1.ComposedBundleInvalid || !strings.Contains(strings.Join(st.Errors, " "), `itemRef "src-theme" is invalid`) {
		t.Errorf("phase = %s, errors = %q, want Invalid for the named item", st.Phase, st.Errors)
	}
	if writes != 0 || st.ContentRef != "cb-content" || color() != "color: blue" {
		t.Errorf("writes = %d, contentRef = %q, variables = %q, want the last content", writes, st.ContentRef, color())
	}
	p.checkSteady(st)

	st, _ = sync(indexEntry("jcasc", "2", "green", "two"))
	if st.Phase != v1alpha1.ComposedBundleReady || color() != "color: green" {
		t.Errorf("phase = %s, errors = %q, variables = %q, want Ready with green", st.Phase, st.Errors, color())
	}
}

// TestReconcileComposedBundle_PinnedItemTakesANewDefault pins that a pin covers
// the item file alone.
func TestReconcileComposedBundle_PinnedItemTakesANewDefault(t *testing.T) {
	p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1", PinnedContentHash: "pinned"}})
	set := func(hash, color string) v1alpha1.ComposedBundleStatus {
		item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"${color}\"\n")
		item.Status.ContentHash = hash
		item.Spec.Variables = []v1alpha1.CatalogVariable{{Name: "color", Default: color}}
		p.tc.seedItem(item)
		return p.pass()
	}
	for _, tt := range []struct {
		hash, color string
		want        v1alpha1.ComposedBundlePhase
	}{
		{"pinned", "red", v1alpha1.ComposedBundleReady},
		{"pinned", "blue", v1alpha1.ComposedBundleReady},
		{"changed", "blue", v1alpha1.ComposedBundleDrifted},
	} {
		st := set(tt.hash, tt.color)
		if got := p.tc.configMapData["cb-content"]["variables.yaml"]; st.Phase != tt.want || got != "color: "+tt.color {
			t.Errorf("%s/%s: phase = %s, variables = %q, want %s", tt.hash, tt.color, st.Phase, got, tt.want)
		}
	}
}

// TestReconcile_FirstFieldsRevisionOnAManualController pins the one compose of
// a bundle whose status holds no fields revision: current content sends
// nothing and waits for nothing, and stale content waits for an approval.
func TestReconcile_FirstFieldsRevisionOnAManualController(t *testing.T) {
	for name, tt := range map[string]struct {
		newDefault string
		waits      bool
	}{
		"current content": {"approved", false},
		"stale content":   {"waiting", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeManual)
			catalog := newComposedBundleReconciler(&catalogTestClient{testClient: s.client, store: s.client.store}, t)
			writes := &contentWriteFault{ResourceClient: s.client}
			catalog.client = writes
			compose := func(message string) {
				t.Helper()
				item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"${message}\"\n")
				item.Status.ContentHash = "same-file"
				item.Spec.Variables = []v1alpha1.CatalogVariable{{Name: "message", Default: message}}
				crdstore.MustSeed(s.client.store, item)
				before := writes.writes
				catalog.ReconcileComposedBundle(context.Background(), s.bundle())
				if writes.writes != before+1 {
					t.Fatalf("content writes = %d, want one compose", writes.writes-before)
				}
			}
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) {
				cb.Spec.Inputs = []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}}
			})
			compose("approved")
			s.tick()
			before := s.get().Status
			if before.PendingRestart != nil || s.target() == "version-1" {
				t.Fatalf("pendingRestart = %+v on version %q, want the composed content in use", before.PendingRestart, s.target())
			}
			hash, sends := s.target(), s.tr.sends

			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { delete(cb.Status.ObservedRevisions, "0"+itemFieldsKeySuffix) })
			compose(tt.newDefault)
			s.tick()
			if got := s.target() != hash; got != tt.waits {
				t.Errorf("resolvedHash changed = %v, want %v", got, tt.waits)
			}
			if got := s.get().Status.PendingRestart != nil; got != tt.waits || s.tr.sends != sends {
				t.Errorf("change waits = %v, sends = %d, want %v and %d", got, s.tr.sends, tt.waits, sends)
			}
		})
	}
}

// TestReconcileComposedBundle_GitInputIsAlwaysTracked pins that a new commit
// composes the bundle for an input with no revision, and for an input whose
// first ls-remote gave no answer.
func TestReconcileComposedBundle_GitInputIsAlwaysTracked(t *testing.T) {
	for name, change := range map[string]func(*v1alpha1.ComposedBundle){
		"no revision in the spec": func(cb *v1alpha1.ComposedBundle) {
			cb.Generation = 2
			cb.Spec.Inputs[0].GitSource.Revision = ""
		},
		"no recorded revision": func(cb *v1alpha1.ComposedBundle) { cb.Status.ObservedRevisions = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p, bare := newGitBundle(t, "")
			gitCmd(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
			cb := p.get()
			change(cb)
			crdstore.MustSeed(p.tc.store, cb)
			st := p.pass()
			p.checkVersion(st, "v1")
			p.checkSteady(st)
			p.setV2()
			st = p.pass()
			p.checkVersion(st, "v2")
			p.checkSteady(st)
		})
	}
}

// TestReconcileComposedBundle_ItemErrorWinsOverADrift pins that a drifted pin
// does not make content usable that lacks an item with an error.
func TestReconcileComposedBundle_ItemErrorWinsOverADrift(t *testing.T) {
	for name, drifted := range map[string]bool{"drifted before the type change": true, "drift with the new file": false} {
		t.Run(name, func(t *testing.T) {
			p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1", PinnedContentHash: "item-v1"}})
			cb := p.get()
			cb.Spec.Inputs = append(cb.Spec.Inputs, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "other"}})
			crdstore.MustSeed(p.tc.store, cb)
			p.tc.seedItem(jcascItem("other", "unclassified: {}\n"))
			p.setItem("v1")
			p.checkVersion(p.pass(), "v1")
			usable, version := v1alpha1.ComposedBundleReady, "v1"
			if drifted {
				p.setItem("v2")
				usable, version = v1alpha1.ComposedBundleDrifted, "v2"
			}
			before := p.pass()
			if before.Phase != usable {
				t.Fatalf("phase = %s, want %s", before.Phase, usable)
			}

			item := jcascItem("jcasc-1", "")
			item.Spec.Type = v1alpha1.CatalogItemRBAC
			item.Status = v1alpha1.CatalogItemStatus{ContentHash: "item-v2", Message: "roles map is empty"}
			p.tc.seedItem(item)
			writes := p.writes.writes
			st := p.pass()
			if st.Phase != v1alpha1.ComposedBundleInvalid || !strings.Contains(strings.Join(st.Errors, " "), `itemRef "jcasc-1" is invalid`) {
				t.Errorf("phase = %s, errors = %q, want Invalid for the named item", st.Phase, st.Errors)
			}
			if !strings.Contains(strings.Join(st.Warnings, " "), "drifted items: jcasc-1") {
				t.Errorf("warnings = %q, want the drift too", st.Warnings)
			}
			if got := p.tc.configMapData["cb-content"]["jenkins.yaml"]; p.writes.writes != writes || !strings.Contains(got, version) || st.ContentRef != "cb-content" {
				t.Errorf("content = %q in %q, want the last content", got, st.ContentRef)
			}
		})
	}
}

// TestReconcileComposedBundle_InvalidKeepsTheHashOfItsContent pins that a
// refused compose changes neither the stored content nor the hash that names
// it, and that the first pass after the repair stores both.
func TestReconcileComposedBundle_InvalidKeepsTheHashOfItsContent(t *testing.T) {
	for _, tt := range []struct {
		name, pin string
		start     []string // the item versions that compose before the error
		usable    v1alpha1.ComposedBundlePhase
	}{
		{"error at the first compose", "", nil, v1alpha1.ComposedBundleReady},
		{"error after Ready", "", []string{"v1"}, v1alpha1.ComposedBundleReady},
		{"error with a drifted pin", "item-v1", []string{"v1", "v2"}, v1alpha1.ComposedBundleDrifted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1", PinnedContentHash: tt.pin}})
			var kept v1alpha1.ComposedBundleStatus
			for _, version := range tt.start {
				p.setItem(version)
				kept = p.pass()
			}
			if len(tt.start) > 0 && (kept.Phase != tt.usable || kept.ResolvedHash == "" || kept.ContentRef == "") {
				t.Fatalf("status = %+v, want %s with content", kept, tt.usable)
			}

			item := jcascItem("jcasc-1", "")
			item.Status = v1alpha1.CatalogItemStatus{ContentHash: "item-bad", Message: "jcasc content is empty"}
			p.tc.seedItem(item)
			writes := p.writes.writes
			st := p.pass()
			if st.Phase != v1alpha1.ComposedBundleInvalid || p.writes.writes != writes {
				t.Errorf("phase = %s with %d content writes, want Invalid with none", st.Phase, p.writes.writes-writes)
			}
			if st.ResolvedHash != kept.ResolvedHash || st.ContentRef != kept.ContentRef {
				t.Errorf("hash %q of %q, want %q of %q", st.ResolvedHash, st.ContentRef, kept.ResolvedHash, kept.ContentRef)
			}

			p.setItem("v3")
			st = p.pass()
			data := p.tc.configMapData["cb-content"]
			if st.Phase != tt.usable || !strings.Contains(data["jenkins.yaml"], "v3") {
				t.Errorf("phase = %s with content %q, want %s with v3", st.Phase, data["jenkins.yaml"], tt.usable)
			}
			if st.ResolvedHash == "" || st.ResolvedHash == kept.ResolvedHash || st.ResolvedHash != data[bundle.ResolvedHashConfigMapKey] {
				t.Errorf("hash = %q, want the new hash %q", st.ResolvedHash, data[bundle.ResolvedHashConfigMapKey])
			}
		})
	}
}

// TestReconcileComposedBundle_UnreadRevisionSpacesTheComposes pins the wait of a
// bundle whose git input has no recorded revision and gives none, and that the
// first revision composes at once.
func TestReconcileComposedBundle_UnreadRevisionSpacesTheComposes(t *testing.T) {
	for name, away := range map[string]string{
		"the remote does not answer":    ".",
		"the branch does not exist":     "refs/heads/main",
		"the check alone does not work": "",
	} {
		t.Run(name, func(t *testing.T) {
			p, bare := newGitBundle(t, "")
			cb := p.get()
			cb.Status.ObservedRevisions = nil
			crdstore.MustSeed(p.tc.store, cb)
			var repair func()
			if away != "" {
				path := filepath.Join(bare, away)
				renameFile(t, path, path+".away")
				repair = func() { renameFile(t, path+".away", path) }
			} else {
				// This cloner refuses the local URL, and the one of the compose reads it.
				cloner := p.rec.cloner
				p.rec.cloner = bundle.NewGitCloner()
				repair = func() { p.rec.cloner = cloner }
			}
			var passes []int
			for i := range 34 {
				before := p.patches()
				p.pass()
				if p.patches() != before {
					passes = append(passes, i)
				}
			}
			if want := []int{0, 1, 3, 7, 15, 31}; !slices.Equal(passes, want) {
				t.Errorf("composes in passes %v, want %v", passes, want)
			}
			repair()
			p.setV2()
			st := p.pass()
			p.checkVersion(st, "v2")
			p.checkSteady(st)
		})
	}
}

// TestReconcileComposedBundle_RefusedOCIReferenceStaysOutOfTheLog pins that the
// log line of the reconciler for a refused reference holds no login. The
// resolver has its own logger, which this test does not read.
func TestReconcileComposedBundle_RefusedOCIReferenceStaysOutOfTheLog(t *testing.T) {
	for _, ref := range []string{"robot:sometoken@ghcr.io/x/y:v1", "https://robot:sometoken@ghcr.io/x/y:v1", "https://sometoken@ghcr.io/x/y:v1"} {
		p := newPassBundle(t, v1alpha1.ComposedInput{OCISource: &v1alpha1.OCIBundleSource{Ref: ref}})
		var log bytes.Buffer
		p.rec.logger = slog.New(slog.NewTextHandler(&log, nil))
		p.pass()
		if got := log.String(); !strings.Contains(got, "OCI registry store failed") || strings.Contains(got, "sometoken") {
			t.Errorf("log = %q, want the failed input with no login", got)
		}
	}
}
