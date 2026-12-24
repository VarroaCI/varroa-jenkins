package shim

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const commitScript = `echo work > work.txt && git add work.txt && git -c user.name=a -c user.email=a@example.com commit -qm work && echo later > work.txt`

// bundleServer returns a server whose task has a workspace, and its config.
func bundleServer(t *testing.T, git func(string, ...string) string, task string) (*server, Config, string) {
	t.Helper()
	forge := t.TempDir()
	git(forge, "init", "-q", "-b", "main")
	git(forge, "commit", "-q", "--allow-empty", "-m", "one")
	s := newServer(t, fmt.Sprintf(`{"workspace":{"repository":%q},%s}`, forge, task))
	cfg := s.config(t)
	cfg.BaseCommit = git(forge, "rev-parse", "HEAD")
	return s, cfg, forge
}

// TestBundleHoldsTheCommits checks that the bundle holds one ref and the
// commits above the base commit, and that it arrives before the exit code.
func TestBundleHoldsTheCommits(t *testing.T) {
	git := gitOrSkip(t)
	s, cfg, forge := bundleServer(t, git, `"pullRequest":true`)
	if code := Run(context.Background(), cfg, []string{"sh", "-c", commitScript}); code != 0 {
		t.Fatalf("exit code = %d: %s", code, s.text("stderr"))
	}
	if n := len(s.calls); n < 2 || !slices.Equal(s.calls[n-2:], []string{"PUT bundle", "POST exit"}) {
		t.Errorf("calls = %v, want the bundle directly before the exit code", s.calls)
	}
	file := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(file, []byte(s.bodies["bundle"]), 0o600); err != nil {
		t.Fatal(err)
	}
	head := git(cfg.Workspace, "rev-parse", "HEAD")
	if got := git(forge, "bundle", "list-heads", file); got != head+" refs/heads/varroa-out" {
		t.Errorf("heads = %q, want one ref at %s", got, head)
	}
	git(forge, "fetch", "-q", file, "refs/heads/varroa-out:refs/check")
	if got := git(forge, "show", "refs/check:work.txt"); got != "work" {
		t.Errorf("work.txt = %q, want the committed text", got)
	}
	if got := git(forge, "rev-list", "--count", cfg.BaseCommit+"..refs/check"); got != "1" {
		t.Errorf("%s commits, want 1", got)
	}
}

// TestNoBundle covers each run that sends none.
func TestNoBundle(t *testing.T) {
	git := gitOrSkip(t)
	for name, tc := range map[string]struct {
		task, script string
		code         int
	}{
		"no new commit":          {`"pullRequest":true`, "exit 0", 0},
		"no pull request output": {`"pullRequest":false`, commitScript, 0},
		"a failed command":       {`"pullRequest":true`, commitScript + " && exit 3", 3},
		"a probe":                {`"pullRequest":true,"probe":true`, commitScript, 0},
	} {
		s, cfg, _ := bundleServer(t, git, tc.task)
		if code := Run(context.Background(), cfg, []string{"sh", "-c", tc.script}); code != tc.code {
			t.Errorf("%s: exit code = %d", name, code)
		}
		if s.count["bundle"] != 0 || strings.Contains(s.text("stderr"), "commits") {
			t.Errorf("%s: %d bundles, stderr %q", name, s.count["bundle"], s.text("stderr"))
		}
	}
	// A fast-forward to the target head adds no commit above the target.
	s, cfg, _, _ := targetServer(t, git, true)
	ff := "git -c user.name=a -c user.email=a@example.com merge -q --ff-only varroa-target"
	if code := Run(context.Background(), cfg, []string{"sh", "-c", ff}); code != 0 {
		t.Fatalf("fast-forward: exit code = %d: %s", code, s.text("stderr"))
	}
	if s.count["bundle"] != 0 {
		t.Errorf("fast-forward: %d bundles, want none", s.count["bundle"])
	}
}

// targetServer returns a server whose workspace follows a target commit. The forge
// holds the start commit on main and the target commit on a side branch. The side
// branch stays only when held is true, so a false value leaves the target on no branch.
func targetServer(t *testing.T, git func(string, ...string) string, held bool) (*server, Config, string, string) {
	t.Helper()
	forge := t.TempDir()
	git(forge, "init", "-q", "-b", "main")
	git(forge, "config", "uploadpack.allowAnySHA1InWant", "true")
	git(forge, "commit", "-q", "--allow-empty", "-m", "one")
	base := git(forge, "rev-parse", "HEAD")
	git(forge, "checkout", "-q", "-b", "side")
	git(forge, "commit", "-q", "--allow-empty", "-m", "two")
	target := git(forge, "rev-parse", "HEAD")
	git(forge, "checkout", "-q", "main")
	if !held {
		git(forge, "branch", "-D", "side")
	}
	s := newServer(t, fmt.Sprintf(`{"workspace":{"repository":%q,"targetCommit":%q},"pullRequest":true}`, forge, target))
	cfg := s.config(t)
	cfg.BaseCommit = base
	return s, cfg, forge, target
}

// TestBundleWithTheTarget merges the target branch and commits. The bundle holds the
// two commits above both the base commit and the target, and no ref of the target.
func TestBundleWithTheTarget(t *testing.T) {
	git := gitOrSkip(t)
	s, cfg, forge, target := targetServer(t, git, true)
	script := commitScript + " && git -c user.name=a -c user.email=a@example.com merge -q --no-edit varroa-target"
	if code := Run(context.Background(), cfg, []string{"sh", "-c", script}); code != 0 {
		t.Fatalf("exit code = %d: %s", code, s.text("stderr"))
	}
	file := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(file, []byte(s.bodies["bundle"]), 0o600); err != nil {
		t.Fatal(err)
	}
	head := git(cfg.Workspace, "rev-parse", "HEAD")
	if got := git(forge, "bundle", "list-heads", file); got != head+" refs/heads/varroa-out" {
		t.Errorf("heads = %q, want only the work ref at %s", got, head)
	}
	git(forge, "fetch", "-q", file, "refs/heads/varroa-out:refs/check")
	if got := git(forge, "rev-list", "--count", "refs/check", "^"+cfg.BaseCommit, "^"+target); got != "2" {
		t.Errorf("commits above the base and the target = %s, want 2", got)
	}
}

// TestAFailedBundleKeepsTheExitCode checks the one output line of a refused
// bundle and of a git step that fails.
func TestAFailedBundleKeepsTheExitCode(t *testing.T) {
	git := gitOrSkip(t)
	for script, want := range map[string]string{
		commitScript:                  "varroa: the commits are not stored: the server answered 413\n",
		commitScript + "; rm -r .git": "varroa: the commits are not stored: git update-ref:",
	} {
		s, cfg, _ := bundleServer(t, git, `"pullRequest":true`)
		s.answer = func(route string, _ int) int {
			if route == "bundle" {
				return http.StatusRequestEntityTooLarge
			}
			return 0
		}
		if code := Run(context.Background(), cfg, []string{"sh", "-c", script}); code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
		if got := s.text("stderr"); strings.Count(got, "varroa: ") != 1 || !strings.Contains(got, want) {
			t.Errorf("stderr = %q, want one line with %q", got, want)
		}
		if s.bodies["exit"] != `{"code":0}` {
			t.Errorf("exit = %s", s.bodies["exit"])
		}
	}
}

// TestBundleRepeats sends the whole file again after a 503. A 409 counts as
// stored only when an earlier attempt got no answer.
func TestBundleRepeats(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(file, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, plainTask)
	s.answer = func(_ string, n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	rep := newReporter(s.config(t).withDefaults())
	if err := rep.bundle(context.Background(), file); err != nil || s.bodies["bundle"] != "content" || s.count["bundle"] != 2 {
		t.Errorf("bundle = %q after %d requests, %v", s.bodies["bundle"], s.count["bundle"], err)
	}

	conflict := func(string, int) int { return http.StatusConflict }
	s = newServer(t, plainTask)
	s.answer = conflict
	if err := newReporter(s.config(t).withDefaults()).bundle(context.Background(), file); err == nil || s.count["bundle"] != 1 {
		t.Errorf("a first 409 = %v after %d requests, want an error after 1", err, s.count["bundle"])
	}

	// The first connection closes with no answer, and the second one gets the 409.
	s = newServer(t, plainTask)
	s.answer = conflict
	cfg := s.config(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // The test ends here.
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
		srv := &http.Server{Handler: s.Config.Handler, ReadHeaderTimeout: time.Second}
		_ = srv.Serve(l)
	}()
	cfg.APIURL = "http://" + l.Addr().String() + "/api/v1"
	if err := newReporter(cfg.withDefaults()).bundle(context.Background(), file); err != nil || s.count["bundle"] != 1 {
		t.Errorf("a 409 after a lost answer = %v after %d requests, want success", err, s.count["bundle"])
	}
}
