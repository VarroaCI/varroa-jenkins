package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

const (
	memberDoorToken  = "member-door-token"
	memberDoorSecret = "member-door-secret"
)

// doorRelayBrood plays the member operator of tenants.door. It accepts
// memberDoorToken only.
type doorRelayBrood struct {
	ConfigBrood
	reply bus.TenantDoorResponse
	err   error
	calls []string
}

func (f *doorRelayBrood) TenantDoor(_ context.Context, cluster, tenant, token string) (bus.TenantDoorResponse, error) {
	f.calls = append(f.calls, cluster+"/"+tenant)
	if f.err != nil {
		return bus.TenantDoorResponse{}, f.err
	}
	if token != memberDoorToken {
		return bus.TenantDoorResponse{}, &BroodError{Code: bus.CodeNotFound, Msg: "no tenant holds this door token"}
	}
	return f.reply, nil
}

// doorPlacementReader answers fixed placement rows over rerunReader.
type doorPlacementReader struct {
	*rerunReader
	rows []recordstore.TenantPlacement
	err  error
}

func (r *doorPlacementReader) ListTenantPlacements(context.Context, string) ([]recordstore.TenantPlacement, error) {
	return r.rows, r.err
}

// clusterRecordingPermission records the cluster of each permission read.
type clusterRecordingPermission struct{ clusters []string }

func (p *clusterRecordingPermission) Permission(_ context.Context, cluster string, _ forgeapi.PermissionRequest) (forgeapi.PermissionReply, error) {
	p.clusters = append(p.clusters, cluster)
	return forgeapi.PermissionReply{Status: forgeapi.Status{OK: true}, Permission: "write"}, nil
}

type memberDoorHarness struct {
	srv    *Server
	conn   *bus.Conn
	store  *crdstore.Fake
	relay  *doorRelayBrood
	reader *doorPlacementReader
	transp *clusterTriggerTransport
	perm   *clusterRecordingPermission
}

func memberDoorRow(cluster string, generation int64) recordstore.TenantPlacement {
	return recordstore.TenantPlacement{Cluster: cluster, Tenant: "payments", Namespace: "cells", Cell: "cell-0", Generation: generation}
}

// newMemberDoorHarness builds a core BFF with an empty local store and one live
// placement row of payments on member-b.
func newMemberDoorHarness(t *testing.T) *memberDoorHarness {
	t.Helper()
	h := &memberDoorHarness{
		conn:  tenantQueueTestBus(t),
		store: crdstore.NewFake(),
		relay: &doorRelayBrood{reply: bus.TenantDoorResponse{
			WebhookSecret: memberDoorSecret, CellNamespace: "cells", Cell: "cell-0", CommentPattern: "^/retest$",
		}},
		reader: &doorPlacementReader{
			rerunReader: &rerunReader{fakeRecordReader: newFakeRecordReader(), prJobs: map[string][]string{}, revJobs: map[string][]string{}},
			rows:        []recordstore.TenantPlacement{memberDoorRow("member-b", 3)},
		},
		transp: &clusterTriggerTransport{},
		perm:   &clusterRecordingPermission{},
	}
	h.srv = NewServer(&Dependencies{
		Brood:           newFakeBrood(newFakeResourceClient()),
		Store:           h.store,
		BusConn:         h.conn,
		Logger:          slog.Default(),
		MiteRegistry:    h.transp,
		RecordStore:     h.reader,
		ConfigBrood:     h.relay,
		ForgePermission: h.perm,
		CoreCluster:     "core",
	})
	h.srv.rerunSpawn = func(work func()) { work() }
	return h
}

func (h *memberDoorHarness) post(token, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/hibernation/"+token+"/tenants/payments/queue/"+path, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.srv.HandleHibernationDispatch(rec, req)
	return rec
}

// watch collects the data of each message on subject.
func (h *memberDoorHarness) watch(t *testing.T, subject string) <-chan []byte {
	t.Helper()
	got := make(chan []byte, 8)
	sub, err := h.conn.SubscribeData(subject, func(data []byte) { got <- data })
	if err != nil {
		t.Fatalf("subscribe %s: %v", subject, err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return got
}

// TestTenantDoor_MemberTenantQueuesOnTheMemberSubject pins that each door path
// verifies with the member's secret and queues on the member's own subject. The
// envelope names the member cluster, and it holds no door credential.
func TestTenantDoor_MemberTenantQueuesOnTheMemberSubject(t *testing.T) {
	body := []byte(`{"ref":"refs/heads/main"}`)
	cases := []struct {
		name, path, forge string
		good, bad         map[string]string
	}{
		{
			"github", "github-webhook/", "github",
			map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": githubSignature(memberDoorSecret, body)},
			map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": githubSignature("other", body)},
		},
		{
			"gitea", "gitea-webhook/post", "gitea",
			map[string]string{"X-Gitea-Event": "push", "X-Gitea-Signature": giteaHexSignature(memberDoorSecret, body)},
			map[string]string{"X-Gitea-Event": "push", "X-Gitea-Signature": giteaHexSignature("other", body)},
		},
		{
			"gitlab", "generic-webhook-trigger/invoke?token=payments:deploy", "gitlab",
			map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": memberDoorSecret},
			map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": "other"},
		},
		{
			"generic", "generic-webhook-trigger/invoke?token=payments:deploy", "generic",
			map[string]string{"X-Varroa-Token": memberDoorSecret},
			map[string]string{"X-Varroa-Token": "other"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemberDoorHarness(t)
			queued := h.watch(t, "webhook.>")
			member := h.watch(t, bus.WebhookTenantSubject("member-b", "payments"))
			wakes := h.watch(t, "wake.>")

			if rec := h.post(memberDoorToken, tc.path, body, tc.bad); rec.Code != http.StatusBadRequest {
				t.Fatalf("wrong secret status = %d, want 400", rec.Code)
			}
			if rec := h.post(memberDoorToken, tc.path, body, tc.good); rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", rec.Code)
			}
			var data []byte
			select {
			case data = <-member:
			case <-time.After(2 * time.Second):
				t.Fatal("no message on the member subject")
			}
			var env struct {
				Cluster, Tenant, Forge, BodyB64 string
			}
			if err := json.Unmarshal(data, &env); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if env.Cluster != "member-b" || env.Tenant != "payments" || env.Forge != tc.forge ||
				env.BodyB64 != base64.StdEncoding.EncodeToString(body) {
				t.Fatalf("envelope = %+v", env)
			}
			if s := string(data); strings.Contains(s, memberDoorSecret) || strings.Contains(s, memberDoorToken) {
				t.Fatal("the envelope holds a door credential")
			}
			time.Sleep(100 * time.Millisecond)
			if n := len(queued); n != 1 {
				t.Fatalf("queued messages = %d, want 1", n)
			}
			if n := len(wakes); n != 0 {
				t.Fatalf("wake messages = %d, want 0", n)
			}
		})
	}
}

func TestTenantDoor_MemberTenantStatuses(t *testing.T) {
	body := []byte(`{}`)
	headers := map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": githubSignature(memberDoorSecret, body)}
	cases := []struct {
		name  string
		token string
		setup func(*memberDoorHarness)
		want  int
		calls int
	}{
		{"wrong token", "wrong", nil, http.StatusUnauthorized, 1},
		{"no placement row", memberDoorToken, func(h *memberDoorHarness) { h.reader.rows = nil }, http.StatusUnauthorized, 0},
		{"torn-down tenant", memberDoorToken, func(h *memberDoorHarness) {
			h.reader.rows = []recordstore.TenantPlacement{memberDoorRow("member-b", 0)}
		}, http.StatusUnauthorized, 0},
		{"row of the core cluster only", memberDoorToken, func(h *memberDoorHarness) {
			h.reader.rows = []recordstore.TenantPlacement{memberDoorRow("core", 3)}
		}, http.StatusUnauthorized, 0},
		{"rows on two members", memberDoorToken, func(h *memberDoorHarness) {
			h.reader.rows = []recordstore.TenantPlacement{memberDoorRow("member-b", 3), memberDoorRow("member-c", 1)}
		}, http.StatusUnauthorized, 0},
		{"placement read fault", memberDoorToken, func(h *memberDoorHarness) {
			h.reader.err = recordstore.ErrUnavailable
		}, http.StatusServiceUnavailable, 0},
		{"member does not answer", memberDoorToken, func(h *memberDoorHarness) {
			h.relay.err = &ErrClusterUnreachable{Cluster: "member-b", Err: errors.New("no responders")}
		}, http.StatusServiceUnavailable, 1},
		{"member read fault", memberDoorToken, func(h *memberDoorHarness) {
			h.relay.err = &BroodError{Code: bus.CodeInternal, Msg: "read tenant failed"}
		}, http.StatusServiceUnavailable, 1},
		{"no secret minted yet", memberDoorToken, func(h *memberDoorHarness) {
			h.relay.reply.WebhookSecret = ""
		}, http.StatusServiceUnavailable, 1},
		{"no config brood", memberDoorToken, func(h *memberDoorHarness) {
			h.srv.deps.ConfigBrood = nil
		}, http.StatusUnauthorized, 0},
		{"local tenant of the same name", memberDoorToken, func(h *memberDoorHarness) {
			crdstore.MustSeed(h.store, placedPipelinesTenant("payments", "local-token", "local-secret"))
		}, http.StatusUnauthorized, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemberDoorHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			queued := h.watch(t, "webhook.>")
			rec := h.post(tc.token, "github-webhook/", body, headers)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusUnauthorized && rec.Body.String() != `{"error":"unauthorized"}` {
				t.Fatalf("401 body = %q", rec.Body.String())
			}
			if len(h.relay.calls) != tc.calls {
				t.Fatalf("member requests = %v, want %d", h.relay.calls, tc.calls)
			}
			time.Sleep(50 * time.Millisecond)
			if len(queued) != 0 {
				t.Fatal("a refused delivery was queued")
			}
		})
	}
}

// TestTenantDoor_MemberRerunEventsReachTheMember pins that the events that the
// door consumes start their run on the member cell, and that the member
// operator answers the permission read.
func TestTenantDoor_MemberRerunEventsReachTheMember(t *testing.T) {
	h := newMemberDoorHarness(t)
	h.reader.prJobs["https://github.com/acme/app/pull/7"] = []string{"payments/app/PR-7"}
	const head = "0123456789abcdef0123456789abcdef01234567"
	h.reader.revJobs[head] = []string{"payments/app/main"}
	h.reader.jobHomes["member-b/payments/payments/app/main"] = jobHomeAnswer{namespace: "cells", cell: "cell-1"}
	wakes := h.watch(t, "wake.member-b.>")

	suite := []byte(`{"action":"rerequested","check_suite":{"head_sha":"` + head + `"},"sender":{"login":"alice"}}`)
	for _, ev := range []struct {
		event string
		body  []byte
		want  string
	}{
		{"issue_comment", issueCommentBody(t, "created", "/retest", "MEMBER", "alice", true), "member-b/cells/cell-0"},
		{"check_run", checkRunBody(t, "rerequested", "payments/app/main#42"), "member-b/cells/cell-1"},
		{"check_suite", suite, "member-b/cells/cell-1"},
	} {
		h.transp.clusterCalls = nil
		rec := h.post(memberDoorToken, "github-webhook/", ev.body, map[string]string{
			"X-GitHub-Event": ev.event, "X-Hub-Signature-256": githubSignature(memberDoorSecret, ev.body),
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d, want 202", ev.event, rec.Code)
		}
		if len(h.transp.clusterCalls) != 1 || h.transp.clusterCalls[0] != ev.want {
			t.Errorf("%s sends = %v, want [%s]", ev.event, h.transp.clusterCalls, ev.want)
		}
		select {
		case <-wakes:
		case <-time.After(2 * time.Second):
			t.Errorf("%s published no wake on the member cluster", ev.event)
		}
	}
	if len(h.transp.calls()) != 0 {
		t.Errorf("local sends = %d, want 0", len(h.transp.calls()))
	}
	if len(h.perm.clusters) != 1 || h.perm.clusters[0] != "member-b" {
		t.Errorf("permission reads = %v, want [member-b]", h.perm.clusters)
	}

	off := false
	h.relay.reply.ChecksRerun = &off
	h.transp.clusterCalls = nil
	body := checkRunBody(t, "rerequested", "payments/app/main#42")
	h.post(memberDoorToken, "github-webhook/", body, map[string]string{
		"X-GitHub-Event": "check_run", "X-Hub-Signature-256": githubSignature(memberDoorSecret, body),
	})
	if len(h.transp.clusterCalls) != 0 {
		t.Errorf("sends with check re-runs off = %v, want none", h.transp.clusterCalls)
	}
}

func TestBusConfigBrood_TenantDoor(t *testing.T) {
	var subject string
	var sent bus.TenantDoorRequest
	reply := `{"webhookSecret":"s","cell":"cell-0","cellNamespace":"cells"}`
	f := &busConfigBrood{localCluster: "core", request: func(subj string, data []byte, _ time.Duration) ([]byte, error) {
		subject = subj
		if err := json.Unmarshal(data, &sent); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		return []byte(reply), nil
	}}
	resp, err := f.TenantDoor(context.Background(), "member-b", "payments", "tok")
	if err != nil || resp.WebhookSecret != "s" || resp.Cell != "cell-0" {
		t.Fatalf("reply cell = %q, err = %v", resp.Cell, err)
	}
	if subject != "operator.member-b.tenants.door" || sent.Tenant != "payments" || sent.Token != "tok" {
		t.Fatalf("sent %v on %q", sent, subject)
	}

	reply = `{"code":"not_found","error":"no tenant holds this door token"}`
	if _, err := f.TenantDoor(context.Background(), "member-b", "payments", "bad"); !isConfigNotFound(err) {
		t.Fatalf("err = %v, want a not_found error", err)
	}
	if _, err := f.TenantDoor(context.Background(), "core", "payments", "tok"); err == nil {
		t.Fatal("the local cluster was not refused")
	}
}

// TestTenantDoor_MemberOperatorAnswersOverNATS runs the door against the real
// operator handler of a member over NATS, from the URL token to the queue.
func TestTenantDoor_MemberOperatorAnswersOverNATS(t *testing.T) {
	h := newMemberDoorHarness(t)
	memberStore := crdstore.NewFake()
	crdstore.MustSeed(memberStore, placedPipelinesTenant("payments", memberDoorToken, memberDoorSecret))
	member := controller.NewConfigCRUD(nil, memberStore, nil, "", slog.Default())
	resp, err := h.conn.ServeRequestsConcurrently(bus.OperatorTenantsSubject("member-b", "door"), "operator-workers", 4, member.HandleTenantDoor)
	if err != nil {
		t.Fatalf("serve tenants.door: %v", err)
	}
	h.srv.deps.ConfigBrood = NewBusConfigBrood("core", h.conn, nil, h.store, slog.Default())
	queued := h.watch(t, bus.WebhookTenantSubject("member-b", "payments"))

	body := []byte(`{}`)
	headers := map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": githubSignature(memberDoorSecret, body)}
	if rec := h.post("wrong", "github-webhook/", body, headers); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}
	if rec := h.post(memberDoorToken, "github-webhook/", body, headers); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	select {
	case <-queued:
	case <-time.After(2 * time.Second):
		t.Fatal("no message on the member subject")
	}

	// A member with no responder defers the delivery.
	if err := resp.Unsubscribe(); err != nil {
		t.Fatalf("stop tenants.door: %v", err)
	}
	if rec := h.post(memberDoorToken, "github-webhook/", body, headers); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status without a member operator = %d, want 503", rec.Code)
	}
}
