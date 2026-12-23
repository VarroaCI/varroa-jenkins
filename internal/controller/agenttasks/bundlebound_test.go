package agenttasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// tree makes a tree with n entries that all name one object.
func (r *bundleRig) tree(n int, mode, kind, object string) string {
	r.t.Helper()
	var in strings.Builder
	for i := range n {
		fmt.Fprintf(&in, "%s %s %s\tn%07d\n", mode, kind, object, i)
	}
	cmd := exec.Command("git", "mktree")
	cmd.Dir, cmd.Stdin = r.work, strings.NewReader(in.String())
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// treeBundle returns the source of a bundle with one commit of the tree.
func (r *bundleRig) treeBundle(tree string) BundleSource {
	r.t.Helper()
	head := r.gitIn(r.work, "commit-tree", tree, "-p", r.base, "-m", "tree")
	r.gitIn(r.work, "branch", "-f", "tree", head)
	return r.source(r.base + "..refs/heads/tree")
}

// nested returns a tree of 2,000,000 paths in four objects.
func (r *bundleRig) nested() string {
	t := r.tree(100, "100644", "blob", r.gitIn(r.work, "rev-parse", "HEAD:a.txt"))
	t = r.tree(100, "040000", "tree", t)
	return r.tree(200, "040000", "tree", t)
}

func noise(n int) string {
	raw := make([]byte, n)
	src := rand.New(rand.NewPCG(1, 2))
	for i := range raw {
		raw[i] = byte(src.Uint32())
	}
	return string(raw)
}

// TestCheckRefusesATreeOfManyPaths sends 2,000,000 paths in a small bundle. The
// count of the names refuses it before a diff holds them.
func TestCheckRefusesATreeOfManyPaths(t *testing.T) {
	r := newBundleRig(t)
	src := r.treeBundle(r.nested())
	if n := len(r.objects[testRunID]); n > 4<<10 {
		t.Fatalf("the bundle holds %d bytes", n)
	}
	r.wantCode("2,000,000 new paths", src, forgeapi.CodeBundleFiles)
}

// TestCheckRefusesACommandAtTheMemoryBound deletes the 2,000,000 paths of the base,
// so the count passes and the diff reaches the bound.
func TestCheckRefusesACommandAtTheMemoryBound(t *testing.T) {
	r := newBundleRig(t)
	r.base = r.gitIn(r.work, "commit-tree", r.nested(), "-m", "base")
	r.gitIn(r.work, "push", "-q", r.forge, r.base+":refs/heads/nested")
	r.wantCode("2,000,000 deleted paths", r.treeBundle(r.gitIn(r.work, "rev-parse", "HEAD^{tree}")), forgeapi.CodeBundleInvalid)
	_, err := r.b.git.Run(context.Background(), r.work, nil, "", netip.Addr{}, "diff", "--shortstat", r.base, "HEAD")
	if !errors.Is(err, errGitBound) {
		t.Errorf("a diff of 2,000,000 paths = %v, want errGitBound", err)
	}
}

func TestCheckRefusesAFileAboveTheBound(t *testing.T) {
	r := newBundleRig(t)
	r.gitIn(r.work, "checkout", "-qB", "varroa-out", r.base)
	r.commit("big.bin", noise(300<<10), "big")
	src := r.source(r.base + "..refs/heads/varroa-out")
	r.b.git.maxBundleFile = 100 << 10
	r.wantCode("a bundle that fills the disk", src, forgeapi.CodeBundleInvalid)

	r.b.git.maxBundleFile = 0
	r.gitIn(r.work, "push", "-q", r.forge, "varroa-out:refs/heads/big")
	r.base = r.gitIn(r.work, "rev-parse", "HEAD")
	r.commit("a.txt", "three\n", "small")
	src = r.source(r.base + "..refs/heads/varroa-out")
	r.b.git.maxRepoFile = 100 << 10
	r.wantCode("a large repository", src, forgeapi.CodeRepositoryTooLarge)
	r.b.git.maxRepoFile = 0
	if _, err := r.b.Check(context.Background(), src, nil); err != nil {
		t.Errorf("the same bundle with the default bound = %v", err)
	}
}

// TestCheckTimeIsFinal separates the time of the local commands from the time of
// the caller.
func TestCheckTimeIsFinal(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	r.b.localTime = time.Nanosecond
	r.wantCode("a slow bundle", src, forgeapi.CodeBundleInvalid)
	r.b.localTime = localTime
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	var refusal *Refusal
	if _, err := r.b.Check(ctx, src, nil); err == nil || errors.As(err, &refusal) {
		t.Errorf("a caller with no time = %v, want an error that is no refusal", err)
	}
}

// TestRunNamesTheFault has a git that ends as the arguments say.
func TestRunNamesTheFault(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor last; do :; done\neval \"$last\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for script, want := range map[string]error{
		"echo 'fatal: write error: No space left on device' >&2; exit 128":        errGitHost,
		"echo 'fatal: cannot fork() for x: Cannot allocate memory' >&2; exit 128": errGitHost,
		"echo 'fatal: Out of memory, calloc failed' >&2; exit 128":                errGitBound,
		"echo 'fatal: write error: File too large' >&2; exit 128":                 errGitBound,
		"kill -SEGV $$": errGitBound,
		"kill -KILL $$": nil,
		"exit 127":      nil,
		"kill -ABRT $$": nil,
		"echo \"error: unknown capability 'no space left on device'\" >&2; exit 1":       nil,
		"echo \"error: unknown capability 'x: No space left on device'\" >&2; exit 1":    nil,
		"echo 'error: unrecognized header: x: No space left on device (27)' >&2; exit 1": nil,
		"echo \"error: unknown capability 'x: Out of memory'\" >&2; exit 1":              nil,
		"echo 'fatal: remote error: x: No space left on device' >&2; exit 128":           nil,
		"echo 'fatal: mmap failed: Cannot allocate memory' >&2; exit 128":                errGitBound,
		"echo 'fatal: attempting to allocate 9 over limit 8' >&2; exit 128":              errGitBound,
		"echo 'error: inflate: out of memory (no message)' >&2; exit 128":                errGitBound,
		"echo 'remote: disk quota exceeded, out of memory' >&2; exit 1":                  nil,
		"echo 'fatal: bad object' >&2; exit 128":                                         nil,
	} {
		_, err := (Git{}).Run(context.Background(), t.TempDir(), nil, "", netip.Addr{}, script)
		if err == nil || errors.Is(err, errGitHost) != (want == errGitHost) || errors.Is(err, errGitBound) != (want == errGitBound) {
			t.Errorf("%s: %v, want %v", script, err, want)
		}
		wantRefusal := want != errGitHost && script != "kill -KILL $$" && script != "exit 127"
		var refusal *Refusal
		if got := errors.As(refused(err, "x", "y"), &refusal); got != wantRefusal {
			t.Errorf("%s: refused = %t", script, got)
		}
	}
}

// TestCheckRefusesTextThatImitatesAFault sends headers that git prints in its error.
func TestCheckRefusesTextThatImitatesAFault(t *testing.T) {
	r := newBundleRig(t)
	for _, header := range []string{
		"# v3 git bundle\n@no space left on device\n\n",
		"# v3 git bundle\n@x: No space left on device\n\n",
		"# v2 git bundle\nzz: No space left on device\n\n",
	} {
		r.wantCode(header, r.store([]byte(header)), forgeapi.CodeBundleInvalid)
	}
}

// TestCheckBoundsTheSubjects uses characters with no width, which pass the column
// limit of git.
func TestCheckBoundsTheSubjects(t *testing.T) {
	r := newBundleRig(t)
	tree := r.gitIn(r.work, "rev-parse", "HEAD^{tree}")
	bundle := func(chars int) BundleSource {
		file := filepath.Join(t.TempDir(), "message")
		if err := os.WriteFile(file, []byte("a"+strings.Repeat("\u200b", chars)), 0o600); err != nil {
			t.Fatal(err)
		}
		r.gitIn(r.work, "branch", "-f", "long", r.gitIn(r.work, "commit-tree", tree, "-p", r.base, "-F", file))
		return r.source(r.base + "..refs/heads/long")
	}
	r.wantCode("a subject of 6 MB", bundle(2_000_000), forgeapi.CodeBundleInvalid)
	reply, err := r.b.Check(context.Background(), bundle(100_000), nil)
	if err != nil || len(reply.Commits) != 1 {
		t.Fatalf("a subject of 300 KB = %d commits, %v", len(reply.Commits), err)
	}
	if s := reply.Commits[0].Subject; len(s) > maxSubjectBytes || len(s) < maxSubjectBytes-3 || !utf8.ValidString(s) {
		t.Errorf("the subject has %d bytes, valid %t", len(s), utf8.ValidString(s))
	}
}

// TestLargestReplyFitsTheBus builds the reply at each limit, with characters that
// JSON writes in 6 bytes.
func TestLargestReplyFitsTheBus(t *testing.T) {
	r := newBundleRig(t)
	r.gitIn(r.work, "checkout", "-qB", "names", r.base)
	for i := range 250 {
		if err := os.WriteFile(filepath.Join(r.work, fmt.Sprintf("%s%03d", strings.Repeat("<", 200), i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.commit("a.txt", "three\n", "names")
	r.wantCode("names of 300 KB in JSON", r.source(r.base+"..refs/heads/names"), forgeapi.CodeBundleFiles)

	reply := forgeapi.BundleCheckReply{
		Status: forgeapi.Status{OK: true}, Head: strings.Repeat("a", 64), Insertions: math.MaxInt, Deletions: math.MaxInt,
		Files: []string{strings.Repeat("a", maxBundleNames-4)},
	}
	for range maxBundleCommits {
		subject := cleanSubject(strings.Repeat("\x01", 2*maxSubjectBytes))
		reply.Commits = append(reply.Commits, forgeapi.BundleCommit{SHA: reply.Head, Subject: subject})
	}
	raw, err := json.Marshal(reply)
	t.Logf("the largest reply has %d bytes", len(raw))
	if err != nil || len(raw) > 1<<20-64<<10 {
		t.Errorf("the largest reply has %d bytes, %v", len(raw), err)
	}
}
