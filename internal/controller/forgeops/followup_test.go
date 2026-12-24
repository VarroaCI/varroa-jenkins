package forgeops

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const followTarget = "9f8e7d6c5b4a39281706f5e4d3c2b1a0f9e8d7c6"

// followClient is a draftClient that also reads a pull request.
type followClient struct {
	*draftClient
	pull forge.PullInfo
}

func (c *followClient) PullRequest(context.Context, forge.Repo, int) (forge.PullInfo, error) {
	return c.pull, nil
}

// newFollowFixture returns a bundle fixture whose client also reads the pull request 4.
func newFollowFixture(t *testing.T) *bundleFixture {
	t.Helper()
	fx := newBundleFixture(t, true)
	fx.clients[forge.NewToken([]byte(bundleToken))] = &followClient{draftClient: fx.client,
		pull: forge.PullInfo{State: forge.PullOpen, HeadRef: bundleBranch, BaseRef: "release", HeadSHA: testSHA, BaseSHA: testSHA}}
	return fx
}

// followUpReq returns a push to the branch of the pull request 4 that the first run opened.
func followUpReq() forgeapi.PullRequestRequest {
	req := bundlePRReq()
	req.Number = 4
	req.URL = "https://git.example.org/pulls/4"
	req.OpenedBy = bundleRun
	req.Target = followTarget
	return req
}

// TestFollowUpPush checks that a follow-up pushes one branch and opens no pull request.
func TestFollowUpPush(t *testing.T) {
	fx := newFollowFixture(t)
	fx.bundles.commits = 2
	var updates []PullRequestUpdate
	fx.ops.PullRequestUpdated = func(u PullRequestUpdate) { updates = append(updates, u) }
	r := fx.ops.PullRequest(context.Background(), followUpReq())
	if !r.OK || r.Number != 4 || r.URL != "https://git.example.org/pulls/4" || r.Head != testSHA {
		t.Fatalf("reply = %+v", r)
	}
	if !slices.Equal(fx.bundles.pushed, []string{bundleBranch}) {
		t.Errorf("pushed = %v, want the one branch %s", fx.bundles.pushed, bundleBranch)
	}
	if len(fx.client.calls) != 0 || len(fx.client.drafts) != 0 {
		t.Errorf("forge writes = %v, drafts = %v; want none", fx.client.calls, fx.client.drafts)
	}
	if len(updates) != 1 || updates[0].Commits != 2 || updates[0].Number != 4 || updates[0].RunID != bundleRun || updates[0].MergedBase != "" {
		t.Errorf("updates = %+v, want one push of two commits", updates)
	}
}

// TestFollowUpPushRefusals checks that each name or part that is not valid refuses the
// follow-up before any push.
func TestFollowUpPushRefusals(t *testing.T) {
	cases := map[string]func(*bundleFixture, *forgeapi.PullRequestRequest){
		"an id that is no UUID":         func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.OpenedBy = "not-a-uuid" },
		"a task with a slash":           func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Task = "a/b" },
		"a base that is no branch name": func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Base = "--x" },
		"no target":                     func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Target = "" },
		"another Tenant UID":            func(fx *bundleFixture, _ *forgeapi.PullRequestRequest) { fx.setUID("uid-2") },
		"a fork":                        func(_ *bundleFixture, r *forgeapi.PullRequestRequest) { r.Bundle.Fork = true },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newFollowFixture(t)
			req := followUpReq()
			change(fx, &req)
			if r := fx.ops.PullRequest(context.Background(), req); r.OK {
				t.Fatalf("reply = %+v, want a refusal", r)
			}
			if len(fx.bundles.pushed) != 0 {
				t.Errorf("pushed = %v, want none", fx.bundles.pushed)
			}
		})
	}
}

// updateReq returns a merge of the target branch into the pull request 4.
func updateReq() forgeapi.PullUpdateRequest {
	return forgeapi.PullUpdateRequest{
		Tenant: "payments", TenantUID: "uid-1", Repo: testRepoURL, Task: "fix-flaky", RunID: bundleRun,
		OpenedBy: bundleRun, Number: 4, URL: "https://git.example.org/pulls/4", Base: "release",
		Start: testSHA, Target: followTarget, StartedAt: time.Unix(1700000000, 0), Deadline: time.Now().Add(time.Minute),
	}
}

// TestPullUpdate checks each result of a merge. Only a merge that is pushed is published.
func TestPullUpdate(t *testing.T) {
	cases := []struct {
		name, result string
		pushed       bool
	}{
		{name: "updated", result: forgeapi.MergePushed, pushed: true},
		{name: "up_to_date", result: forgeapi.MergeUpToDate},
		{name: "conflict", result: forgeapi.MergeConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFollowFixture(t)
			if c.result != forgeapi.MergePushed {
				fx.bundles.result = c.result
			}
			var updates []PullRequestUpdate
			fx.ops.PullRequestUpdated = func(u PullRequestUpdate) { updates = append(updates, u) }
			reply := fx.ops.PullUpdate(context.Background(), updateReq())
			if !reply.OK || reply.Result != c.result {
				t.Fatalf("reply = %+v, want the result %s", reply, c.result)
			}
			if len(fx.bundles.updates) != 1 {
				t.Errorf("merges = %d, want one call of Update", len(fx.bundles.updates))
			}
			if len(fx.bundles.pushed) != 0 || len(fx.client.calls) != 0 {
				t.Errorf("pushed = %v, forge writes = %v; want none", fx.bundles.pushed, fx.client.calls)
			}
			if !c.pushed {
				if len(updates) != 0 {
					t.Errorf("published %d updates, want none", len(updates))
				}
				return
			}
			if len(updates) != 1 || updates[0].MergedBase != "release" || updates[0].Number != 4 {
				t.Errorf("updates = %+v, want one merge into release", updates)
			}
		})
	}
}

// TestPullUpdateNeedsAWritingCredential checks that a reading credential alone refuses
// the merge with forge_write_denied, before Update is called and with no forge write.
func TestPullUpdateNeedsAWritingCredential(t *testing.T) {
	fx := newFollowFixture(t)
	fx.client.info.Push = false
	reply := fx.ops.PullUpdate(context.Background(), updateReq())
	if reply.OK || reply.Code != forgeapi.CodeForgeWriteDenied {
		t.Fatalf("reply = %+v, want %s", reply, forgeapi.CodeForgeWriteDenied)
	}
	if len(fx.bundles.updates) != 0 {
		t.Errorf("Update was called %d times, want none", len(fx.bundles.updates))
	}
	if len(fx.client.calls) != 0 {
		t.Errorf("forge writes = %v, want none", fx.client.calls)
	}
}

// TestBundleUsesOneCredential checks that a first run pushes and opens its draft with
// the same credential, the first one by identifier, when two credentials can push.
func TestBundleUsesOneCredential(t *testing.T) {
	fx := newBundleFixture(t, true)
	fx.secrets.addCred("cred-z", "zz", "tok-second")
	second := &draftClient{fakeClient: pushable(), open: map[string]string{}}
	second.info.Push = true
	fx.clients[forge.NewToken([]byte("tok-second"))] = second
	if r := fx.ops.PullRequest(context.Background(), bundlePRReq()); !r.OK {
		t.Fatalf("reply = %+v", r)
	}
	if len(fx.bundles.sources) != 1 || fx.bundles.sources[0].Auth.Token != bundleToken {
		t.Errorf("the push used another credential than the first: %+v", fx.bundles.sources)
	}
	if len(fx.client.drafts) != 1 || len(second.drafts) != 0 {
		t.Errorf("drafts first = %d, second = %d; want the draft on the first credential only", len(fx.client.drafts), len(second.drafts))
	}
}
