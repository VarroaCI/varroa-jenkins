package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

var errAPIFault = errors.New("etcdserver: request timed out")

const passFaultText = "a later pass tries again"

// contentWriteFault fails each write of a ConfigMap while err is set.
type contentWriteFault struct {
	ResourceClient
	err    error
	writes int
}

func (c *contentWriteFault) CreateOrUpdateConfigMap(ctx context.Context, name, namespace string, data map[string]string, owners ...metav1.OwnerReference) error {
	c.writes++
	if c.err != nil {
		return c.err
	}
	return c.ResourceClient.CreateOrUpdateConfigMap(ctx, name, namespace, data, owners...)
}

// passBundle drives catalog passes over the stored bundle "cb", whose version 1
// is Ready.
type passBundle struct {
	t      *testing.T
	tc     *catalogTestClient
	rec    *CatalogReconciler
	writes *contentWriteFault
	setV2  func()
}

func gvrOf[T any](t *testing.T) schema.GroupVersionResource {
	t.Helper()
	gvr, err := crdstore.GVRFor[T]()
	if err != nil {
		t.Fatal(err)
	}
	return gvr
}

func newPassBundle(t *testing.T, input v1alpha1.ComposedInput) *passBundle {
	t.Helper()
	tc := newCatalogTestClient()
	p := &passBundle{t: t, tc: tc, rec: newComposedBundleReconciler(tc, t), writes: &contentWriteFault{ResourceClient: tc}}
	p.rec.client = p.writes
	crdstore.MustSeed(tc.store, &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns", Generation: 1},
		Spec:       v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{input}},
	})
	return p
}

// newItemBundle has one catalog item input.
func newItemBundle(t *testing.T) *passBundle {
	t.Helper()
	p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}})
	p.setItem("v1")
	p.setV2 = func() { p.setItem("v2") }
	p.checkVersion(p.pass(), "v1")
	return p
}

// newGitBundle has one git input. secret names its credential, or is empty.
func newGitBundle(t *testing.T, secret string) (p *passBundle, bare string) {
	t.Helper()
	fixture := t.TempDir()
	bare, work := filepath.Join(fixture, "bare.git"), filepath.Join(fixture, "work")
	gitCmd(t, fixture, "init", "--bare", bare)
	gitCmd(t, fixture, "clone", bare, work)
	gitCmd(t, work, "checkout", "-b", "main")
	push := func(version string) {
		writeFile(t, filepath.Join(work, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\n")
		writeFile(t, filepath.Join(work, "jenkins.yaml"), "jenkins:\n  systemMessage: \""+version+"\"\n")
		gitCmd(t, work, "add", ".")
		gitCmd(t, work, "commit", "-m", version)
		gitCmd(t, work, "push", "origin", "main")
	}
	push("v1")
	p = newPassBundle(t, v1alpha1.ComposedInput{GitSource: &v1alpha1.GitBundleSource{
		RepoURL: "file://" + bare, Path: ".", Revision: "main", SecretRef: secret,
	}})
	if secret != "" {
		p.tc.existingSecrets[secret] = map[string][]byte{"ssh-privatekey": []byte("key")}
	}
	p.setV2 = func() { push("v2") }
	p.checkVersion(p.pass(), "v1")
	return p, bare
}

// failGitFetch takes the tree object of main away, so the remote names the commit
// and cannot send it. The returned function puts the object back.
func failGitFetch(t *testing.T, bare string) (repair func()) {
	t.Helper()
	out, err := exec.Command("git", "-C", bare, "rev-parse", "main^{tree}").Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	tree := filepath.Join(bare, "objects", sha[:2], sha[2:])
	renameFile(t, tree, tree+".away")
	return func() { renameFile(t, tree+".away", tree) }
}

func (p *passBundle) setItem(version string) {
	item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \""+version+"\"\n")
	item.Status.ContentHash = "item-" + version
	p.tc.seedItem(item)
}

// failComposeRead fails the item read of the compose alone, in the next pass.
// The input summary and the drift check read the item first.
func (p *passBundle) failComposeRead() {
	p.t.Helper()
	gvr, reads := gvrOf[v1alpha1.CatalogItem](p.t), 0
	p.tc.store.SetAfterGet(gvr, func(string, string) {
		if reads++; reads == 2 {
			p.tc.store.SetAfterGet(gvr, nil)
			p.tc.store.FailNext("get", gvr, errAPIFault)
		}
	})
}

// patches returns the number of status writes so far.
func (p *passBundle) patches() int {
	return len(p.tc.store.StatusPatches(gvrOf[v1alpha1.ComposedBundle](p.t)))
}

func (p *passBundle) get() *v1alpha1.ComposedBundle {
	p.t.Helper()
	cb, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), p.tc.store, "cb", "ns")
	if err != nil {
		p.t.Fatalf("get bundle: %v", err)
	}
	return cb
}

// pass runs one catalog pass and returns the stored status after it.
func (p *passBundle) pass() v1alpha1.ComposedBundleStatus {
	p.t.Helper()
	p.rec.ReconcileComposedBundle(context.Background(), p.get())
	return p.get().Status
}

// checkVersion checks a usable bundle whose content and status hold version.
func (p *passBundle) checkVersion(st v1alpha1.ComposedBundleStatus, version string) {
	p.t.Helper()
	data := p.tc.configMapData["cb-content"]
	if st.Phase != v1alpha1.ComposedBundleReady || len(st.Errors) != 0 {
		p.t.Fatalf("phase = %s, errors = %q, want Ready with no error", st.Phase, st.Errors)
	}
	if !strings.Contains(data["jenkins.yaml"], version) || data[bundle.ResolvedHashConfigMapKey] != st.ResolvedHash {
		p.t.Fatalf("content = %q under status hash %q, want %s with its hash", data, st.ResolvedHash, version)
	}
}

// checkSteady checks that the bundle names no fault and that one more pass
// writes nothing.
func (p *passBundle) checkSteady(st v1alpha1.ComposedBundleStatus) {
	p.t.Helper()
	if len(st.Warnings) != 0 || strings.Contains(st.Message, passFaultText) {
		p.t.Errorf("warnings = %q, message = %q, want none", st.Warnings, st.Message)
	}
	before := p.patches()
	p.pass()
	if after := p.patches(); after != before {
		p.t.Errorf("a steady pass wrote the status %d times", after-before)
	}
}

// TestReconcileComposedBundle_FailedPassIsTriedAgain pins that one failed read
// or write in a pass keeps the last good version usable, names the fault, and
// leaves the new version for the next pass.
func TestReconcileComposedBundle_FailedPassIsTriedAgain(t *testing.T) {
	for name, start := range map[string]func(*testing.T) (p *passBundle, fail, repair func()){
		"item read": func(t *testing.T) (*passBundle, func(), func()) {
			p := newItemBundle(t)
			return p, p.failComposeRead, func() {}
		},
		"content write": func(t *testing.T) (*passBundle, func(), func()) {
			p := newItemBundle(t)
			return p, func() { p.writes.err = errAPIFault }, func() { p.writes.err = nil }
		},
		"git secret read": func(t *testing.T) (*passBundle, func(), func()) {
			p, _ := newGitBundle(t, "git-key")
			return p, func() { p.tc.getSecretErrs = map[string]error{"git-key": errAPIFault} },
				func() { p.tc.getSecretErrs = nil }
		},
		"git fetch": func(t *testing.T) (*passBundle, func(), func()) {
			p, bare := newGitBundle(t, "")
			var repair func()
			return p, func() { repair = failGitFetch(t, bare) }, func() { repair() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, fail, repair := start(t)
			before := p.get().Status
			p.setV2()
			fail()
			for range 2 {
				st := p.pass()
				p.checkVersion(st, "v1")
				if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], passFaultText) || !strings.Contains(st.Message, passFaultText) {
					t.Errorf("warnings = %q, message = %q, want one entry that names the fault", st.Warnings, st.Message)
				}
				if st.ResolvedHash != before.ResolvedHash || st.ObservedRevisions["0"] != before.ObservedRevisions["0"] {
					t.Errorf("hash = %q, revisions = %v, want those of the last complete pass", st.ResolvedHash, st.ObservedRevisions)
				}
				if name == "item read" {
					break // The fault holds for one read only.
				}
			}
			repair()
			p.pass() // A second fault of the compose makes one pass wait.
			st := p.pass()
			p.checkVersion(st, "v2")
			p.checkSteady(st)
		})
	}
}

// TestReconcileComposedBundle_MergeErrorAfterFaultIsNoVerdict pins that a merge
// error over incomplete inputs does not make the bundle Invalid. Only the git
// input makes "jenkins" a map, which the pod template needs.
func TestReconcileComposedBundle_MergeErrorAfterFaultIsNoVerdict(t *testing.T) {
	p, bare := newGitBundle(t, "")
	p.tc.seedItem(jcascItem("base", "jenkins: none\n"))
	pod := jcascItem("pod", "- name: maven\n")
	pod.Spec.Type = v1alpha1.CatalogItemPodTemplate
	p.tc.seedItem(pod)
	cb := p.get()
	cb.Generation = 2
	cb.Spec.JcascMergeStrategy = "override"
	cb.Spec.Inputs = []v1alpha1.ComposedInput{
		{ItemRef: &v1alpha1.ComposedItemRef{Name: "base"}},
		{ItemRef: &v1alpha1.ComposedItemRef{Name: "pod"}},
		cb.Spec.Inputs[0],
	}
	crdstore.MustSeed(p.tc.store, cb)
	before := p.pass()
	p.checkVersion(before, "v1")

	p.setV2()
	repair := failGitFetch(t, bare)
	st := p.pass()
	p.checkVersion(st, "v1")
	if len(st.Warnings) != 1 || !strings.HasPrefix(st.Warnings[0], passFaultWarningPrefix) || strings.Contains(st.Warnings[0], "compose error") {
		t.Errorf("warnings = %q, want the fault alone", st.Warnings)
	}
	if st.ObservedRevisions["2"] != before.ObservedRevisions["2"] {
		t.Errorf("revisions = %v, want %v", st.ObservedRevisions, before.ObservedRevisions)
	}
	repair()
	st = p.pass()
	p.checkVersion(st, "v2")
	p.checkSteady(st)
}

// TestReconcileComposedBundle_LastingFaultSpacesTheComposes pins the wait
// between two composes under a lasting fault, and that a new change or a good
// compose ends it.
func TestReconcileComposedBundle_LastingFaultSpacesTheComposes(t *testing.T) {
	p := newItemBundle(t)
	composed := func() bool {
		before := p.writes.writes
		p.pass()
		return p.writes.writes != before
	}
	p.setV2()
	p.writes.err = errAPIFault
	var passes []int
	for i := range 48 {
		if composed() {
			passes = append(passes, i)
		}
	}
	if want := []int{0, 1, 3, 7, 15, 31, 47}; !slices.Equal(passes, want) {
		t.Errorf("composes in passes %v, want %v", passes, want)
	}
	if st := p.get().Status; len(st.Warnings) != 1 {
		t.Errorf("warnings = %q during the wait, want the fault", st.Warnings)
	}
	p.setItem("v3")
	for i, want := range []bool{true, true, false} {
		if got := composed(); got != want {
			t.Errorf("pass %d after a new change: composed = %v, want %v", i, got, want)
		}
	}
	p.writes.err = nil
	st := p.pass()
	p.checkVersion(st, "v3")
	p.checkSteady(st)
	delete(p.tc.configMapData, "cb-content")
	if !composed() {
		t.Error("a wait stayed after a good compose")
	}
	p.setV2()
	p.writes.err = errAPIFault
	composed()
	composed()
	p.setItem("v3")
	if composed() {
		t.Error("a steady pass composed the bundle")
	}
	p.setV2()
	if !composed() {
		t.Error("a wait stayed after a steady pass")
	}
}

func renameFile(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileComposedBundle_FaultAfterFailedStatusWrite pins that a failed
// read after a failed status write does not leave the bundle Invalid.
func TestReconcileComposedBundle_FaultAfterFailedStatusWrite(t *testing.T) {
	p := newItemBundle(t)
	p.setV2()
	p.tc.store.FailNext("patchstatus", gvrOf[v1alpha1.ComposedBundle](t), errAPIFault)
	p.pass()
	p.failComposeRead()
	if st := p.pass(); st.Phase != v1alpha1.ComposedBundleReady {
		t.Errorf("phase = %s, errors = %q after the failed read, want Ready", st.Phase, st.Errors)
	}
	st := p.pass()
	p.checkVersion(st, "v2")
	p.checkSteady(st)
}

// TestReconcileComposedBundle_FailedPassKeepsTheSpecEditOpen pins that a failed
// pass does not mark a spec edit as observed.
func TestReconcileComposedBundle_FailedPassKeepsTheSpecEditOpen(t *testing.T) {
	p := newItemBundle(t)
	cb := p.get()
	cb.Generation = 2
	cb.Spec.Variables = map[string]string{"edited": "yes"}
	crdstore.MustSeed(p.tc.store, cb)
	p.failComposeRead()
	if st := p.pass(); st.ObservedGeneration != 1 {
		t.Errorf("observedGeneration = %d after a failed pass, want 1", st.ObservedGeneration)
	}
	if st := p.pass(); st.ObservedGeneration != 2 || !strings.Contains(p.tc.configMapData["cb-content"]["variables.yaml"], "edited") {
		t.Errorf("observedGeneration = %d, variables = %q, want the edit", st.ObservedGeneration, p.tc.configMapData["cb-content"]["variables.yaml"])
	}
}

// TestReconcileComposedBundle_FaultWarningClearsWithItsCause pins that the
// warning goes when the input is at its recorded revision again, and not in a
// pass that could not read the input.
func TestReconcileComposedBundle_FaultWarningClearsWithItsCause(t *testing.T) {
	p := newItemBundle(t)
	p.setV2()
	p.failComposeRead()
	p.pass()
	items := gvrOf[v1alpha1.CatalogItem](t)
	p.tc.store.FailAlways("get", items, errAPIFault)
	if st := p.pass(); len(st.Warnings) != 1 {
		t.Errorf("warnings = %q while the input is unread, want the fault", st.Warnings)
	}
	p.tc.store.FailAlways("get", items, nil)
	p.setItem("v1")
	st := p.pass()
	p.checkVersion(st, "v1")
	p.checkSteady(st)
}

// TestReconcileComposedBundle_FaultKeepsAnInvalidBundle pins that a failed pass
// keeps the verdict of an Invalid bundle, and that a missing item composes no
// second time.
func TestReconcileComposedBundle_FaultKeepsAnInvalidBundle(t *testing.T) {
	p := newItemBundle(t)
	if err := crdstore.Delete[v1alpha1.CatalogItem](context.Background(), p.tc.store, "jcasc-1", "ns"); err != nil {
		t.Fatal(err)
	}
	st := p.pass()
	if st.Phase != v1alpha1.ComposedBundleInvalid || !strings.Contains(strings.Join(st.Errors, " "), "missing items: jcasc-1") {
		t.Fatalf("phase = %s, errors = %q, want Invalid for the missing item", st.Phase, st.Errors)
	}
	p.checkSteady(st)
	p.setV2()
	p.failComposeRead()
	st = p.pass()
	if st.Phase != v1alpha1.ComposedBundleInvalid || len(st.Errors) != 1 || len(st.Warnings) != 1 {
		t.Errorf("phase = %s, errors = %q, warnings = %q, want the last verdict and the fault", st.Phase, st.Errors, st.Warnings)
	}
	p.checkVersion(p.pass(), "v2")
}

// TestReconcileComposedBundle_RepairedCredentialComposes pins that a wrong
// Secret makes the bundle Invalid, and that its repair alone ends that.
func TestReconcileComposedBundle_RepairedCredentialComposes(t *testing.T) {
	p, _ := newGitBundle(t, "git-key")
	key := p.tc.existingSecrets["git-key"]
	delete(p.tc.existingSecrets, "git-key")
	st := p.pass()
	if st.Phase != v1alpha1.ComposedBundleInvalid || st.ContentRef != "cb-content" || len(st.Errors) != 1 {
		t.Fatalf("phase = %s, contentRef = %q, errors = %q, want Invalid with the last content", st.Phase, st.ContentRef, st.Errors)
	}
	p.tc.existingSecrets["git-key"] = key
	st = p.pass()
	p.checkVersion(st, "v1")
	p.checkSteady(st)
}

// TestReconcileComposedBundle_UnreadAllowedHostsKeepsTheVersion pins that a
// failed read of the allowed hosts ends the pass with no verdict.
func TestReconcileComposedBundle_UnreadAllowedHostsKeepsTheVersion(t *testing.T) {
	p, _ := newGitBundle(t, "git-key")
	p.setV2()
	p.tc.existingSecrets["git-key"] = map[string][]byte{"username": []byte("alice"), "password": []byte("s3cret")}
	p.tc.secretAnnotationsErr = errAPIFault
	st := p.pass()
	p.checkVersion(st, "v1")
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "allowed hosts") || strings.Contains(st.Warnings[0], "s3cret") {
		t.Errorf("warnings = %q, want the failed read", st.Warnings)
	}
}
