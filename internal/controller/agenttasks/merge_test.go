package agenttasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// followRig has a branch "topic" with the pull request and a newer "main".
type followRig struct {
	*bundleRig
	start, target string
	pull          forge.PullInfo
	pullErr       error
}

func newFollowRig(t *testing.T, topic, main func(r *bundleRig)) *followRig {
	r := &followRig{bundleRig: newBundleRig(t)}
	r.gitIn(r.forge, "config", "uploadpack.allowFilter", "true")
	r.gitIn(r.work, "remote", "add", "forge", r.forge)
	r.gitIn(r.work, "checkout", "-qb", "topic")
	topic(r.bundleRig)
	r.start = r.gitIn(r.work, "rev-parse", "HEAD")
	r.gitIn(r.work, "checkout", "-q", "main")
	main(r.bundleRig)
	r.target = r.gitIn(r.work, "rev-parse", "HEAD")
	r.gitIn(r.work, "push", "-q", "forge", "main", "topic:"+testBranch)
	r.pull = forge.PullInfo{State: forge.PullOpen, HeadRef: testBranch, BaseRef: "main", HeadSHA: r.start}
	r.gitIn(r.work, "checkout", "-qB", "varroa-out", r.start)
	return r
}

func (r *followRig) to() PushTarget {
	return PushTarget{
		Branch: testBranch, From: r.start, Base: "main", Confirm: agree,
		Pull: func(context.Context) (forge.PullInfo, error) { return r.pull, r.pullErr },
	}
}

func (r *followRig) update(to PushTarget) (string, string, error) {
	return r.b.Update(context.Background(), UpdateSource{
		Repo: r.store(nil).Repo, Auth: Auth{Token: gitTestToken}, Start: r.start, Target: r.target,
		Task: "fix", RunID: testRunID, StartedAt: time.Unix(1700000000, 0), To: to,
	})
}

func (r *followRig) bundle() BundleSource {
	src := r.source("refs/heads/varroa-out", "^"+r.start, "^"+r.target)
	src.BaseCommit, src.Target = r.start, r.target
	return src
}

func (r *followRig) at() string { return r.forgeRef(testBranch) }

// forgeRef returns the commit of a branch of the forge, or an empty string when the branch is absent.
func (r *followRig) forgeRef(branch string) string {
	out, err := exec.Command("git", "-C", r.forge, "rev-parse", "-q", "--verify", "refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// tryIn runs one git command in dir and returns its error. A conflict is an error here.
func (r *followRig) tryIn(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	return cmd.Run()
}

// mergeOurs merges the target head into the checked out branch, keeps the own side of
// each file in ours, and commits the merge.
func (r *followRig) mergeOurs(ours ...string) {
	r.t.Helper()
	_ = r.tryIn(r.work, "merge", "--no-commit", "--no-ff", r.target)
	if len(ours) > 0 {
		r.gitIn(r.work, append([]string{"checkout", "--ours", "--"}, ours...)...)
	}
	r.gitIn(r.work, "add", ".")
	r.gitIn(r.work, "commit", "-qm", "merge the target")
}

// mergeOf runs the merge of Update on the two heads and returns what git decided.
func (r *followRig) mergeOf(t *testing.T, start, target string) merged {
	t.Helper()
	ctx := context.Background()
	c, release, err := r.b.open(ctx, r.store(nil).Repo, Auth{Token: gitTestToken})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := r.b.reach(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := c.makeRepo(ctx, repoDir); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchCommits(ctx, start, target); err != nil {
		t.Fatal(err)
	}
	m, err := c.merge(ctx, start, target)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// checkPush runs Check on the bundle of the follow-up and pushes with to.
func (r *followRig) checkPush(to PushTarget) error {
	_, err := r.b.Check(context.Background(), r.bundle(), func(push PushBundle) error {
		return push(context.Background(), to)
	})
	return err
}

func file(name, text string) func(*bundleRig) {
	return func(r *bundleRig) { r.commit(name, text, "change "+name) }
}

// seq runs each step in order.
func seq(steps ...func(*bundleRig)) func(*bundleRig) {
	return func(r *bundleRig) {
		for _, s := range steps {
			s(r)
		}
	}
}

// sharedThen puts the files into a commit on "pre" that both sides merge. The topic
// side and the main side then share each file in their history.
func sharedThen(files [][2]string) (topic, main func(*bundleRig)) {
	topic = func(r *bundleRig) {
		r.gitIn(r.work, "checkout", "-q", "-b", "pre", r.base)
		for _, f := range files {
			r.commit(f[0], f[1], "pre "+f[0])
		}
		r.gitIn(r.work, "checkout", "-q", "topic")
		r.gitIn(r.work, "merge", "-q", "--no-edit", "pre")
	}
	main = func(r *bundleRig) { r.gitIn(r.work, "merge", "-q", "--no-edit", "pre") }
	return topic, main
}

// The criss-cross history: start and target share two merge bases, A0 and B0.
var crissTopic = seq(
	file("a0.txt", "a0\n"),
	func(r *bundleRig) {
		r.gitIn(r.work, "branch", "a0tmp")
		r.gitIn(r.work, "checkout", "-q", "-b", "b0", r.base)
		r.commit("b0.txt", "b0\n", "b0")
		r.gitIn(r.work, "checkout", "-q", "topic")
		r.gitIn(r.work, "merge", "-q", "--no-edit", "b0")
	},
	file("a2.txt", "a2\n"),
)
var crissMain = seq(
	func(r *bundleRig) { r.gitIn(r.work, "merge", "-q", "--ff-only", "b0") },
	func(r *bundleRig) { r.gitIn(r.work, "merge", "-q", "--no-edit", "a0tmp") },
	file("b2.txt", "b2\n"),
)

// TestMergeResults merges the target head into the start head and checks the result
// and each file in conflict.
func TestMergeResults(t *testing.T) {
	type mergeCase struct {
		name        string
		topic, main func(*bundleRig)
		result      string
		conflicts   []string
		// lock marks a case that also checks that a conflict pushes nothing.
		lock bool
	}
	// Two files that the forge history shares, then changed on each side.
	conflictTopic, conflictMain := sharedThen([][2]string{
		{".gitattributes", "*.lock -merge\n"}, {"deps.lock", "base\n"}, {"bin.dat", "\x00base"},
		{"gone.txt", "base\n"}, {"odd\nname\"q.txt", "base\n"},
	})
	cases := []mergeCase{
		{name: "a clean merge", topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"), result: forgeapi.MergeClean},
		{name: "a text conflict", topic: file("a.txt", "topic\n"), main: file("a.txt", "main\n"), result: forgeapi.MergeConflict, conflicts: []string{"a.txt"}},
		{name: "up to date", topic: file("t.txt", "t\n"), main: func(*bundleRig) {}, result: forgeapi.MergeUpToDate},
		{name: "two merge bases", topic: crissTopic, main: crissMain, result: forgeapi.MergeConflict},
		{name: "no merge base", topic: func(r *bundleRig) {
			r.gitIn(r.work, "checkout", "-q", "--orphan", "other")
			r.gitIn(r.work, "rm", "-rfq", ".")
			r.commit("orphan.txt", "o\n", "orphan")
			r.gitIn(r.work, "branch", "-f", "topic", "other")
		}, main: func(*bundleRig) {}, result: forgeapi.MergeConflict},
		{name: "a revert of a merged change is kept", topic: seq(
			func(r *bundleRig) {
				r.gitIn(r.work, "checkout", "-q", "-b", "pre", r.base)
				r.commit("m.txt", "m\n", "pre m")
				r.gitIn(r.work, "checkout", "-q", "topic")
				r.gitIn(r.work, "merge", "-q", "--no-edit", "pre")
				r.gitIn(r.work, "rm", "-q", "m.txt")
				r.gitIn(r.work, "commit", "-qm", "revert m")
			}), main: seq(
			func(r *bundleRig) { r.gitIn(r.work, "merge", "-q", "--ff-only", "pre") },
			file("m2.txt", "m2\n"),
		), result: forgeapi.MergeClean},
		{name: "a rename on one side and a change on the other", topic: func(r *bundleRig) {
			r.gitIn(r.work, "mv", "a.txt", "renamed.txt")
			r.gitIn(r.work, "commit", "-qm", "rename")
		}, main: file("a.txt", "changed\n"), result: forgeapi.MergeClean},
		{name: "a -merge lock file with a line on each side", topic: seq(
			file(".gitattributes", "*.lock -merge\n"), file("deps.lock", "topic\n")),
			main: file("deps.lock", "main\n"), result: forgeapi.MergeConflict, conflicts: []string{"deps.lock"}, lock: true},
		{name: "merge=union", topic: seq(file(".gitattributes", "*.txt merge=union\n"), file("u.txt", "topic\n")),
			main: file("u.txt", "main\n"), result: forgeapi.MergeClean},
		{name: "a merge driver with no configuration", topic: seq(
			file(".gitattributes", "a.txt merge=custom\n"), file("a.txt", "two\nextra-topic\n")),
			main: file("a.txt", "main-top\ntwo\n"), result: forgeapi.MergeClean},
		{name: "names in conflict: -merge, binary, deleted, a line break and a quote", topic: seq(
			conflictTopic, file("deps.lock", "topic\n"),
			file("bin.dat", "\x00topic"), file("gone.txt", "topic\n"), file("odd\nname\"q.txt", "topic\n")),
			main: seq(conflictMain, file("deps.lock", "main\n"), file("bin.dat", "\x00main"), file("odd\nname\"q.txt", "main\n"),
				func(r *bundleRig) {
					r.gitIn(r.work, "rm", "-q", "gone.txt")
					r.gitIn(r.work, "commit", "-qm", "drop gone")
				}),
			result: forgeapi.MergeConflict, conflicts: []string{"bin.dat", "deps.lock", "gone.txt", "odd\nname\"q.txt"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newFollowRig(t, c.topic, c.main)
			got := r.mergeOf(t, r.start, r.target)
			if got.result != c.result {
				t.Fatalf("result = %s, want %s", got.result, c.result)
			}
			want := slices.Clone(c.conflicts)
			have := slices.Clone(got.conflicts)
			slices.Sort(want)
			slices.Sort(have)
			if !slices.Equal(have, want) {
				t.Errorf("conflicts = %q, want %q", have, want)
			}
			if c.lock {
				before := r.at()
				result, _, err := r.update(r.to())
				if err != nil || result != forgeapi.MergeConflict || r.at() != before {
					t.Errorf("update = %s, %v; branch %s -> %s, want a conflict and no push", result, err, before, r.at())
				}
			}
		})
	}
}

// TestUpdateRepeat repeats one update. The second call makes the same commit, so the
// forge keeps one update of the branch.
func TestUpdateRepeat(t *testing.T) {
	r := newFollowRig(t, file("t.txt", "t\n"), file("m.txt", "m\n"))
	r.gitIn(r.forge, "config", "core.logAllRefUpdates", "always")
	result, head, err := r.update(r.to())
	if err != nil || result != forgeapi.MergePushed || head == "" {
		t.Fatalf("first update = %s %s, %v", result, head, err)
	}
	if got := r.at(); got != head {
		t.Fatalf("branch = %s, want the merge %s", got, head)
	}
	// The commit has the start and the target as parents, in that order.
	parents := strings.Fields(r.gitIn(r.forge, "log", "-1", "--format=%P", head))
	if !slices.Equal(parents, []string{r.start, r.target}) {
		t.Errorf("parents = %v, want start then target", parents)
	}
	meta := r.gitIn(r.forge, "log", "-1", "--format=%an <%ae>%n%at%n%B", head)
	for _, want := range []string{"Varroa <noreply@varroa.dev>", "1700000000", "Merge branch 'main' into " + testBranch, "Made by the Varroa task fix, run " + testRunID + "."} {
		if !strings.Contains(meta, want) {
			t.Errorf("commit metadata %q has no %q", meta, want)
		}
	}
	again, head2, err := r.update(r.to())
	if err != nil || again != forgeapi.MergePushed || head2 != head {
		t.Fatalf("repeat update = %s %s, %v; want the same head %s", again, head2, err, head)
	}
	reflog := r.gitIn(r.forge, "reflog", "show", "--format=%H", "refs/heads/"+testBranch)
	if n := len(strings.Fields(reflog)); n != 1 {
		t.Errorf("the branch has %d reflog entries, want 1: %s", n, reflog)
	}
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		t.Errorf("%d entries stay in the work directory", len(left))
	}
}

// TestFollowUpPushStates sets the branch of the pull request in each state, then
// runs Check with a push of the new head.
func TestFollowUpPushStates(t *testing.T) {
	type pushCase struct {
		name string
		// setup changes the forge or the pull request before the check. head is the new head.
		setup func(r *followRig, head string)
		// inConfirm runs in the confirmation before the push.
		inConfirm func(r *followRig)
		code      string
		// wantAt is the branch after the check: "head", "start", "person", or "" for no branch.
		wantAt string
		// wantConfirms is the number of confirmations that ran. A branch that moved before the
		// check is refused before any confirmation.
		wantConfirms int
	}
	person := func(r *followRig, from string) {
		r.gitIn(r.work, "checkout", "-q", "-B", "person", from)
		r.commit("person.txt", "person\n", "person commit")
		r.gitIn(r.work, "push", "-q", "forge", "person:refs/heads/"+testBranch)
		r.gitIn(r.work, "checkout", "-q", "varroa-out")
	}
	cases := []pushCase{
		{name: "at the start head", wantAt: "head", wantConfirms: 1},
		{name: "at the new head already, after a lost answer", setup: func(r *followRig, head string) {
			r.gitIn(r.work, "push", "-q", "forge", head+":refs/heads/"+testBranch)
		}, wantAt: "head"},
		{name: "a person pushed one more commit", setup: func(r *followRig, _ string) {
			person(r, r.start)
		}, code: forgeapi.CodeBranchMoved, wantAt: "person"},
		{name: "moved back to the base", setup: func(r *followRig, _ string) {
			r.gitIn(r.work, "push", "-q", "-f", "forge", r.base+":refs/heads/"+testBranch)
		}, code: forgeapi.CodeBranchMoved, wantAt: "base"},
		{name: "deleted", setup: func(r *followRig, _ string) {
			r.gitIn(r.work, "push", "-q", "forge", ":refs/heads/"+testBranch)
		}, code: forgeapi.CodeBranchGone, wantAt: ""},
		{name: "the new head is there, and a person pushed on top", setup: func(r *followRig, head string) {
			r.gitIn(r.work, "push", "-q", "forge", head+":refs/heads/"+testBranch)
			person(r, head)
		}, wantAt: "person"},
		{name: "deleted, and Pull answers the new head", setup: func(r *followRig, head string) {
			r.gitIn(r.work, "push", "-q", "forge", ":refs/heads/"+testBranch)
			r.pull.HeadSHA = head
		}, wantAt: ""},
		{name: "Pull answers merged", setup: func(r *followRig, _ string) { r.pull.State = forge.PullMerged },
			code: forgeapi.CodePullRequestClosed, wantAt: "start"},
		{name: "Pull answers closed", setup: func(r *followRig, _ string) { r.pull.State = forge.PullClosed },
			code: forgeapi.CodePullRequestClosed, wantAt: "start"},
		{name: "Pull answers another base branch", setup: func(r *followRig, _ string) { r.pull.BaseRef = "other" },
			code: forgeapi.CodeBaseChanged, wantAt: "start"},
		{name: "Pull answers a fork", setup: func(r *followRig, _ string) { r.pull.Fork = true },
			code: forgeapi.CodeBranchGone, wantAt: "start"},
		{name: "Pull answers another head branch", setup: func(r *followRig, _ string) { r.pull.HeadRef = "other" },
			code: forgeapi.CodeBranchGone, wantAt: "start"},
		{name: "a person pushes inside Confirm", inConfirm: func(r *followRig) { person(r, r.start) },
			code: forgeapi.CodeBranchMoved, wantAt: "person", wantConfirms: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newFollowRig(t, file("t.txt", "t\n"), file("m.txt", "m\n"))
			r.commit("fix.txt", "fix\n", "fix")
			head := r.gitIn(r.work, "rev-parse", "varroa-out")
			if c.setup != nil {
				c.setup(r, head)
			}
			confirms := 0
			to := r.to()
			to.Confirm = func(ctx context.Context) error {
				confirms++
				if c.inConfirm != nil {
					c.inConfirm(r)
				}
				return nil
			}
			err := r.checkPush(to)
			var refusal *Refusal
			switch {
			case c.code == "" && err != nil:
				t.Fatalf("check: %v", err)
			case c.code != "" && (!errors.As(err, &refusal) || refusal.Code != c.code):
				t.Fatalf("check = %v, want the refusal %s", err, c.code)
			}
			want := map[string]string{"head": head, "start": r.start, "base": r.base, "": ""}[c.wantAt]
			if c.wantAt == "person" {
				want = r.gitIn(r.work, "rev-parse", "person")
			}
			if got := r.at(); got != want {
				t.Errorf("branch = %q, want %q (%s)", got, want, c.wantAt)
			}
			if confirms != c.wantConfirms {
				t.Errorf("confirmations = %d, want %d", confirms, c.wantConfirms)
			}
		})
	}
}

// TestBundleCheckFollowUp checks the bundle of each follow-up and the file list that
// the check reports. A refused bundle names its code.
func TestBundleCheckFollowUp(t *testing.T) {
	type bundleCase struct {
		name        string
		topic, main func(*bundleRig)
		after       func(*followRig)
		head        func(*followRig)
		files       []string
		conflicts   []string
		refusal     string
	}
	// sharedTopic and sharedMain put the files into the common history first.
	lockTopic, lockMain := sharedThen([][2]string{{".gitattributes", "*.lock -merge\n"}, {"deps.lock", "base\n"}})
	binTopic, binMain := sharedThen([][2]string{{"bin.dat", "\x00base"}, {"gone.txt", "base\n"}})
	mergeTarget := func(r *followRig) {
		_ = r.tryIn(r.work, "merge", "--no-commit", "--no-ff", r.target)
	}
	cases := []bundleCase{
		{name: "one commit, no merge", topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"),
			head: func(r *followRig) { r.commit("fix.txt", "f\n", "fix") }, files: []string{"fix.txt"}},
		{name: "a clean merge of the target and one commit", topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"),
			head: func(r *followRig) {
				r.mergeOurs()
				r.commit("fix.txt", "f\n", "fix")
			}, files: []string{"fix.txt"}},
		{name: "a merge that keeps its own side of a -merge lock file",
			topic: seq(lockTopic, file("deps.lock", "topic\n")), main: seq(lockMain, file("deps.lock", "main\n")),
			head: func(r *followRig) { r.mergeOurs("deps.lock") }, files: []string{"deps.lock"}, conflicts: []string{"deps.lock"}},
		{name: "a binary file and a file that the target deleted, each kept on its own side",
			topic: seq(binTopic, file("bin.dat", "\x00topic"), file("gone.txt", "topic\n")),
			main: seq(binMain, file("bin.dat", "\x00main"), func(r *bundleRig) {
				r.gitIn(r.work, "rm", "-q", "gone.txt")
				r.gitIn(r.work, "commit", "-qm", "drop gone")
			}),
			head: func(r *followRig) { r.mergeOurs("bin.dat", "gone.txt") }, files: []string{"bin.dat", "gone.txt"}, conflicts: []string{"bin.dat", "gone.txt"}},
		{name: "a merge that drops a change of the target in a file with no conflict",
			topic: file("t.txt", "t\n"), main: file("a.txt", "main a\n"),
			head: func(r *followRig) {
				mergeTarget(r)
				r.gitIn(r.work, "checkout", r.start, "--", "a.txt")
				r.gitIn(r.work, "add", ".")
				r.gitIn(r.work, "commit", "-qm", "drop the change to a")
			}, files: []string{"a.txt"}},
		{name: "two merge bases, and a merge that keeps its own side",
			topic: crissTopic, main: crissMain,
			head: func(r *followRig) {
				// The merge keeps the own side of each file, so its tree is the tree of the start head.
				sha := r.gitIn(r.work, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-p", r.target, "-m", "merge keeping the own side")
				r.gitIn(r.work, "reset", "-q", "--hard", sha)
			}, files: []string{"a2.txt", "b2.txt"}},
		{name: "an up-to-date branch with 600 files and one commit",
			topic: func(r *bundleRig) {
				for i := range 600 {
					if err := os.WriteFile(filepath.Join(r.work, fmt.Sprintf("f%03d.txt", i)), []byte("x\n"), 0o600); err != nil {
						r.t.Fatal(err)
					}
				}
				r.gitIn(r.work, "add", ".")
				r.gitIn(r.work, "commit", "-qm", "600 files")
			}, main: func(*bundleRig) {},
			head: func(r *followRig) { r.commit("fix.txt", "f\n", "fix") }, files: []string{"fix.txt"}},
		{name: "the same up-to-date branch with a hand merge commit whose second parent is the target",
			topic: func(r *bundleRig) {
				for i := range 600 {
					if err := os.WriteFile(filepath.Join(r.work, fmt.Sprintf("f%03d.txt", i)), []byte("x\n"), 0o600); err != nil {
						r.t.Fatal(err)
					}
				}
				r.gitIn(r.work, "add", ".")
				r.gitIn(r.work, "commit", "-qm", "600 files")
			}, main: func(*bundleRig) {},
			head: func(r *followRig) {
				sha := r.gitIn(r.work, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-p", r.target, "-m", "hand merge")
				r.gitIn(r.work, "reset", "-q", "--hard", sha)
				r.commit("fix.txt", "f\n", "fix")
			}, files: []string{"fix.txt"}},
		{name: "the target branch moved back to an ancestor of the start head, one commit",
			topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"),
			after: func(r *followRig) { r.target = r.base },
			head:  func(r *followRig) { r.commit("fix.txt", "f\n", "fix") }, files: []string{"fix.txt"}},
		{name: "a merge of a newer commit of the target branch", topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"),
			head: func(r *followRig) {
				r.gitIn(r.work, "checkout", "-q", "main")
				r.commit("m2.txt", "m2\n", "m2")
				r.gitIn(r.work, "push", "-q", "forge", "main")
				r.gitIn(r.work, "checkout", "-q", "varroa-out")
				r.gitIn(r.work, "merge", "--no-commit", "--no-ff", "main")
				r.gitIn(r.work, "commit", "-qm", "merge m2")
			}, refusal: forgeapi.CodeBundleInvalid},
		{name: "a merge of a side branch of the forge", topic: file("t.txt", "t\n"), main: file("m.txt", "m\n"),
			head: func(r *followRig) {
				r.gitIn(r.work, "checkout", "-q", "-b", "side", r.base)
				r.commit("side.txt", "s\n", "side")
				r.gitIn(r.work, "push", "-q", "forge", "side")
				r.gitIn(r.work, "checkout", "-q", "varroa-out")
				r.gitIn(r.work, "merge", "--no-commit", "--no-ff", "side")
				r.gitIn(r.work, "commit", "-qm", "merge side")
			}, refusal: forgeapi.CodeBundleInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newFollowRig(t, c.topic, c.main)
			if c.after != nil {
				c.after(r)
			}
			c.head(r)
			if c.refusal != "" {
				r.wantCode(c.name, r.bundle(), c.refusal)
				return
			}
			reply, err := r.b.Check(context.Background(), r.bundle(), nil)
			if err != nil {
				t.Fatalf("check: %v", err)
			}
			files := slices.Clone(reply.Files)
			conflicts := slices.Clone(reply.Conflicts)
			want := slices.Clone(c.files)
			wantConflicts := slices.Clone(c.conflicts)
			slices.Sort(files)
			slices.Sort(conflicts)
			slices.Sort(want)
			slices.Sort(wantConflicts)
			if !slices.Equal(files, want) {
				t.Errorf("files = %q, want %q", files, want)
			}
			if !slices.Equal(conflicts, wantConflicts) {
				t.Errorf("conflicts = %q, want %q", conflicts, wantConflicts)
			}
		})
	}
}

func TestMergeCheck(t *testing.T) {
	nothing := func(*bundleRig) {}
	for want, r := range map[string]*followRig{
		forgeapi.MergeConflict: newFollowRig(t, file("a.txt", "b\n"), file("a.txt", "c\n")),
		forgeapi.MergeClean:    newFollowRig(t, file("b.txt", "b\n"), file("c.txt", "c\n")),
		forgeapi.MergeUpToDate: newFollowRig(t, file("a.txt", "b\n"), nothing),
	} {
		got, err := r.mergeCheck(context.Background())
		if err != nil || got != want || r.at() != r.start {
			t.Errorf("check = %s, %v; want %s and no push", got, err, want)
		}
	}
	// A check that waits for the one merge slot holds no bundle slot.
	r := newFollowRig(t, file("b.txt", "b\n"), file("c.txt", "c\n"))
	r.b.mergeSlot <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.mergeCheck(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second check = %v, want the end of its time", err)
	}
	if result, _, err := r.update(r.to()); err != nil || result != forgeapi.MergePushed {
		t.Errorf("an update beside a check = %s, %v", result, err)
	}
}

func (r *followRig) mergeCheck(ctx context.Context) (string, error) {
	return r.b.MergeCheck(ctx, MergeSource{Repo: r.store(nil).Repo, Auth: Auth{Token: gitTestToken}, Start: r.start, Target: r.target})
}

func TestHoldsCommit(t *testing.T) {
	r := newFollowRig(t, file("b.txt", "b\n"), file("c.txt", "c\n"))
	other := r.gitIn(r.work, "commit-tree", r.base+"^{tree}", "-m", "other root")
	r.gitIn(r.work, "tag", "light", r.start)
	r.gitIn(r.work, "tag", "-a", "-m", "release", "v1", r.start)
	r.gitIn(r.work, "push", "-q", "forge", "light", "v1", other+":refs/heads/lost", r.start+":refs/pull/7/head")
	r.gitIn(r.work, "push", "-qf", "forge", r.target+":refs/heads/lost")
	absent := strings.Repeat("0123", 10)
	for name, tc := range map[string]struct {
		ref, commit string
		want        bool
	}{
		"the head":                        {"refs/heads/main", r.target, true},
		"an earlier commit":               {"refs/heads/main", r.base, true},
		"a commit of another branch":      {"refs/heads/main", r.start, false},
		"a commit that a force push lost": {"refs/heads/lost", other, false},
		"a commit that no repository has": {"refs/heads/main", absent, false},
		"a tag":                           {"refs/tags/light", r.start, true},
		"an annotated tag":                {"refs/tags/v1", r.start, true},
		"a pull request":                  {"refs/pull/7/head", r.start, true},
		"an unknown ref":                  {"refs/heads/gone", r.target, false},
		"a short ref":                     {"main", r.target, false},
		"a pattern":                       {"refs/heads/*", r.target, false},
		"an option":                       {"--upload-pack=x", r.target, false},
		"a short commit":                  {"refs/heads/main", r.target[:10], false},
	} {
		if got, err := r.holdsCommit(tc.ref, tc.commit); err != nil || got != tc.want {
			t.Errorf("%s = %t, %v; want %t", name, got, err, tc.want)
		}
	}
	if left, _ := os.ReadDir(r.workDir); len(left) != 0 {
		t.Errorf("%d entries stay in the work directory", len(left))
	}

	r.b.git.maxMergeFile = 512
	var refusal *Refusal
	if _, err := r.holdsCommit("refs/heads/main", r.base); !errors.As(err, &refusal) || refusal.Code != forgeapi.CodeRepositoryTooLarge {
		t.Errorf("a repository above the bound = %v, want the refusal %s", err, forgeapi.CodeRepositoryTooLarge)
	}
	r.b.git.maxMergeFile = 0
	r.b.remoteURL = func(forgeurl.RepoURL) string { return "file://" + r.forge + "-gone" }
	if _, err := r.holdsCommit("refs/heads/main", r.base); !errors.Is(err, ErrForge) || strings.Contains(err.Error(), gitTestToken) {
		t.Errorf("a forge that does not answer = %v, want ErrForge and no token", err)
	}
}

func (r *followRig) holdsCommit(ref, commit string) (bool, error) {
	return r.b.HoldsCommit(context.Background(), CommitSource{Repo: r.store(nil).Repo, Auth: Auth{Token: gitTestToken}, Ref: ref, Commit: commit})
}
