package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// rerunReader answers the change-request and revision lookups of a re-run.
// The embedded fake answers the rest.
type rerunReader struct {
	*fakeRecordReader
	prJobs  map[string][]string
	revJobs map[string][]string
	// notBefore is the lower bound of the last revision lookup.
	notBefore time.Time
}

func (r *rerunReader) ChangeRequestJobs(_ context.Context, _, _, changeURL string) ([]string, error) {
	return r.prJobs[changeURL], nil
}

func (r *rerunReader) RevisionJobs(_ context.Context, _, _, revision string, notBefore time.Time) ([]string, error) {
	r.notBefore = notBefore
	return r.revJobs[revision], nil
}

// rerunPermission answers the forge permission read of a re-run.
type rerunPermission struct {
	reply forgeapi.PermissionReply
	err   error
	calls int
	req   forgeapi.PermissionRequest
}

func (p *rerunPermission) Permission(_ context.Context, _ string, req forgeapi.PermissionRequest) (forgeapi.PermissionReply, error) {
	p.calls++
	p.req = req
	return p.reply, p.err
}

// rerunHarness holds the fakes of one re-run test.
type rerunHarness struct {
	srv      *Server
	transp   *fakeTriggerTransport
	reader   *rerunReader
	perm     *rerunPermission
	events   *recordingActivitySink
	conn     *bus.Conn
	subjectG string
}

// newRerunHarness builds a placed pipelines tenant "payments" on cluster core,
// cell cell-a in ns1, with the given triggers. The re-run work runs inline.
func newRerunHarness(t *testing.T, triggers *v1alpha1.TenantTriggersSpec) *rerunHarness {
	t.Helper()
	tm := &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "lts",
				AgentNamespace: "ns1",
				Triggers:       triggers,
			},
		},
		Status: v1alpha1.TenantStatus{
			Pipelines: &v1alpha1.TenantPipelinesStatus{WebhookToken: "tok", WebhookSecret: "secret"},
			Placement: &v1alpha1.TenantPlacementStatus{Cluster: "core", Cell: "cell-a", CellNamespace: "ns1"},
		},
	}
	store := crdstore.NewFake()
	crdstore.MustSeed(store, tm)
	reader := &rerunReader{
		fakeRecordReader: newFakeRecordReader(),
		prJobs:           map[string][]string{},
		revJobs:          map[string][]string{},
	}
	transp := &fakeTriggerTransport{}
	perm := &rerunPermission{reply: forgeapi.PermissionReply{Status: forgeapi.Status{OK: true}, Permission: "write"}}
	events := &recordingActivitySink{}
	conn := tenantQueueTestBus(t)
	client := newFakeResourceClient()
	srv := NewServer(&Dependencies{
		Brood:             newFakeBrood(client),
		Store:             store,
		BusConn:           conn,
		Logger:            slog.Default(),
		MiteRegistry:      transp,
		RecordStore:       reader,
		ForgePermission:   perm,
		ActivityPublisher: events,
		CoreCluster:       "core",
	})
	srv.rerunSpawn = func(work func()) { work() }
	return &rerunHarness{
		srv:      srv,
		transp:   transp,
		reader:   reader,
		perm:     perm,
		events:   events,
		conn:     conn,
		subjectG: bus.WebhookTenantSubject("core", "payments"),
	}
}

// post sends one GitHub delivery of event to the tenant door and returns the
// status code.
func (h *rerunHarness) post(t *testing.T, event string, body []byte) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/hibernation/tok/tenants/payments/queue/github-webhook/", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", githubSignature("secret", body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.srv.HandleHibernationDispatch(rec, req)
	return rec.Code
}

// Header names that each forge puts on a delivery. Forgejo also sends the
// Gitea names, and both also send the GitHub names.
var (
	giteaHeaders   = []string{"X-Gitea-%s", "X-GitHub-%s"}
	forgejoHeaders = []string{"X-Forgejo-%s", "X-Gitea-%s", "X-GitHub-%s"}
)

// postGitea sends one Gitea or Forgejo delivery of event to path of the tenant
// door and returns the status code.
func (h *rerunHarness) postGitea(t *testing.T, names []string, path, event string, body []byte) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/hibernation/tok/tenants/payments/queue/"+path, bytes.NewReader(body))
	signature := githubSignature("secret", body)
	for _, name := range names {
		req.Header.Set(fmt.Sprintf(name, "Event"), event)
		req.Header.Set(fmt.Sprintf(name, "Delivery"), "f7091e92-8fec-4858-b5c9-5bdf5aa06c26")
		req.Header.Set(fmt.Sprintf(name, "Signature"), strings.TrimPrefix(signature, "sha256="))
	}
	req.Header.Set("X-Hub-Signature-256", signature)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.srv.HandleHibernationDispatch(rec, req)
	return rec.Code
}

const giteaPullURL = "https://git.example.org/acme/app/pulls/7"

// giteaCommentBody builds an issue_comment delivery with the fields that Gitea
// and Forgejo send. They send no author association, and pull_request is null
// for an issue.
func giteaCommentBody(t *testing.T, action, text, login string, onPR bool) []byte {
	t.Helper()
	issue := map[string]any{"number": 7, "html_url": "https://git.example.org/acme/app/issues/7", "pull_request": nil}
	if onPR {
		issue["html_url"] = giteaPullURL
		issue["pull_request"] = map[string]any{"merged": false, "merged_at": nil, "draft": false, "html_url": giteaPullURL}
	}
	return rerunJSON(t, map[string]any{
		"action":     action,
		"is_pull":    onPR,
		"issue":      issue,
		"comment":    map[string]any{"id": 7, "body": text, "user": map[string]any{"id": 7, "login": login, "username": login}},
		"repository": map[string]any{"full_name": "acme/app", "html_url": "https://git.example.org/acme/app"},
		"sender":     map[string]any{"login": login},
	})
}

// issueCommentBody builds an issue_comment delivery on pull request 7 of acme/app.
func issueCommentBody(t *testing.T, action, text, association, login string, onPR bool) []byte {
	t.Helper()
	issue := map[string]any{"number": 7}
	if onPR {
		issue["pull_request"] = map[string]any{"html_url": "https://github.com/acme/app/pull/7"}
	}
	return rerunJSON(t, map[string]any{
		"action":     action,
		"issue":      issue,
		"comment":    map[string]any{"body": text, "author_association": association, "user": map[string]any{"login": login}},
		"repository": map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
	})
}

func rerunJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func rerunBoolPtr(b bool) *bool { return &b }

var retestTriggers = &v1alpha1.TenantTriggersSpec{CommentPattern: "^/retest$"}

func TestTenantDoor_IssueCommentMatchingPatternTriggersPRJob(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}

	code := h.post(t, "issue_comment", issueCommentBody(t, "created", " /retest \n", "MEMBER", "alice", true))
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	calls := h.transp.calls()
	if len(calls) != 1 {
		t.Fatalf("trigger calls = %d, want 1", len(calls))
	}
	tb := calls[0].cmd.TriggerBuild
	if tb.JobPath != "payments/app/PR-7" {
		t.Fatalf("job path = %q", tb.JobPath)
	}
	if tb.Revision != "" {
		t.Fatalf("revision = %q, want none: a comment event names no commit", tb.Revision)
	}
	if tb.Actor != "github:alice" {
		t.Fatalf("actor = %q, want github:alice", tb.Actor)
	}
	if !strings.HasPrefix(tb.IntentKey, "manual:") {
		t.Fatalf("intent key = %q, want a manual: key", tb.IntentKey)
	}
	if want := "Started by a pull request comment of alice on acme/app#7"; tb.Cause != want {
		t.Fatalf("cause = %q, want %q", tb.Cause, want)
	}
	if h.perm.req.Repo != "https://github.com/acme/app" || h.perm.req.Login != "alice" || h.perm.req.Tenant != "payments" {
		t.Fatalf("permission request = %+v", h.perm.req)
	}
}

func TestTenantDoor_IssueCommentWithoutPatternTriggersNothing(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	if code := h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "MEMBER", "alice", true)); code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
	if h.perm.calls != 0 {
		t.Fatalf("permission calls = %d, want 0", h.perm.calls)
	}
}

func TestTenantDoor_IssueCommentNonMatchingBodyTriggersNothing(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/lgtm", "MEMBER", "alice", true))
	if n := len(h.transp.calls()); n != 0 || h.perm.calls != 0 {
		t.Fatalf("triggers = %d, permission calls = %d; want 0 and 0", n, h.perm.calls)
	}
}

func TestTenantDoor_IssueCommentEditedActionIgnored(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.post(t, "issue_comment", issueCommentBody(t, "edited", "/retest", "MEMBER", "alice", true))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_IssueCommentOnIssueIgnored(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "MEMBER", "alice", false))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_IssueCommentAssociationNoneRefusedWithoutForgeCall(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "NONE", "mallory", true))
	if n := len(h.transp.calls()); n != 0 || h.perm.calls != 0 {
		t.Fatalf("triggers = %d, permission calls = %d; want 0 and 0", n, h.perm.calls)
	}
}

func TestTenantDoor_IssueCommentReadPermissionRefused(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.perm.reply = forgeapi.PermissionReply{Status: forgeapi.Status{OK: true}, Permission: "read"}
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "COLLABORATOR", "carol", true))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0 for read permission", n)
	}
	if h.perm.calls != 1 {
		t.Fatalf("permission calls = %d, want 1", h.perm.calls)
	}
}

func TestTenantDoor_IssueCommentRelayErrorRefused(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.perm.err = errors.New("relay down")
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "OWNER", "dave", true))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0 on a relay error", n)
	}
}

// TestTenantDoor_GiteaCommentTriggersPRJob checks that a writer's comment on
// Gitea and on Forgejo starts the pull-request job at its present head.
func TestTenantDoor_GiteaCommentTriggersPRJob(t *testing.T) {
	for name, names := range map[string][]string{"Gitea": giteaHeaders, "Forgejo": forgejoHeaders} {
		for _, permission := range []string{"write", "admin"} {
			h := newRerunHarness(t, retestTriggers)
			h.reader.prJobs[giteaPullURL] = []string{"payments/app/PR-7"}
			h.perm.reply.Permission = permission
			if code := h.postGitea(t, names, "gitea-webhook/post", "issue_comment", giteaCommentBody(t, "created", "/retest\n", "ann.lee", true)); code != http.StatusAccepted {
				t.Fatalf("%s: status = %d, want 202", name, code)
			}
			calls := h.transp.calls()
			if len(calls) != 1 {
				t.Fatalf("%s %s: trigger calls = %d, want 1", name, permission, len(calls))
			}
			tb := calls[0].cmd.TriggerBuild
			if tb.JobPath != "payments/app/PR-7" || tb.Actor != "gitea:ann.lee" || tb.Revision != "" ||
				tb.Cause != "Started by a pull request comment of ann.lee on acme/app#7" {
				t.Fatalf("%s: trigger = %+v", name, tb)
			}
			if want := (forgeapi.PermissionRequest{Tenant: "payments", Repo: "https://git.example.org/acme/app", Login: "ann.lee"}); h.perm.req != want {
				t.Fatalf("%s: permission request = %+v, want %+v", name, h.perm.req, want)
			}
			if len(h.events.events) != 0 {
				t.Fatalf("%s: events = %+v, want none", name, h.events.events)
			}
		}
	}
}

// TestTenantDoor_GiteaCommentRefused checks that each answer other than write
// permission starts no run, and that the tenant can read the cause.
func TestTenantDoor_GiteaCommentRefused(t *testing.T) {
	answer := func(permission string) forgeapi.PermissionReply {
		return forgeapi.PermissionReply{Status: forgeapi.Status{OK: true}, Permission: permission}
	}
	refusal := func(code string) forgeapi.PermissionReply {
		return forgeapi.PermissionReply{Status: forgeapi.Status{Code: code}, Permission: "write"}
	}
	for name, tc := range map[string]struct {
		reply  forgeapi.PermissionReply
		err    error
		noJob  bool
		reason string
	}{
		"read":                  {reply: answer("read"), reason: "the commenter's permission is read"},
		"none":                  {reply: answer("none"), reason: "the commenter's permission is none"},
		"no answer":             {reply: answer(""), reason: "the commenter's permission is "},
		"relay down":            {reply: answer("write"), err: errors.New("relay down"), reason: "the permission read failed"},
		"permission unreadable": {reply: refusal(forgeapi.CodePermissionUnreadable), reason: "the permission read refused: permission_unreadable"},
		"no credential":         {reply: refusal(forgeapi.CodeNoMatchingCredential), reason: "the permission read refused: no_matching_credential"},
		"no job":                {reply: answer("write"), noJob: true, reason: "no job of the tenant builds the pull request"},
	} {
		h := newRerunHarness(t, retestTriggers)
		if !tc.noJob {
			h.reader.prJobs[giteaPullURL] = []string{"payments/app/PR-7"}
		}
		h.perm.reply, h.perm.err = tc.reply, tc.err
		h.postGitea(t, giteaHeaders, "gitea-webhook/post", "issue_comment", giteaCommentBody(t, "created", "/retest", "stan", true))
		if n := len(h.transp.calls()); n != 0 {
			t.Errorf("%s: trigger calls = %d, want 0", name, n)
		}
		want := activity.Event{
			Type: "pipeline.comment_refused", Source: "api", Severity: "warning", Actor: "gitea:stan", Cluster: "core",
			Tenant: "payments", ItemPath: "payments",
			Message: "tenant payments: the comment of stan on acme/app#7 started no run: " + tc.reason,
		}
		if len(h.events.events) != 1 || h.events.events[0] != want {
			t.Errorf("%s: events = %+v, want %+v", name, h.events.events, want)
		}
	}
}

// TestTenantDoor_GiteaCommentWithoutEffect checks the comments that start no run
// and that are no refusal. The door asks the forge nothing.
func TestTenantDoor_GiteaCommentWithoutEffect(t *testing.T) {
	for name, tc := range map[string]struct {
		triggers *v1alpha1.TenantTriggersSpec
		body     []byte
	}{
		"no pattern":    {nil, giteaCommentBody(t, "created", "/retest", "alice", true)},
		"other text":    {retestTriggers, giteaCommentBody(t, "created", "/lgtm", "alice", true)},
		"edited":        {retestTriggers, giteaCommentBody(t, "edited", "/retest", "alice", true)},
		"deleted":       {retestTriggers, giteaCommentBody(t, "deleted", "/retest", "alice", true)},
		"on an issue":   {retestTriggers, giteaCommentBody(t, "created", "/retest", "alice", false)},
		"no valid body": {retestTriggers, []byte("payload=%7B%7D")},
	} {
		h := newRerunHarness(t, tc.triggers)
		h.reader.prJobs[giteaPullURL] = []string{"payments/app/PR-7"}
		if code := h.postGitea(t, forgejoHeaders, "gitea-webhook/post", "issue_comment", tc.body); code != http.StatusAccepted {
			t.Errorf("%s: status = %d, want 202", name, code)
		}
		if len(h.transp.calls()) != 0 || h.perm.calls != 0 || len(h.events.events) != 0 {
			t.Errorf("%s: triggers = %d, permission calls = %d, events = %+v; want none", name, len(h.transp.calls()), h.perm.calls, h.events.events)
		}
	}
}

// TestTenantDoor_GiteaBuffersOtherDeliveries checks that the door consumes only a
// comment on the Gitea path. A check event of Gitea or Forgejo does not exist, so
// it starts nothing and takes the usual path. A comment on the generic trigger
// path still reaches the job that reads it.
func TestTenantDoor_GiteaBuffersOtherDeliveries(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.reader.prJobs[giteaPullURL] = []string{"payments/app/PR-7"}
	received := make(chan []byte, 4)
	sub, err := h.conn.SubscribeData(h.subjectG, func(data []byte) { received <- data })
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	comment := giteaCommentBody(t, "created", "/retest", "alice", true)
	h.postGitea(t, forgejoHeaders, "gitea-webhook/post", "issue_comment", comment)
	select {
	case <-received:
		t.Fatal("a comment was buffered to JetStream")
	case <-time.After(300 * time.Millisecond):
	}
	started := len(h.transp.calls())
	for _, d := range []struct {
		path, event string
		body        []byte
	}{
		{"gitea-webhook/post", "push", []byte(`{}`)},
		{"gitea-webhook/post", "check_run", checkRunBody(t, "rerequested", "payments/app/main#42")},
		{"generic-webhook-trigger/invoke?token=payments:retest", "issue_comment", comment},
	} {
		if code := h.postGitea(t, giteaHeaders, d.path, d.event, d.body); code != http.StatusAccepted {
			t.Fatalf("%s on %s: status = %d, want 202", d.event, d.path, code)
		}
		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s on %s was not buffered", d.event, d.path)
		}
	}
	if n := len(h.transp.calls()); started != 1 || n != 1 {
		t.Fatalf("trigger calls = %d after the comment and %d at the end, want 1 and 1", started, n)
	}
}

// TestTenantDoor_CommentRefusalEventsAreBounded checks that a series of refused
// comments gives one event for each cause.
func TestTenantDoor_CommentRefusalEventsAreBounded(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	h.perm.reply.Permission = "read"
	for range 3 {
		h.postGitea(t, giteaHeaders, "gitea-webhook/post", "issue_comment", giteaCommentBody(t, "created", "/retest", "stan", true))
		h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "NONE", "mallory", true))
	}
	if len(h.events.events) != 2 || h.events.events[0].Actor != "gitea:stan" || h.events.events[1].Actor != "github:mallory" {
		t.Fatalf("events = %+v, want one for each cause", h.events.events)
	}

	var c commentRefusals
	now := time.Now()
	for _, step := range []struct {
		tenant string
		after  time.Duration
		want   bool
	}{
		{"payments", 0, true},
		{"payments", commentRefusedWindow - time.Second, false},
		{"billing", commentRefusedWindow - time.Second, true},
		{"payments", commentRefusedWindow, true},
	} {
		if got := c.allow(step.tenant, "a reason", now.Add(step.after)); got != step.want {
			t.Errorf("allow(%s) after %s = %v, want %v", step.tenant, step.after, got, step.want)
		}
	}
}

func checkRunBody(t *testing.T, action, externalID string) []byte {
	t.Helper()
	return rerunJSON(t, map[string]any{
		"action":     action,
		"check_run":  map[string]any{"external_id": externalID},
		"sender":     map[string]any{"login": "bob"},
		"repository": map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
	})
}

func TestTenantDoor_CheckRunRerequestedTriggersExternalIDJob(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.post(t, "check_run", checkRunBody(t, "rerequested", "payments/app/main#42"))
	calls := h.transp.calls()
	if len(calls) != 1 {
		t.Fatalf("trigger calls = %d, want 1", len(calls))
	}
	tb := calls[0].cmd.TriggerBuild
	if tb.JobPath != "payments/app/main" || tb.Actor != "github:bob" {
		t.Fatalf("trigger = job %q actor %q", tb.JobPath, tb.Actor)
	}
	if want := "Started by a GitHub check re-run request of bob"; tb.Cause != want {
		t.Fatalf("cause = %q, want %q", tb.Cause, want)
	}
}

// TestTenantDoor_CheckRunPinsTheCommitOfTheCheck asserts that the trigger
// carries the head commit of the check, and that a value that is not a full
// commit SHA starts no run.
func TestTenantDoor_CheckRunPinsTheCommitOfTheCheck(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	for _, tt := range []struct {
		name, headSHA, want string
		runs                int
	}{
		{"full SHA", head, head, 1},
		{"uppercase SHA", strings.ToUpper(head), head, 1},
		{"no SHA", "", "", 1},
		{"short SHA", "0123456", "", 0},
		{"branch name", "refs/heads/main", "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newRerunHarness(t, nil)
			h.post(t, "check_run", rerunJSON(t, map[string]any{
				"action":    "rerequested",
				"check_run": map[string]any{"external_id": "payments/app/main#42", "head_sha": tt.headSHA},
				"sender":    map[string]any{"login": "bob"},
			}))
			calls := h.transp.calls()
			if len(calls) != tt.runs {
				t.Fatalf("trigger calls = %d, want %d", len(calls), tt.runs)
			}
			if tt.runs == 1 && calls[0].cmd.TriggerBuild.Revision != tt.want {
				t.Fatalf("revision = %q, want %q", calls[0].cmd.TriggerBuild.Revision, tt.want)
			}
		})
	}
}

// TestTenantDoor_CheckSuiteBadHeadRefused asserts that a suite whose head is
// not a full commit SHA starts no run, also for its pull requests.
func TestTenantDoor_CheckSuiteBadHeadRefused(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.post(t, "check_suite", rerunJSON(t, map[string]any{
		"action":      "rerequested",
		"check_suite": map[string]any{"head_sha": "main", "pull_requests": []map[string]any{{"number": 7}}},
		"repository":  map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
		"sender":      map[string]any{"login": "erin"},
	}))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_CheckRunOtherTenantExternalIDRefused(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.post(t, "check_run", checkRunBody(t, "rerequested", "billing/app/main#42"))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_CheckRunChecksRerunOffTriggersNothing(t *testing.T) {
	h := newRerunHarness(t, &v1alpha1.TenantTriggersSpec{ChecksRerun: rerunBoolPtr(false)})
	h.post(t, "check_run", checkRunBody(t, "rerequested", "payments/app/main#42"))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_CheckRunCreatedActionIgnored(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.post(t, "check_run", checkRunBody(t, "created", "payments/app/main#42"))
	if n := len(h.transp.calls()); n != 0 {
		t.Fatalf("trigger calls = %d, want 0", n)
	}
}

func TestTenantDoor_CheckSuiteRerequestedTriggersPRAndBranchJobs(t *testing.T) {
	h := newRerunHarness(t, nil)
	const head = "0123456789abcdef0123456789abcdef01234567"
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.reader.revJobs[head] = []string{"payments/app/main"}
	body := rerunJSON(t, map[string]any{
		"action": "rerequested",
		"check_suite": map[string]any{
			"head_sha":      head,
			"pull_requests": []map[string]any{{"number": 7}},
		},
		"repository": map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
		"sender":     map[string]any{"login": "erin"},
	})
	h.post(t, "check_suite", body)
	calls := h.transp.calls()
	if len(calls) != 2 {
		t.Fatalf("trigger calls = %d, want 2", len(calls))
	}
	got := map[string]bool{}
	for _, c := range calls {
		got[c.cmd.TriggerBuild.JobPath] = true
		if c.cmd.TriggerBuild.Actor != "github:erin" {
			t.Fatalf("actor = %q, want github:erin", c.cmd.TriggerBuild.Actor)
		}
		if c.cmd.TriggerBuild.Revision != head {
			t.Fatalf("revision = %q, want the head commit of the suite", c.cmd.TriggerBuild.Revision)
		}
	}
	if !got["payments/app/PR-7"] || !got["payments/app/main"] {
		t.Fatalf("jobs = %v, want the PR job and the branch job", got)
	}
}

func TestTenantDoor_CheckSuiteOfForkPullRequestTriggersItsJob(t *testing.T) {
	h := newRerunHarness(t, nil)
	const head = "0123456789abcdef0123456789abcdef01234567"
	h.reader.revJobs[head] = []string{"payments/app/PR-7"}
	h.post(t, "check_suite", rerunJSON(t, map[string]any{
		"action":      "rerequested",
		"check_suite": map[string]any{"head_branch": nil, "head_sha": head, "pull_requests": []map[string]any{}},
		"repository":  map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
		"sender":      map[string]any{"login": "erin"},
	}))
	calls := h.transp.calls()
	if len(calls) != 1 {
		t.Fatalf("trigger calls = %d, want 1", len(calls))
	}
	if got := calls[0].cmd.TriggerBuild; got.JobPath != "payments/app/PR-7" || got.Revision != head {
		t.Fatalf("trigger = %s at %q, want payments/app/PR-7 at the head commit of the suite", got.JobPath, got.Revision)
	}
}

// TestTenantDoor_CheckSuiteLookupKeepsTheRunFence asserts that the lookup by
// commit gets the run fence of the present Tenant object. An older run can
// belong to a deleted Tenant of the same name.
func TestTenantDoor_CheckSuiteLookupKeepsTheRunFence(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	body := rerunJSON(t, map[string]any{
		"action":      "rerequested",
		"check_suite": map[string]any{"head_sha": head},
		"sender":      map[string]any{"login": "erin"},
	})
	created := time.Now().UTC().Add(-time.Hour)

	t.Run("a Tenant of the local cluster", func(t *testing.T) {
		h := newRerunHarness(t, nil)
		tm, err := crdstore.Get[v1alpha1.Tenant](context.Background(), h.srv.deps.Store, "payments", "")
		if err != nil {
			t.Fatalf("get the tenant: %v", err)
		}
		tm.CreationTimestamp = metav1.NewTime(created)
		crdstore.MustSeed(h.srv.deps.Store.(*crdstore.Fake), tm)
		h.post(t, "check_suite", body)
		// The stored object keeps whole seconds, so the fence is the end of
		// the creation second.
		if want := activity.TenantFence(created); !h.reader.notBefore.Equal(want) {
			t.Fatalf("lower bound = %v, want the run fence %v", h.reader.notBefore, want)
		}
	})

	t.Run("a Tenant of a member cluster", func(t *testing.T) {
		h := newMemberDoorHarness(t)
		h.srv.deps.Authorizer = memberFencedAuthorizer(created)
		h.post(memberDoorToken, "github-webhook/", body, map[string]string{
			"X-GitHub-Event": "check_suite", "X-Hub-Signature-256": githubSignature(memberDoorSecret, body),
		})
		if want := activity.TenantFence(created); !h.reader.notBefore.Equal(want) {
			t.Fatalf("lower bound = %v, want the run fence %v", h.reader.notBefore, want)
		}
	})
}

// TestTenantDoor_CheckSuiteStartsOneRunForEachJob asserts that a job that both
// the pull request and the commit name starts one time.
func TestTenantDoor_CheckSuiteStartsOneRunForEachJob(t *testing.T) {
	h := newRerunHarness(t, nil)
	const head = "0123456789abcdef0123456789abcdef01234567"
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	h.reader.revJobs[head] = []string{"payments/app/PR-7", "payments/app/topic"}
	h.post(t, "check_suite", rerunJSON(t, map[string]any{
		"action":      "rerequested",
		"check_suite": map[string]any{"head_sha": head, "pull_requests": []map[string]any{{"number": 7}}},
		"repository":  map[string]any{"full_name": "acme/app", "html_url": "https://github.com/acme/app"},
		"sender":      map[string]any{"login": "erin"},
	}))
	calls := h.transp.calls()
	got := make([]string, 0, len(calls))
	for _, c := range calls {
		got = append(got, c.cmd.TriggerBuild.JobPath)
	}
	if want := []string{"payments/app/PR-7", "payments/app/topic"}; !slices.Equal(got, want) {
		t.Fatalf("started jobs = %v, want %v", got, want)
	}
}

func TestTenantDoor_RerunEventsAreNeverBuffered(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	received := make(chan []byte, 4)
	sub, err := h.conn.SubscribeData(h.subjectG, func(data []byte) { received <- data })
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "MEMBER", "alice", true))
	h.post(t, "check_run", checkRunBody(t, "rerequested", "payments/app/main#42"))
	select {
	case <-received:
		t.Fatal("a re-run event was buffered to JetStream")
	case <-time.After(300 * time.Millisecond):
	}

	if code := h.post(t, "push", []byte(`{}`)); code != http.StatusAccepted {
		t.Fatalf("push status = %d, want 202", code)
	}
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("a push delivery was not buffered")
	}
}

func TestTenantDoor_RerunTriggerTargetsJobHomeSlot(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.reader.jobHomes["core/payments/payments/app/main"] = jobHomeAnswer{namespace: "ns2", cell: "cell-b"}
	h.post(t, "check_run", checkRunBody(t, "rerequested", "payments/app/main#42"))
	calls := h.transp.calls()
	if len(calls) != 1 {
		t.Fatalf("trigger calls = %d, want 1", len(calls))
	}
	if calls[0].ns != "ns2" || calls[0].name != "cell-b" {
		t.Fatalf("sent to %s/%s, want the home slot ns2/cell-b", calls[0].ns, calls[0].name)
	}
}

func TestTenantDoor_RerunJobsCappedAtEight(t *testing.T) {
	h := newRerunHarness(t, retestTriggers)
	var jobs []string
	for i := 0; i < 10; i++ {
		jobs = append(jobs, fmt.Sprintf("payments/app/PR-%d", i))
	}
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = jobs
	h.post(t, "issue_comment", issueCommentBody(t, "created", "/retest", "MEMBER", "alice", true))
	if n := len(h.transp.calls()); n != maxDoorRunsPerEvent {
		t.Fatalf("trigger calls = %d, want %d", n, maxDoorRunsPerEvent)
	}
}

func TestJobPathFromExternalID(t *testing.T) {
	tests := []struct {
		name, externalID, tenant string
		want                     string
		ok                       bool
	}{
		{"branch job", "payments/app/main#42", "payments", "payments/app/main", true},
		{"nested folder", "payments/team/app#1", "payments", "payments/team/app", true},
		{"other tenant", "billing/app#1", "payments", "", false},
		{"tenant prefix only", "payments#1", "payments", "", false},
		{"empty job", "payments/#1", "payments", "", false},
		{"no build number", "payments/app/main", "payments", "", false},
		{"empty build number", "payments/app/main#", "payments", "", false},
		{"non-numeric build number", "payments/app/main#x1", "payments", "", false},
		{"prefix collision", "paymentsx/app#1", "payments", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := jobPathFromExternalID(tt.externalID, tt.tenant)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("jobPathFromExternalID(%q) = %q, %v; want %q, %v", tt.externalID, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestTenantTriggersDefaults(t *testing.T) {
	pattern, checks := tenantTriggers(nil)
	if pattern != nil || !checks {
		t.Fatalf("nil spec: pattern %v checks %v; want nil and true", pattern, checks)
	}
	pattern, checks = tenantTriggers(&v1alpha1.TenantPipelinesSpec{})
	if pattern != nil || !checks {
		t.Fatalf("no triggers block: pattern %v checks %v; want nil and true", pattern, checks)
	}
	pattern, checks = tenantTriggers(&v1alpha1.TenantPipelinesSpec{Triggers: &v1alpha1.TenantTriggersSpec{CommentPattern: "[", ChecksRerun: rerunBoolPtr(false)}})
	if pattern != nil || checks {
		t.Fatalf("invalid pattern: pattern %v checks %v; want nil and false", pattern, checks)
	}
	pattern, _ = tenantTriggers(&v1alpha1.TenantPipelinesSpec{Triggers: retestTriggers})
	if pattern == nil || !pattern.MatchString("/retest") {
		t.Fatal("valid pattern did not compile to a matcher")
	}
}

var _ recordstore.Reader = (*rerunReader)(nil)
