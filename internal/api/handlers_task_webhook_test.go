package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

type taskDoor struct {
	srv    *Server
	source *fakeAgentTaskSource
	events *recordingEvents
	sent   []startreq.StartRequest
	fail   error
}

func newTaskDoor(t *testing.T) *taskDoor {
	t.Helper()
	tenant := placedPipelinesTenant("payments", "tok", "secret")
	tenant.UID = "tenant-uid"
	tenant.Spec.Pipelines = &v1alpha1.TenantPipelinesSpec{}
	pending := placedPipelinesTenant("pending", "tok", "")
	fake := crdstore.NewFake()
	crdstore.MustSeed(fake, tenant)
	crdstore.MustSeed(fake, pending)
	hook := agentTaskObject("ns1", "triage", "payments", 0)
	hook.Spec.Triggers = append(hook.Spec.Triggers, v1alpha1.AgentTaskTrigger{Type: "webhook"})
	off := agentTaskObject("ns1", "disabled", "payments", 1)
	off.Spec.Triggers, off.Spec.Enabled = hook.Spec.Triggers, new(bool)
	d := &taskDoor{events: &recordingEvents{}, source: &fakeAgentTaskSource{in: taskaccept.Input{
		MaxPerTenant: 5, Tenants: []v1alpha1.Tenant{*tenant},
		Tasks: []v1alpha1.AgentTask{hook, off, agentTaskObject("ns1", "cron-only", "payments", 2)},
	}}}
	d.srv = NewServer(&Dependencies{
		Brood: newFakeBrood(newFakeResourceClient()), Store: fake, Logger: slog.New(slog.DiscardHandler), AgentTasks: true,
		AgentTaskSource: d.source, ActivityPublisher: d.events,
		AgentTaskStart: func(_ context.Context, r startreq.StartRequest) error {
			if d.fail == nil {
				d.sent = append(d.sent, r)
			}
			return d.fail
		},
	})
	return d
}

func (d *taskDoor) post(path, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/hibernation/"+path, strings.NewReader(body))
	req.Header.Set("X-Varroa-Token", "secret")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	d.srv.HandleHibernationDispatch(rec, req)
	return rec
}

const triageDoor = "tok/tenants/payments/tasks/triage"

func TestTaskWebhookStartsARun(t *testing.T) {
	d := newTaskDoor(t)
	rec := d.post(triageDoor, `{"alert":"disk","value":3}`, map[string]string{"X-Varroa-Delivery": "d-1"})
	if rec.Code != http.StatusAccepted || len(d.sent) != 1 {
		t.Fatalf("webhook = %d %s, requests = %d", rec.Code, rec.Body, len(d.sent))
	}
	r := d.sent[0]
	if r.TriggerKey != startreq.WebhookKey("uid-ns1-triage", "d-1") || r.TriggerType != "webhook" || r.TriggerIndex != 1 ||
		r.TenantUID != "tenant-uid" || r.Tenant != "payments" || r.Namespace != "ns1" || r.Name != "triage" {
		t.Errorf("request = %+v", r)
	}
	if body, _ := r.Inputs["body"].(map[string]any); body["alert"] != "disk" || body["value"] != 3.0 {
		t.Errorf("inputs = %+v", r.Inputs)
	}
	if rec := d.post(triageDoor, "plain text", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("text = %d", rec.Code)
	}
	sum := sha256.Sum256([]byte("plain text"))
	if r := d.sent[1]; r.Inputs["body"] != "plain text" || r.TriggerKey != startreq.WebhookKey("uid-ns1-triage", hex.EncodeToString(sum[:])) {
		t.Errorf("request = %+v, want the text and the hash of the body as the key", r)
	}
	if len(d.events.events) != 0 {
		t.Errorf("the door published %+v", d.events.events)
	}
}

func TestTaskWebhookRefusals(t *testing.T) {
	d := newTaskDoor(t)
	big := strings.Repeat("x", 64<<10+1)
	for _, tc := range []struct {
		name, path, body string
		header           map[string]string
		want             int
	}{
		{"a wrong path token", "bad/tenants/payments/tasks/triage", "", nil, 401},
		{"an absent tenant", "tok/tenants/none/tasks/triage", "", nil, 401},
		{"a wrong secret", triageDoor, "", map[string]string{"X-Varroa-Token": "bad"}, 401},
		{"no secret", triageDoor, "", map[string]string{"X-Varroa-Token": ""}, 401},
		{"a wrong secret and an absent task", "tok/tenants/payments/tasks/none", "", map[string]string{"X-Varroa-Token": "bad"}, 401},
		{"a tenant with no secret yet", "tok/tenants/pending/tasks/triage", "", map[string]string{"X-Varroa-Token": ""}, 503},
		{"an absent task", "tok/tenants/payments/tasks/none", "", nil, 404},
		{"a disabled task", "tok/tenants/payments/tasks/disabled", "", nil, 404},
		{"no webhook trigger", "tok/tenants/payments/tasks/cron-only", "", nil, 404},
		{"a longer path", triageDoor + "/x", "", nil, 404},
		{"a large body", triageDoor, big, nil, 413},
		{"the largest body", triageDoor, big[1:], nil, 202},
	} {
		if rec := d.post(tc.path, tc.body, tc.header); rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
	}
	if len(d.sent) != 1 {
		t.Errorf("requests = %d, want one", len(d.sent))
	}
	get := httptest.NewRecorder()
	d.srv.HandleHibernationDispatch(get, httptest.NewRequest(http.MethodGet, "/hibernation/"+triageDoor, nil))
	if get.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", get.Code)
	}

	d.fail = errors.New("no stream")
	if rec := d.post(triageDoor, "", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a failed publish = %d, want 503", rec.Code)
	}
	d.fail = nil
	d.source.unsynced = true
	if rec := d.post(triageDoor, "", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an unsynced cache = %d, want 503", rec.Code)
	}
	d.source.unsynced = false
	d.source.in.Tenants[0].UID = "tenant-old"
	if rec := d.post(triageDoor, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("another Tenant object in the cache = %d, want 404", rec.Code)
	}
	d.source.in.Tenants[0].UID = "tenant-uid"
	d.srv.deps.AgentTasks = false
	if rec := d.post(triageDoor, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("the feature off = %d, want 404", rec.Code)
	}
}

func TestTaskWebhookLimit(t *testing.T) {
	d := newTaskDoor(t)
	for i := range 60 {
		if rec := d.post(triageDoor, fmt.Sprint(i), nil); rec.Code != http.StatusAccepted {
			t.Fatalf("request %d = %d", i, rec.Code)
		}
	}
	if rec := d.post(triageDoor, "61", nil); rec.Code != http.StatusTooManyRequests || len(d.sent) != 60 {
		t.Errorf("request 61 = %d, requests = %d; want 429 and 60", rec.Code, len(d.sent))
	}

	var l webhookLimiter[types.NamespacedName]
	key, other := types.NamespacedName{Name: "a"}, types.NamespacedName{Name: "b"}
	now := time.Unix(1700000000, 0)
	for i := range 60 {
		if !l.allow(key, now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("request %d refused", i)
		}
	}
	if l.allow(key, now.Add(59*time.Second)) || !l.allow(other, now.Add(59*time.Second)) || !l.allow(key, now.Add(time.Minute)) || l.allow(key, now.Add(time.Minute)) {
		t.Error("the window does not roll by one request, or two tasks share it")
	}
	l.allow(other, now.Add(12*time.Minute))
	if _, held := l.entries[key]; held {
		t.Error("an idle entry stays")
	}
}
