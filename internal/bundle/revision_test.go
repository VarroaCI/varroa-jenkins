package bundle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRevision_NamesOneRef pins the ref that each revision form names, and that
// RemoteSHA, the clone cache, and the direct clone read the same ref.
func TestRevision_NamesOneRef(t *testing.T) {
	bareURL, commit := newBareFixture(t)
	bare := strings.TrimPrefix(bareURL, "file://")
	shas := map[string]string{}
	for _, ref := range []string{
		"refs/heads/feature/main", "refs/heads/a/refs/heads/main", "refs/remotes/origin/HEAD",
		"refs/heads/release/v1", "refs/tags/release", "refs/tags/v1",
		"refs/heads/both", "refs/tags/both", "refs/pull/7/head", "refs/heads/refs/tags/gone",
	} {
		shas[ref] = commit("a.txt", ref)
		must(t, exec.Command("git", "-C", bare, "update-ref", ref, shas[ref]).Run())
	}
	shas["refs/heads/main"] = commit("a.txt", "refs/heads/main")

	ctx := context.Background()
	cloner := newLocalCloner()
	cache := newCacheForTest(t, t.TempDir(), 10, 100)
	for _, tt := range []struct{ revision, ref string }{
		{"main", "refs/heads/main"},
		{"refs/heads/main", "refs/heads/main"},
		{"", "refs/heads/main"},
		{"HEAD", "refs/heads/main"},
		{"feature/main", "refs/heads/feature/main"},
		{"release", "refs/tags/release"},
		{"release/v1", "refs/heads/release/v1"},
		{"v1", "refs/tags/v1"},
		{"both", "refs/heads/both"},
		{"refs/tags/both", "refs/tags/both"},
		{"tags/both", "refs/tags/both"},
		{"heads/both", "refs/heads/both"},
		{"pull/7/head", "refs/pull/7/head"},
		{shas["refs/tags/both"], "refs/tags/both"},
		{"refs/tags/gone", ""},
		{"head", ""},
		{"v*", ""},
		{strings.Repeat("a", 64), ""},
	} {
		t.Run(tt.revision, func(t *testing.T) {
			remote, err := cloner.RemoteSHA(ctx, bareURL, tt.revision, nil)
			if tt.ref == "" {
				var wrong wrongInputError
				if !errors.As(err, &wrong) {
					t.Fatalf("RemoteSHA = %q, %v, want an error that names a wrong revision", remote, err)
				}
				return
			}
			must(t, err)
			if remote != shas[tt.ref] {
				t.Errorf("RemoteSHA = %q, want the commit of %s", remote, tt.ref)
			}
			check := func(step, dir, sha string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s: %v", step, err)
					return
				}
				data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
				must(t, err)
				if sha != shas[tt.ref] || string(data) != tt.ref {
					t.Errorf("%s = %q with the content of %q, want %s", step, sha, data, tt.ref)
				}
			}
			dir := filepath.Join(t.TempDir(), "cached")
			sha, _, err := cache.Checkout(ctx, bareURL, tt.revision, dir, nil)
			check("Checkout", dir, sha, err)
			dir = filepath.Join(t.TempDir(), "direct")
			sha, err = cloner.Clone(ctx, bareURL, tt.revision, dir, nil)
			check("Clone", dir, sha, err)
		})
	}
}

// TestCheckout_BranchReplacedByALongerName pins that the stored ref of a deleted
// branch does not stop the fetch of a branch below its name.
func TestCheckout_BranchReplacedByALongerName(t *testing.T) {
	bareURL, commit := newBareFixture(t)
	bare := strings.TrimPrefix(bareURL, "file://")
	cache := newCacheForTest(t, t.TempDir(), 10, 100)
	checkout := func(branch string) {
		t.Helper()
		sha := commit("a.txt", branch)
		must(t, exec.Command("git", "-C", bare, "update-ref", "refs/heads/"+branch, sha).Run())
		got, _, err := cache.Checkout(context.Background(), bareURL, branch, filepath.Join(t.TempDir(), "out"), nil)
		must(t, err)
		if got != sha {
			t.Errorf("Checkout(%s) = %q, want %q", branch, got, sha)
		}
	}
	checkout("release")
	must(t, exec.Command("git", "-C", bare, "update-ref", "-d", "refs/heads/release").Run())
	checkout("release/v1")
}
