package forgeops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const (
	bundleRun    = "0193e7c4-5a10-7c3e-9b1f-4d2a6c8e0f17"
	bundleBranch = "varroa/fix-flaky/4d2a6c8e0f17"
	bundleSHA    = "a948904f2f0f479b8f8197694b30184b0d2ed1c1cd2a1ec0fb85d299a192a447"
	bundleToken  = "canary-bundle-token"
)

// draftClient is a fakeClient that also finds and opens a draft pull request.
type draftClient struct {
	*fakeClient
	open    map[string]string
	drafts  []string
	openErr error
}

func (d *draftClient) OpenPullByHead(_ context.Context, _ forge.Repo, branch string) (int, string, bool, error) {
	url, ok := d.open[branch]
	return len(d.drafts), url, ok, nil
}

func (d *draftClient) OpenDraftPullRequest(_ context.Context, _ forge.Repo, base, head, title, body string) (int, string, error) {
	if d.openErr != nil {
		return 0, "", d.openErr
	}
	d.drafts = append(d.drafts, strings.Join([]string{base, head, title, body}, "|"))
	d.open[head] = "https://git.example.org/pulls/1"
	return len(d.drafts), d.open[head], nil
}

// fakeBundles records each source and each push.
type fakeBundles struct {
	sources []agenttasks.BundleSource
	pushed  []string
	err     error
	// updates records each merge of the target branch. result is its answer, and
	// MergePushed when it is empty.
	updates []agenttasks.UpdateSource
	result  string
	// commits is the number of commits that a check reports.
	commits int
	// before runs before the push asks for its confirmation.
	before func()
	// merges records each merge check. mergeResult answers it, and mergeErr fails it.
	merges      []agenttasks.MergeSource
	mergeResult string
	mergeErr    error
	// held maps a ref to the commits that it holds.
	held    map[string][]string
	holds   []agenttasks.CommitSource
	heldErr error
}

// HoldsCommit answers from held.
func (f *fakeBundles) HoldsCommit(_ context.Context, src agenttasks.CommitSource) (bool, error) {
	f.holds = append(f.holds, src)
	return slices.Contains(f.held[src.Ref], src.Commit), f.heldErr
}

// MergeCheck records one merge check. It pushes nothing.
func (f *fakeBundles) MergeCheck(_ context.Context, src agenttasks.MergeSource) (string, error) {
	f.merges = append(f.merges, src)
	return f.mergeResult, f.mergeErr
}

// Update records one merge of the target branch.
func (f *fakeBundles) Update(_ context.Context, src agenttasks.UpdateSource) (string, string, error) {
	f.updates = append(f.updates, src)
	if f.result == "" {
		return forgeapi.MergePushed, testSHA, nil
	}
	return f.result, "", nil
}

func (f *fakeBundles) Check(ctx context.Context, src agenttasks.BundleSource, then func(agenttasks.PushBundle) error) (forgeapi.BundleCheckReply, error) {
	f.sources = append(f.sources, src)
	if f.err != nil {
		return forgeapi.BundleCheckReply{}, f.err
	}
	if then != nil {
		err := then(func(_ context.Context, to agenttasks.PushTarget) error {
			if f.before != nil {
				f.before()
			}
			if err := to.Confirm(ctx); err != nil {
				return err
			}
			f.pushed = append(f.pushed, to.Branch)
			return nil
		})
		if err != nil {
			return forgeapi.BundleCheckReply{}, err
		}
	}
	return forgeapi.BundleCheckReply{Status: forgeapi.Status{OK: true}, Head: testSHA, Commits: make([]forgeapi.BundleCommit, f.commits)}, nil
}

type bundleFixture struct {
	*fixture
	bundles *fakeBundles
	client  *draftClient
	events  []forgeapi.PullRequestReply
}

func newBundleFixture(t *testing.T, push bool) *bundleFixture {
	t.Helper()
	fx := &bundleFixture{fixture: newFixture(t, "agents"), bundles: &fakeBundles{}, client: &draftClient{fakeClient: pushable(), open: map[string]string{}}}
	fx.client.info.Push = push
	fx.setUID("uid-1")
	fx.secrets.addCred("cred", "cred", bundleToken)
	fx.clients[forge.NewToken([]byte(bundleToken))] = fx.client
	fx.ops.Bundles = fx.bundles
	fx.ops.PullRequestOpened = func(_ forgeapi.PullRequestRequest, r forgeapi.PullRequestReply) { fx.events = append(fx.events, r) }
	return fx
}

func (fx *bundleFixture) setUID(uid string) {
	crdstore.MustSeed(fx.store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "uid-1"},
		Spec:       v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents"}},
	})
	if uid != "uid-1" {
		crdstore.MustSeed(fx.store, &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments"}})
	}
}

func bundleCheckReq() forgeapi.BundleCheckRequest {
	return forgeapi.BundleCheckRequest{Tenant: "payments", TenantUID: "uid-1", Repo: testRepoURL, RunID: bundleRun, SHA256: bundleSHA, BaseCommit: testSHA}
}

func bundlePRReq() forgeapi.PullRequestRequest {
	return forgeapi.PullRequestRequest{
		Tenant: "payments", Repo: testRepoURL, Task: "fix-flaky", Base: "release", Title: "Fix", Body: "why",
		Branch: "main",
		Bundle: &forgeapi.BundleRef{RunID: bundleRun, SHA256: bundleSHA, Head: testSHA, BaseCommit: testSHA, TenantUID: "uid-1"},
	}
}

func TestBundleCheck(t *testing.T) {
	fx := newBundleFixture(t, false)
	reply := fx.ops.BundleCheck(context.Background(), bundleCheckReq())
	if !reply.OK || reply.Head != testSHA || len(fx.bundles.sources) != 1 {
		t.Fatalf("reply = %+v", reply)
	}
	src := fx.bundles.sources[0]
	if src.RunID != bundleRun || src.SHA256 != bundleSHA || src.BaseCommit != testSHA || src.Auth.Token != bundleToken || src.Repo.String() != testRepoURL {
		t.Error("the check got another source than the request names")
	}
	if len(fx.bundles.pushed) != 0 {
		t.Error("a check pushed")
	}
}

// TestBundleReadsNoCredentialOfAnotherTenant replaces the Tenant object.
func TestBundleReadsNoCredentialOfAnotherTenant(t *testing.T) {
	fx := newBundleFixture(t, true)
	check, pull := bundleCheckReq(), bundlePRReq()
	check.TenantUID, pull.Bundle.TenantUID = "uid-0", "uid-0"
	if r := fx.ops.BundleCheck(context.Background(), check); r.Code != forgeapi.CodeTenantChanged {
		t.Errorf("check = %+v", r)
	}
	if r := fx.ops.PullRequest(context.Background(), pull); r.Code != forgeapi.CodeTenantChanged {
		t.Errorf("pull request = %+v", r)
	}
	if len(fx.built) != 0 || len(fx.bundles.sources) != 0 {
		t.Errorf("%d clients and %d checks for a replaced Tenant", len(fx.built), len(fx.bundles.sources))
	}
	fx.bundles.before = func() { fx.setUID("") }
	if r := fx.ops.PullRequest(context.Background(), bundlePRReq()); r.Code != forgeapi.CodeTenantChanged || len(fx.bundles.pushed) != 0 {
		t.Errorf("a Tenant that changes before the push = %+v, pushed %v", r, fx.bundles.pushed)
	}
}

// TestBundleRefusesAForkRun checks that no credential is read and nothing is pushed.
func TestBundleRefusesAForkRun(t *testing.T) {
	fx := newBundleFixture(t, true)
	check, pull := bundleCheckReq(), bundlePRReq()
	check.Fork, pull.Bundle.Fork = true, true
	if r := fx.ops.BundleCheck(context.Background(), check); r.OK || r.Code != forgeapi.CodeForkRun {
		t.Errorf("check = %+v", r)
	}
	if r := fx.ops.PullRequest(context.Background(), pull); r.OK || r.Code != forgeapi.CodeForkRun {
		t.Errorf("pull request = %+v", r)
	}
	if len(fx.built) != 0 || len(fx.bundles.sources) != 0 || len(fx.client.drafts) != 0 {
		t.Error("a run for a fork reached the forge")
	}
}

func TestBundlePullRequest(t *testing.T) {
	fx := newBundleFixture(t, true)
	for i := range 2 {
		r := fx.ops.PullRequest(context.Background(), bundlePRReq())
		if !r.OK || r.URL != "https://git.example.org/pulls/1" || r.Number != 1 {
			t.Fatalf("call %d = %+v", i, r)
		}
		if r.Base != "release" || r.Head != testSHA {
			t.Errorf("call %d: base %q, head %q; want release and %s", i, r.Base, r.Head, testSHA)
		}
	}
	want := "release|" + bundleBranch + "|Fix|why\n\nOpened by the Varroa task fix-flaky, run " + bundleRun + "."
	if !slices.Equal(fx.client.drafts, []string{want}) {
		t.Errorf("drafts = %q, want one %q", fx.client.drafts, want)
	}
	if !slices.Equal(fx.bundles.pushed, []string{bundleBranch, bundleBranch}) || fx.bundles.sources[0].Head != testSHA {
		t.Errorf("pushed = %v", fx.bundles.pushed)
	}
	if len(fx.events) != 2 || len(fx.client.calls) != 0 {
		t.Errorf("events = %v, other forge writes = %v", fx.events, fx.client.calls)
	}

	fx = newBundleFixture(t, true)
	req := bundlePRReq()
	req.Base = ""
	if r := fx.ops.PullRequest(context.Background(), req); !r.OK || !strings.HasPrefix(fx.client.drafts[0], "main|") || r.Base != "main" {
		t.Errorf("the default base = %+v, %q", r, fx.client.drafts)
	}
}

func TestBundlePullRequestRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*bundleFixture, *forgeapi.PullRequestRequest)
		code   string
	}{
		"a read-only credential":   {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) { fx.client.info.Push = false }, forgeapi.CodeForgeWriteDenied},
		"a run id that is a path":  {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Bundle.RunID = "../x" }, forgeapi.CodeInvalidRequest},
		"a task with a slash":      {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Task = "a/b" }, forgeapi.CodeInvalidRequest},
		"no task":                  {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Task = "" }, forgeapi.CodeInvalidRequest},
		"a head that is no commit": {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Bundle.Head = "main" }, forgeapi.CodeInvalidRequest},
		"a title with two lines":   {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Title = "a\nb" }, forgeapi.CodeInvalidRequest},
		"a base with an option":    {func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Base = "--x" }, forgeapi.CodeInvalidRequest},
		"agent tasks are off":      {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) { fx.ops.Bundles = nil }, forgeapi.CodeInvalidRequest},
		"another head on the branch": {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) {
			fx.bundles.err = &agenttasks.Refusal{Code: forgeapi.CodeBranchExists, Message: "x"}
		}, forgeapi.CodeBranchExists},
		"a bundle that is gone": {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) {
			fx.bundles.err = fmt.Errorf("read: %w", bus.ErrObjectNotFound)
		}, forgeapi.CodeBundleGone},
		"a failed push": {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) {
			fx.bundles.err = fmt.Errorf("%w: private text of git", agenttasks.ErrForge)
		}, forgeapi.CodeForgeUnreachable},
		"a full disk":           {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) { fx.bundles.err = errors.New("private text") }, forgeapi.CodeInternal},
		"a forge with no draft": {func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) { fx.client.openErr = forge.ErrConflict }, forgeapi.CodeInvalidRequest},
	} {
		fx := newBundleFixture(t, true)
		req := bundlePRReq()
		tc.change(fx, &req)
		r := fx.ops.PullRequest(context.Background(), req)
		if r.OK || r.Code != tc.code || strings.Contains(r.Error, "private") || strings.Contains(r.Error, bundleToken) {
			t.Errorf("%s: %+v, want %s", name, r, tc.code)
		}
		if len(fx.client.drafts) != 0 || len(fx.events) != 0 || strings.Contains(fx.logBuf.String(), bundleToken) {
			t.Errorf("%s: drafts %v, events %v", name, fx.client.drafts, fx.events)
		}
	}
}

// TestOpsMergeCheck proves that a merge check answers the result and writes nothing:
// the push function and every write of the forge count 0 for each result and each fault.
func TestOpsMergeCheck(t *testing.T) {
	writes := func(fx *bundleFixture) int {
		n := len(fx.client.calls) + len(fx.client.statusWrites) + len(fx.client.drafts) + len(fx.bundles.updates) + len(fx.bundles.pushed)
		return n + len(fx.client.prBodies)
	}
	req := func() forgeapi.MergeCheckRequest {
		return forgeapi.MergeCheckRequest{Tenant: "payments", TenantUID: "uid-1", Repo: testRepoURL, Head: testSHA, Target: bundleSHA}
	}
	for name, c := range map[string]struct {
		result string
		err    error
		ok     bool
	}{
		"a conflict":           {result: forgeapi.MergeConflict, ok: true},
		"a clean merge":        {result: forgeapi.MergeClean, ok: true},
		"a fault of the forge": {err: errors.New("the forge is down"), ok: false},
	} {
		fx := newBundleFixture(t, true)
		fx.bundles.mergeResult, fx.bundles.mergeErr = c.result, c.err
		reply := fx.ops.MergeCheck(context.Background(), req())
		if reply.OK != c.ok || reply.Result != c.result {
			t.Errorf("%s: reply = %+v", name, reply)
		}
		if len(fx.bundles.merges) != 1 || fx.bundles.merges[0].Start != testSHA || fx.bundles.merges[0].Target != bundleSHA {
			t.Errorf("%s: merge sources = %+v", name, fx.bundles.merges)
		}
		if n := writes(fx); n != 0 {
			t.Errorf("%s: %d writes, want 0", name, n)
		}
	}
	// The answers of each refusal come before any call of the forge.
	fx := newBundleFixture(t, true)
	bad := req()
	bad.Head = "not-a-commit"
	if r := fx.ops.MergeCheck(context.Background(), bad); r.Code != forgeapi.CodeInvalidRequest {
		t.Errorf("a head that is no commit = %+v", r)
	}
	other := req()
	other.TenantUID = "uid-0"
	if r := fx.ops.MergeCheck(context.Background(), other); r.Code != forgeapi.CodeTenantChanged {
		t.Errorf("another Tenant UID = %+v", r)
	}
	fx.secrets.records = nil
	if r := fx.ops.MergeCheck(context.Background(), req()); r.Code != forgeapi.CodeNoMatchingCredential {
		t.Errorf("no credential = %+v", r)
	}
	fx.secrets.addCred("cred", "cred", bundleToken)
	fx.ops.Bundles = nil
	if r := fx.ops.MergeCheck(context.Background(), req()); r.Code != forgeapi.CodeInvalidRequest {
		t.Errorf("agent tasks off = %+v", r)
	}
	if n := writes(fx); n != 0 || len(fx.bundles.merges) != 0 || len(fx.built) != 0 {
		t.Errorf("refusals made %d writes, %d merges, and %d clients", n, len(fx.bundles.merges), len(fx.built))
	}
}
