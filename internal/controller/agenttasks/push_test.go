package agenttasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

func (r *bundleRig) push(src BundleSource, confirm func(context.Context) error) error {
	_, err := r.b.Check(context.Background(), src, func(push PushBundle) error {
		return push(context.Background(), PushTarget{Branch: testBranch, Confirm: confirm})
	})
	return err
}

func (r *bundleRig) refs() string { return r.gitIn(r.forge, "for-each-ref", "--format=%(refname)") }

func agree(context.Context) error { return nil }

func TestPushMakesOneBranch(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	head := r.gitIn(r.work, "rev-parse", "varroa-out")
	r.gitIn(r.work, "tag", "-am", "x", "v1", head)

	stop := errors.New("stop")
	if err := r.push(src, func(context.Context) error { return stop }); !errors.Is(err, stop) || r.refs() != "refs/heads/main" {
		t.Errorf("a push that confirm stopped = %v, refs %s", err, r.refs())
	}
	if err := r.push(src, agree); err != nil {
		t.Fatal(err)
	}
	if got := r.refs(); got != "refs/heads/main\nrefs/heads/"+testBranch {
		t.Errorf("refs = %s, want one new branch and no tag", got)
	}
	if got := r.gitIn(r.forge, "rev-parse", testBranch); got != head {
		t.Errorf("branch = %s, want %s", got, head)
	}
	// A repeat after a lost answer finds the branch and does not push.
	if err := r.push(src, func(context.Context) error { t.Error("a repeat pushed again"); return nil }); err != nil {
		t.Errorf("repeat = %v", err)
	}
}

func TestPushMovesNoBranch(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	r.gitIn(r.forge, "branch", testBranch, r.base)
	var refusal *Refusal
	if err := r.push(src, agree); !errors.As(err, &refusal) || refusal.Code != forgeapi.CodeBranchExists {
		t.Errorf("a branch with another head = %v, want branch_exists", err)
	}
	r.gitIn(r.forge, "branch", "-D", testBranch)

	// The branch appears between the read and the push, at an ancestor of the
	// head. A plain push would move it.
	err := r.push(src, func(context.Context) error {
		r.gitIn(r.forge, "branch", testBranch, r.base)
		return nil
	})
	if !errors.Is(err, ErrForge) {
		t.Errorf("a branch that appears = %v, want ErrForge", err)
	}
	if got := r.gitIn(r.forge, "rev-parse", testBranch); got != r.base {
		t.Errorf("the branch moved to %s", got)
	}
}

// TestPushRunsNoHook puts a hook where a template or a repository would hold it.
func TestPushRunsNoHook(t *testing.T) {
	r := newBundleRig(t)
	src := r.good()
	marker := filepath.Join(t.TempDir(), "marker")
	err := r.push(src, func(context.Context) error {
		dirs, _ := filepath.Glob(filepath.Join(r.workDir, "run-*", "repo"))
		for _, dir := range dirs {
			_ = os.Mkdir(filepath.Join(dir, "hooks"), 0o700)
			if err := os.WriteFile(filepath.Join(dir, "hooks", "pre-push"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Error("a hook ran")
	}
}
