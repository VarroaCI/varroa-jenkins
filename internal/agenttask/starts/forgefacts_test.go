package starts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

type fakeForge struct {
	permission forgeapi.PermissionReply
	pull       forgeapi.PullInfoReply
	err        error
	pullErr    error
	asked      []forgeapi.PermissionRequest
	pulls      []forgeapi.PullInfoRequest
	clusters   []string
	// review is the answer of ReviewInfo. reviewErr is its relay fault. reviews counts
	// the calls, and reviewAsked holds each request.
	review      forgeapi.ReviewInfoReply
	reviewErr   error
	reviews     int
	reviewAsked []forgeapi.ReviewInfoRequest
	// merge is the answer of MergeCheck. merges counts the calls, and mergeAsked holds
	// each request. A check pushes nothing, so no push count exists.
	merge      forgeapi.MergeCheckReply
	merges     int
	mergeAsked []forgeapi.MergeCheckRequest
}

// MergeCheck counts one merge check and answers merge.
func (f *fakeForge) MergeCheck(_ context.Context, cluster string, r forgeapi.MergeCheckRequest) (forgeapi.MergeCheckReply, error) {
	f.merges++
	f.mergeAsked, f.clusters = append(f.mergeAsked, r), append(f.clusters, cluster)
	return f.merge, nil
}

func (f *fakeForge) ReviewInfo(_ context.Context, cluster string, r forgeapi.ReviewInfoRequest) (forgeapi.ReviewInfoReply, error) {
	f.reviews++
	f.reviewAsked, f.clusters = append(f.reviewAsked, r), append(f.clusters, cluster)
	return f.review, f.reviewErr
}

func (f *fakeForge) Permission(_ context.Context, cluster string, r forgeapi.PermissionRequest) (forgeapi.PermissionReply, error) {
	f.asked, f.clusters = append(f.asked, r), append(f.clusters, cluster)
	return f.permission, f.err
}

func (f *fakeForge) PullInfo(_ context.Context, cluster string, r forgeapi.PullInfoRequest) (forgeapi.PullInfoReply, error) {
	f.pulls, f.clusters = append(f.pulls, r), append(f.clusters, cluster)
	return f.pull, f.pullErr
}

const forgeRepo = "https://git.example.com/a/b"

// maintainerForge answers write permission and a fork pull request.
func maintainerForge() *fakeForge {
	ok := forgeapi.Status{OK: true}
	f := &fakeForge{permission: forgeapi.PermissionReply{Status: ok, Permission: "write"}, pull: forgeapi.PullInfoReply{Status: ok}}
	f.pull.HeadSHA, f.pull.HeadRef, f.pull.BaseSHA, f.pull.BaseRef, f.pull.Fork = "head-now", "topic", "base-now", "main", true
	f.pull.State, f.pull.TargetSHA = "open", "target-now"
	return f
}

func forgeRequest(t *testing.T, in startreq.ForgeInputs) startreq.StartRequest {
	t.Helper()
	in.Forge, in.Repository, in.Delivery = "gitea", forgeRepo, "d-1"
	m, err := in.Map()
	if err != nil {
		t.Fatal(err)
	}
	r := request(startreq.ForgeKey("uid-1", "d-1"))
	r.TriggerType, r.Inputs = "forge", m
	return r
}

func commentRequest(t *testing.T) startreq.StartRequest {
	return forgeRequest(t, startreq.ForgeInputs{Event: startreq.EventIssueCommentCreated, Number: 7, Sender: "ada", Prompt: "review"})
}

func (f *fixture) handle(t *testing.T, forge ForgeRelay, r startreq.StartRequest) (agent.Session, fakeMsg) {
	t.Helper()
	raw, err := startreq.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	var msg fakeMsg
	Handler{Creator: f.Creator, FollowUps: FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}, Logger: quiet}.Handle(context.Background(), &msg, raw)
	page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("rows = %+v, %v; want one", page.Items, err)
	}
	return page.Items[0], msg
}

// TestForkPullRequestStartsNoRun covers the scenario "A fork pull request starts
// no run by itself", and the same event of a branch of the repository.
func TestForkPullRequestStartsNoRun(t *testing.T) {
	for _, event := range []string{startreq.EventPullRequestOpened, startreq.EventPullRequestSynchronize, startreq.EventPullRequestReopened} {
		f, forge := newFixture(t), maintainerForge()
		s, msg := f.handle(t, forge, forgeRequest(t, startreq.ForgeInputs{Event: event, Number: 7, HeadSHA: "h1", Fork: true}))
		if s.State != agent.StateSkipped || s.SkipReason != agent.SkipFork || msg.acks != 1 || len(forge.asked) != 0 {
			t.Errorf("%s = %s %s, message %+v, asked %d", event, s.State, s.SkipReason, msg, len(forge.asked))
		}
	}
	f := newFixture(t)
	s, _ := f.handle(t, nil, forgeRequest(t, startreq.ForgeInputs{Event: startreq.EventPullRequestOpened, Number: 7, HeadSHA: "h1", HeadRef: "topic", BaseSHA: "b1", BaseRef: "main", Sender: "bob"}))
	want := snapshot.ForgeContext{Forge: "gitea", Repository: forgeRepo, Event: "pull_request.opened", Number: 7, HeadSHA: "h1", HeadRef: "topic", BaseSHA: "b1", BaseRef: "main", Sender: "bob"}
	if snap, err := snapshot.Read(s); err != nil || s.State != agent.StateRunning || snap.Fork || snap.Forge == nil || *snap.Forge != want {
		t.Errorf("a branch of the repository = %s, %+v, %v", s.State, snap.Forge, err)
	}
}

// TestMaintainerCommentStartsARun covers the scenario "A maintainer comment
// starts a run on a fork pull request".
func TestMaintainerCommentStartsARun(t *testing.T) {
	for _, permission := range []string{"write", "maintain", "admin"} {
		f, forge := newFixture(t), maintainerForge()
		forge.permission.Permission = permission
		s, msg := f.handle(t, forge, commentRequest(t))
		if s.State != agent.StateRunning || msg.acks != 1 {
			t.Fatalf("%s: state = %s, message %+v", permission, s.State, msg)
		}
		snap, err := snapshot.Read(s)
		if err != nil || !snap.Fork || snap.Forge == nil || snap.Forge.HeadSHA != "head-now" || snap.Forge.BaseRef != "main" || snap.Forge.Sender != "ada" ||
			snap.Inputs["head_sha"] != "head-now" || snap.Inputs["fork"] != true || snap.Inputs["prompt"] != "review" {
			t.Errorf("%s: snapshot = %+v %+v, %v", permission, snap.Forge, snap.Inputs, err)
		}
		if a := forge.asked; len(a) != 1 || a[0] != (forgeapi.PermissionRequest{Tenant: "tenant-a", Repo: forgeRepo, Login: "ada"}) {
			t.Errorf("permission requests = %+v", a)
		}
		if p := forge.pulls; len(p) != 1 || p[0] != (forgeapi.PullInfoRequest{Tenant: "tenant-a", Repo: forgeRepo, Number: 7}) || strings.Join(forge.clusters, ",") != "core,core" {
			t.Errorf("pull requests = %+v on %v", p, forge.clusters)
		}
	}
}

// TestCommentWithoutWritePermission covers the scenario "A comment from a person
// without write permission is skipped".
func TestCommentWithoutWritePermission(t *testing.T) {
	refused := forgeapi.PermissionReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "login is not valid"}}
	for name, reply := range map[string]forgeapi.PermissionReply{
		"read":        {Status: forgeapi.Status{OK: true}, Permission: "read"},
		"none":        {Status: forgeapi.Status{OK: true}, Permission: "none"},
		"empty":       {Status: forgeapi.Status{OK: true}},
		"a bot login": refused,
	} {
		f, forge := newFixture(t), maintainerForge()
		forge.permission = reply
		s, msg := f.handle(t, forge, commentRequest(t))
		if s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotPermitted || msg.acks != 1 || len(forge.pulls) != 0 {
			t.Errorf("%s = %s %s, message %+v", name, s.State, s.SkipReason, msg)
		}
	}
}

// TestUnreadablePermissionIsSkipped checks that a definite refusal of the
// permission read gives one skipped row that names the cause, and no retry.
func TestUnreadablePermissionIsSkipped(t *testing.T) {
	for _, code := range []string{forgeapi.CodePermissionUnreadable, forgeapi.CodeNoMatchingCredential} {
		f, forge := newFixture(t), maintainerForge()
		forge.permission = forgeapi.PermissionReply{Status: forgeapi.Status{Code: code}}
		s, msg := f.handle(t, forge, commentRequest(t))
		if s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotPermitted || msg != (fakeMsg{acks: 1}) || len(forge.pulls) != 0 {
			t.Errorf("%s = %s %s, message %+v", code, s.State, s.SkipReason, msg)
		}
		evs, err := f.PG.Events(context.Background(), s.ID, 0, 10)
		if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), code) {
			t.Errorf("%s: events = %+v, %v; want one done event with the code", code, evs, err)
		}
	}
}

// TestForgeFaultIsARetry checks that a failed read creates no row and that no
// log line holds the comment.
func TestForgeFaultIsARetry(t *testing.T) {
	f := newFixture(t)
	down := errors.New("operator did not answer")
	for name, edit := range map[string]func(*fakeForge){
		"permission timeout": func(f *fakeForge) { f.err = down },
		"permission refused": func(f *fakeForge) {
			f.permission = forgeapi.PermissionReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeUnreachable}}
		},
		"pull timeout": func(f *fakeForge) { f.pullErr = down },
		"pull refused": func(f *fakeForge) { f.pull.Status = forgeapi.Status{Code: forgeapi.CodeForgeAuthFailed} },
		"no head":      func(f *fakeForge) { f.pull.HeadSHA = "" },
	} {
		forge, creator := maintainerForge(), &fakeCreator{outcome: Created}
		edit(forge)
		r := commentRequest(t)
		r.Inputs["prompt"] = "canary-comment"
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var msg fakeMsg
		var log bytes.Buffer
		Handler{Creator: creator, FollowUps: FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}, Logger: slog.New(slog.NewTextHandler(&log, nil))}.Handle(context.Background(), &msg, raw)
		if len(creator.got) != 0 || msg != (fakeMsg{nak: 60 * time.Second}) {
			t.Errorf("%s: %d starts, message %+v", name, len(creator.got), msg)
		}
		if strings.Contains(log.String(), "canary-comment") || log.Len() == 0 {
			t.Errorf("%s: log = %s", name, log.String())
		}
	}
}

// TestPushAsksNoForge checks that a push keeps its branch and has no pull request.
func TestPushAsksNoForge(t *testing.T) {
	h := Handler{Logger: quiet, FollowUps: FollowUps{Cache: &fakeCache{}}}
	r := forgeRequest(t, startreq.ForgeInputs{Event: startreq.EventPush, HeadSHA: "h1", HeadRef: "refs/heads/main"})
	_, facts, err := h.forgeFacts(context.Background(), r)
	if err != nil || facts.Skip != "" || facts.Fork || facts.Forge == nil || facts.Forge.HeadRef != "refs/heads/main" || facts.Forge.Number != 0 {
		t.Errorf("push = %+v, %v", facts, err)
	}
	r = forgeRequest(t, startreq.ForgeInputs{Event: "release"})
	if _, _, err := h.forgeFacts(context.Background(), r); err == nil {
		t.Error("an unknown event passed")
	}
	if _, facts, err := h.facts(context.Background(), request("cron:1")); err != nil || facts != (Facts{}) {
		t.Errorf("cron = %+v, %v", facts, err)
	}
}
