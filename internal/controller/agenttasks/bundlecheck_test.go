package agenttasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	testRunID  = "0193e7c4-5a10-7c3e-9b1f-4d2a6c8e0f17"
	testBranch = "varroa/fix-flaky/4d2a6c8e0f17"
)

type memObjects map[string][]byte

func (m memObjects) Get(_ context.Context, name string) (io.ReadCloser, error) {
	raw, ok := m[name]
	if !ok {
		return nil, bus.ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

// bundleRig holds a local forge, a clone of it, and a checker that reads both
// through the file transport.
type bundleRig struct {
	t       *testing.T
	forge   string
	work    string
	workDir string
	base    string
	objects memObjects
	b       *Bundles
}

func (r *bundleRig) gitIn(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *bundleRig) commit(name, text, message string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.work, name), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.gitIn(r.work, "add", ".")
	r.gitIn(r.work, "commit", "-qm", message)
}

func newBundleRig(t *testing.T) *bundleRig {
	t.Helper()
	r := &bundleRig{t: t, forge: filepath.Join(t.TempDir(), "forge"), work: t.TempDir(), workDir: t.TempDir(), objects: memObjects{}}
	r.gitIn(r.work, "init", "-q", "-b", "main")
	r.commit("a.txt", "one\n", "first")
	r.commit("a.txt", "two\n", "second")
	r.base = r.gitIn(r.work, "rev-parse", "HEAD")
	r.gitIn(r.work, "clone", "-q", "--bare", r.work, r.forge)
	r.b = NewBundles(r.workDir, r.objects, 1<<20)
	r.b.git.remoteProtocol = "file"
	r.b.checkHost = func(context.Context, string) (netip.Addr, error) { return netip.MustParseAddr("192.0.2.7"), nil }
	r.b.remoteURL = func(forgeurl.RepoURL) string { return "file://" + r.forge }
	return r
}

// source stores a bundle of the revisions and returns its source.
func (r *bundleRig) source(revs ...string) BundleSource {
	r.t.Helper()
	file := filepath.Join(r.t.TempDir(), "bundle")
	r.gitIn(r.work, append([]string{"bundle", "create", "-q", file}, revs...)...)
	raw, err := os.ReadFile(file)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.store(raw)
}

func (r *bundleRig) store(raw []byte) BundleSource {
	r.objects[testRunID] = raw
	sum := sha256.Sum256(raw)
	return BundleSource{
		RunID: testRunID, SHA256: hex.EncodeToString(sum[:]), BaseCommit: r.base,
		Repo: forgeurl.RepoURL{Host: "git.example.org", Owner: "acme", Name: "app"}, Auth: Auth{Token: gitTestToken},
	}
}

// good returns the source of a bundle with two commits.
func (r *bundleRig) good() BundleSource {
	r.gitIn(r.work, "checkout", "-qB", "varroa-out", r.base)
	r.commit("b.txt", "x\ny\n", "add b")
	r.commit("a.txt", "three\n", "change a "+strings.Repeat("long ", 100))
	return r.source(r.base + "..refs/heads/varroa-out")
}

func (r *bundleRig) wantCode(name string, src BundleSource, want string) {
	r.t.Helper()
	called := false
	reply, err := r.b.Check(context.Background(), src, func(PushBundle) error { called = true; return nil })
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Code != want || reply.OK || called {
		r.t.Errorf("%s: %+v, %v, push offered %t; want the refusal %s", name, reply, err, called, want)
	}
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		r.t.Errorf("%s: %d entries stay in the work directory", name, len(left))
	}
}

func TestCheckOfAGoodBundle(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	reply, err := r.b.Check(context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reply.OK || reply.Head != r.gitIn(r.work, "rev-parse", "varroa-out") || len(reply.Commits) != 2 ||
		reply.Insertions != 3 || reply.Deletions != 1 || strings.Join(reply.Files, ",") != "a.txt,b.txt" {
		t.Errorf("reply = %+v", reply)
	}
	if c := reply.Commits; c[1].Subject != "add b" || c[0].SHA != reply.Head || len(c[0].Subject) > maxBundleSubject+4 || !strings.HasPrefix(c[0].Subject, "change a long") {
		t.Errorf("commits = %+v", c)
	}
	if refs := r.gitIn(r.forge, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Errorf("the check changed the refs of the forge: %s", refs)
	}
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		t.Errorf("%d entries stay in the work directory", len(left))
	}
}

func TestCheckRefuses(t *testing.T) {
	r := newBundleRig(t)
	good := r.good()

	wrong := good
	wrong.SHA256 = strings.Repeat("0", 64)
	r.wantCode("a wrong hash", wrong, forgeapi.CodeBundleHash)
	wrong = good
	wrong.Head = r.base
	r.wantCode("another head than the approved head", wrong, forgeapi.CodeBundleHash)
	wrong = good
	wrong.BaseCommit = "--upload-pack=x"
	r.wantCode("a base that is no commit", wrong, forgeapi.CodeInvalidRequest)

	r.gitIn(r.work, "branch", "-f", "other", "varroa-out")
	r.wantCode("two refs", r.source(r.base+"..refs/heads/varroa-out", "refs/heads/other"), forgeapi.CodeBundleRefs)
	r.gitIn(r.work, "tag", "-f", "v1", "varroa-out")
	r.wantCode("a tag", r.source(r.base+"..refs/tags/v1"), forgeapi.CodeBundleRefs)
	r.wantCode("no bundle", r.store([]byte("not a bundle")), forgeapi.CodeBundleInvalid)
	r.wantCode("too large", r.store(make([]byte, 1<<20+2)), forgeapi.CodeBundleInvalid)

	r.gitIn(r.work, "checkout", "-q", "--orphan", "orphan")
	r.commit("c.txt", "c", "orphan")
	r.wantCode("an orphan history", r.source("refs/heads/orphan"), forgeapi.CodeBundleHistory)

	// This bundle starts at the first commit, which the shallow fetch does not hold.
	r.gitIn(r.work, "checkout", "-qB", "older", r.base+"~1")
	r.commit("d.txt", "d", "from an older commit")
	r.wantCode("an older base", r.source(r.base+"~1..refs/heads/older"), forgeapi.CodeBundleInvalid)

	// The merge keeps the files of its first parent, so a diff shows none of the
	// files of the second one.
	r.gitIn(r.work, "checkout", "-qB", "ours", "varroa-out")
	r.gitIn(r.work, "merge", "-q", "-s", "ours", "--allow-unrelated-histories", "-m", "merge", "orphan")
	r.wantCode("a merged history of its own", r.source(r.base+"..refs/heads/ours"), forgeapi.CodeBundleInvalid)

	r.gitIn(r.work, "checkout", "-qB", "many", r.base)
	for i := range 101 {
		r.gitIn(r.work, "commit", "-q", "--allow-empty", "-m", fmt.Sprint(i))
	}
	r.wantCode("101 commits", r.source(r.base+"..refs/heads/many"), forgeapi.CodeBundleCommits)
	r.gitIn(r.work, "checkout", "-qB", "many", "HEAD~1")
	if reply, err := r.b.Check(context.Background(), r.source(r.base+"..refs/heads/many"), nil); err != nil || len(reply.Commits) != 100 {
		t.Errorf("100 commits = %d, %v", len(reply.Commits), err)
	}

	r.gitIn(r.work, "checkout", "-qB", "wide", r.base)
	for i := range 500 {
		if err := os.WriteFile(filepath.Join(r.work, fmt.Sprintf("f%03d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.commit("f500", "", "501 files")
	r.wantCode("501 files", r.source(r.base+"..refs/heads/wide"), forgeapi.CodeBundleFiles)
}

// TestCheckErrorsAreNoRefusals keeps a run alive when the forge or the bus fails.
func TestCheckErrorsAreNoRefusals(t *testing.T) {
	r := newBundleRig(t)
	good := r.good()
	forgeDir := r.forge
	r.forge = filepath.Join(t.TempDir(), "absent")
	if _, err := r.b.Check(context.Background(), good, nil); !errors.Is(err, ErrForge) || strings.Contains(err.Error(), gitTestToken) {
		t.Errorf("a forge that is away = %v, want ErrForge", err)
	}
	r.forge = forgeDir
	r.b.checkHost = func(context.Context, string) (netip.Addr, error) { return netip.Addr{}, errors.New("refused") }
	if _, err := r.b.Check(context.Background(), good, nil); !errors.Is(err, ErrForge) {
		t.Errorf("a refused address = %v, want ErrForge", err)
	}
	delete(r.objects, testRunID)
	if _, err := r.b.Check(context.Background(), good, nil); !errors.Is(err, bus.ErrObjectNotFound) {
		t.Errorf("an absent object = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.objects[testRunID] = nil
	var refusal *Refusal
	if _, err := r.b.Check(ctx, good, nil); err == nil || errors.As(err, &refusal) && refusal.Code != forgeapi.CodeBundleHash {
		t.Errorf("a stopped check = %v", err)
	}
}

// TestCheckRunsNoProgramOfTheBundle commits files that name programs. A checkout
// or a diff that reads them would write the marker.
func TestCheckRunsNoProgramOfTheBundle(t *testing.T) {
	r := newBundleRig(t)
	marker := filepath.Join(t.TempDir(), "marker")
	r.gitIn(r.work, "checkout", "-qB", "varroa-out", r.base)
	r.commit(".gitattributes", "* filter=evil diff=evil\n", "attributes")
	r.commit(".gitmodules", "[submodule \"x\"]\n\tpath = x\n\turl = https://git.example.org/x/y\n\tupdate = !touch "+marker+"\n", "modules")
	_, err := r.b.Check(context.Background(), r.source(r.base+"..refs/heads/varroa-out"), nil)
	t.Logf("check = %v", err)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a program of the bundle ran: %v", err)
	}
}

// TestCheckRemovesTheWorkDirectoryAfterAPanic also checks the next start.
func TestCheckRemovesTheWorkDirectoryAfterAPanic(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	func() {
		defer func() { _ = recover() }()
		_, _ = r.b.Check(context.Background(), src, func(PushBundle) error { panic("test") })
	}()
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		t.Errorf("%d entries stay after a panic", len(left))
	}
	if len(r.b.slots) != 0 {
		t.Error("the slot is not free after a panic")
	}
	if err := os.Mkdir(filepath.Join(r.workDir, "run-old"), 0o700); err != nil {
		t.Fatal(err)
	}
	NewBundles(r.workDir, r.objects, 1)
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		t.Errorf("%d entries stay after a new start", len(left))
	}
}

// TestCheckTestsTheObjects sends a tree that holds the name .git. Before version
// 2.46, git does not check the objects of a bundle on a fetch.
func TestCheckTestsTheObjects(t *testing.T) {
	r := newBundleRig(t)
	var major, minor int
	if _, err := fmt.Sscanf(r.gitIn(r.work, "version"), "git version %d.%d", &major, &minor); err != nil || major == 2 && minor < 46 {
		t.Skipf("git %d.%d does not check a bundle", major, minor)
	}
	mktree := exec.Command("git", "mktree")
	mktree.Dir = r.work
	mktree.Stdin = strings.NewReader("100644 blob " + r.gitIn(r.work, "rev-parse", "HEAD:a.txt") + "\t.git\n")
	tree, err := mktree.Output()
	if err != nil {
		t.Fatal(err)
	}
	bad := r.gitIn(r.work, "commit-tree", strings.TrimSpace(string(tree)), "-p", r.base, "-m", "bad")
	r.gitIn(r.work, "branch", "bad", bad)
	r.wantCode("a tree with .git", r.source(r.base+"..refs/heads/bad"), forgeapi.CodeBundleInvalid)
}
