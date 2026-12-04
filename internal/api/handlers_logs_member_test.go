package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// memberLogBrood is a storeBrood whose ControllerLog calls answer. It records
// each request in reqs. The default answer gives no lines.
type memberLogBrood struct {
	*storeBrood
	answer func(req bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error)
	// reqs holds every request. Read it after the stream ends.
	reqs []bus.ControllersLogsRequest
	// calls counts the requests, also while a follow stream runs.
	calls atomic.Int32
	// mu guards reqs, because the two containers of a stream send at once.
	mu sync.Mutex
}

func (b *memberLogBrood) ControllerLog(_ context.Context, _ string, req bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
	b.mu.Lock()
	b.reqs = append(b.reqs, req)
	b.mu.Unlock()
	b.calls.Add(1)
	if b.answer == nil {
		return &bus.ControllersLogsResponse{}, nil
	}
	return b.answer(req)
}

// answerByContainer returns a brood answer that gives the log of each container.
func answerByContainer(logs map[string]string) func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
	return func(req bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return &bus.ControllersLogsResponse{Log: []byte(logs[req.Container])}, nil
	}
}

// memberLogServer returns a server with a memberLogBrood and a user who reads
// the namespace tenant-a. The server has no Kubernetes client, so a local read
// would panic.
func memberLogServer(t *testing.T, answer func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error)) (*Server, *memberLogBrood) {
	t.Helper()
	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"controllers"}, Verbs: []string{"read"}}},
		},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-scoped"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "user-a"}},
			RoleRef:  "viewer",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"tenant-a"}},
		},
	}
	r := testResolver([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	brood := &memberLogBrood{storeBrood: newStoreBrood(crdstore.NewFake(), "member-b"), answer: answer}
	srv := NewServer(&Dependencies{
		Authorizer: NewAuthorizer(r, false),
		Brood:      brood,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return srv, brood
}

// getMemberLogs sends a logs read of member-b for tenant-a/ctrl1 with the query.
func getMemberLogs(t *testing.T, srv *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/clusters/member-b/controllers/tenant-a/ctrl1/logs"+query, nil).
		WithContext(authContext(userAClaims()))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "member-b", "tenant-a", "ctrl1")
	return w
}

func decodeLogItems(t *testing.T, w *httptest.ResponseRecorder) []logbuffer.LogEntry {
	t.Helper()
	var body struct {
		Items []logbuffer.LogEntry `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode items: %v: %s", err, w.Body.String())
	}
	return body.Items
}

func TestControllerLogs_MemberOneShotReadsBothContainers(t *testing.T) {
	srv, brood := memberLogServer(t, answerByContainer(map[string]string{
		"jenkins": "2026-12-04T05:00:02Z jenkins later\n",
		"mite":    "2026-12-04T05:00:01Z mite earlier\n",
	}))
	w := getMemberLogs(t, srv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if len(brood.reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(brood.reqs))
	}
	for i, container := range []string{"jenkins", "mite"} {
		if got := brood.reqs[i]; got.Container != container || got.Tail != podLogOneShotTail || got.Previous {
			t.Errorf("request %d = %+v, want %s with tail %d and no previous", i, got, container, podLogOneShotTail)
		}
	}
	items := decodeLogItems(t, w)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if items[0].Source != "mite" || items[0].Message != "mite earlier" || items[1].Source != "jenkins" {
		t.Errorf("items = %+v, want the mite line first, then the jenkins line", items)
	}
	if !items[0].Timestamp.Equal(mustKubeletTime(t, "2026-12-04T05:00:01Z")) {
		t.Errorf("first timestamp = %v, want the kubelet time", items[0].Timestamp)
	}
}

func TestControllerLogs_MemberTailIsPassed(t *testing.T) {
	srv, brood := memberLogServer(t, nil)
	if w := getMemberLogs(t, srv, "?tail=25"); w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	for _, req := range brood.reqs {
		if req.Tail != 25 {
			t.Errorf("%s tail = %d, want 25", req.Container, req.Tail)
		}
	}
}

func TestControllerLogs_MemberPreviousReadsTheJenkinsPreviousInstance(t *testing.T) {
	srv, brood := memberLogServer(t, answerByContainer(map[string]string{
		"jenkins": "2026-12-04T05:00:00Z boot failed\n",
	}))
	w := getMemberLogs(t, srv, "?previous=true&tail=500")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	want := bus.ControllersLogsRequest{Namespace: "tenant-a", Name: "ctrl1", Container: "jenkins", Tail: 500, Previous: true}
	if len(brood.reqs) != 1 || brood.reqs[0] != want {
		t.Errorf("requests = %+v, want one %+v", brood.reqs, want)
	}
	items := decodeLogItems(t, w)
	if len(items) != 1 || items[0].Message != "boot failed" {
		t.Errorf("items = %+v, want the boot line", items)
	}
}

func TestControllerLogs_MemberWithoutOperatorIs503(t *testing.T) {
	unreachable := &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}
	srv, _ := memberLogServer(t, func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return nil, unreachable
	})
	for _, query := range []string{"", "?previous=true"} {
		w := getMemberLogs(t, srv, query)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("query %q: status = %d, want 503: %s", query, w.Code, w.Body.String())
		}
		if _, code := errorBody(t, w); code != codeOperatorUnavailable {
			t.Errorf("query %q: code = %q, want %q", query, code, codeOperatorUnavailable)
		}
		assertSpecStatus(t, w, http.MethodGet, controllerPath("logs"))
	}
}

func TestControllerLogs_MemberTimeoutIs502(t *testing.T) {
	srv, _ := memberLogServer(t, func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return nil, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}
	})
	w := getMemberLogs(t, srv, "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", w.Code, w.Body.String())
	}
	assertSpecStatus(t, w, http.MethodGet, controllerPath("logs"))
}

func TestControllerLogs_MemberOneShotSkipsAFailedContainer(t *testing.T) {
	srv, _ := memberLogServer(t, func(req bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		if req.Container == "jenkins" {
			return nil, &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
		}
		return &bus.ControllersLogsResponse{Log: []byte("2026-12-04T05:00:01Z mite only\n")}, nil
	})
	w := getMemberLogs(t, srv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	items := decodeLogItems(t, w)
	if len(items) != 1 || items[0].Source != "mite" {
		t.Errorf("items = %+v, want the mite line only", items)
	}
}

func TestControllerLogs_MemberRefusedCallerSendsNothing(t *testing.T) {
	srv, brood := memberLogServer(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/clusters/member-b/controllers/tenant-b/ctrl1/logs", nil).
		WithContext(authContext(userAClaims()))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "member-b", "tenant-b", "ctrl1")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
	}
	if len(brood.reqs) != 0 {
		t.Errorf("brood saw %d requests for a refused caller, want 0", len(brood.reqs))
	}
}

// runMemberFollow starts followMemberContainerLogs for the jenkins container and
// returns the first want lines it sends.
func runMemberFollow(t *testing.T, srv *Server, want int) []logbuffer.LogEntry {
	t.Helper()
	srv.podLogRetry = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan logbuffer.LogEntry, 100)
	status := make(chan logStatus, 100)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.followMemberContainerLogs(ctx, "member-b", "tenant-a", "ctrl1", "jenkins", podLogFirstTail, out, status)
	}()
	var got []logbuffer.LogEntry
	timeout := time.After(5 * time.Second)
	for len(got) < want {
		select {
		case e := <-out:
			got = append(got, e)
		case <-timeout:
			cancel()
			<-done
			t.Fatalf("timed out after %d of %d lines", len(got), want)
		}
	}
	cancel()
	<-done
	return got
}

// A resumed member read sends each line once, as the local follow does.
func TestFollowMemberContainerLogs_ResumeSendsEachLineOnce(t *testing.T) {
	replies := []string{
		"2026-11-04T10:00:00.1Z one\n2026-11-04T10:00:01.2Z two\n",
		"2026-11-04T10:00:01.2Z two\n2026-11-04T10:00:02Z three\n2026-11-04T10:00:02Z four\n",
		"2026-11-04T10:00:02Z three\n2026-11-04T10:00:02Z four\n2026-11-04T10:00:02Z four-b\n2026-11-04T10:00:03Z five\n",
	}
	srv, brood := memberLogServer(t, nil)
	brood.answer = func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		if len(replies) == 0 {
			return &bus.ControllersLogsResponse{}, nil
		}
		body := replies[0]
		replies = replies[1:]
		return &bus.ControllersLogsResponse{Log: []byte(body)}, nil
	}

	got := runMemberFollow(t, srv, 6)

	wantMsgs := []string{"one", "two", "three", "four", "four-b", "five"}
	for i, e := range got {
		if e.Message != wantMsgs[i] {
			t.Errorf("line %d = %q, want %q", i, e.Message, wantMsgs[i])
		}
	}
	if len(brood.reqs) < 2 {
		t.Fatalf("requests = %d, want at least 2", len(brood.reqs))
	}
	first, second := brood.reqs[0], brood.reqs[1]
	if first.Tail != podLogFirstTail || first.SinceTime != "" {
		t.Errorf("first request = %+v, want tail %d and no sinceTime", first, podLogFirstTail)
	}
	if second.Tail != podLogOneShotTail {
		t.Errorf("second request tail = %d, want %d", second.Tail, podLogOneShotTail)
	}
	wantSince := mustKubeletTime(t, "2026-11-04T10:00:01.2Z")
	gotSince, err := time.Parse(time.RFC3339Nano, second.SinceTime)
	if err != nil || !gotSince.Equal(wantSince) {
		t.Errorf("second sinceTime = %q, want the newest sent line time %s", second.SinceTime, wantSince.Format(time.RFC3339Nano))
	}
}

// A failed member read retries, and the lines of the next read still arrive.
func TestFollowMemberContainerLogs_FailedReadRetries(t *testing.T) {
	calls := 0
	srv, brood := memberLogServer(t, nil)
	brood.answer = func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		calls++
		if calls == 1 {
			return nil, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}
		}
		return &bus.ControllersLogsResponse{Log: []byte("2026-11-04T10:00:00Z after retry\n")}, nil
	}
	got := runMemberFollow(t, srv, 1)
	if got[0].Message != "after retry" {
		t.Errorf("line = %q, want %q", got[0].Message, "after retry")
	}
	if len(brood.reqs) < 2 {
		t.Errorf("requests = %d, want a retry", len(brood.reqs))
	}
}

// A controller that the member does not hold answers 404 on a one-shot read,
// not an empty log.
func TestControllerLogs_MemberNotFoundIs404(t *testing.T) {
	srv, _ := memberLogServer(t, func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return nil, &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
	})
	w := getMemberLogs(t, srv, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

func TestControllerJenkinsLog_MemberGoesThroughTheBrood(t *testing.T) {
	srv, brood := memberLogServer(t, answerByContainer(map[string]string{
		"jenkins": "2026-12-04T05:00:00Z member line\n",
	}))
	entries, err := srv.ControllerJenkinsLog(context.Background(), "member-b", "tenant-a", "ctrl1", 25)
	if err != nil {
		t.Fatalf("ControllerJenkinsLog: %v", err)
	}
	if len(entries) != 1 || entries[0].Message != "member line" || entries[0].Source != "jenkins" {
		t.Errorf("entries = %+v, want the member line", entries)
	}
	if len(brood.reqs) != 1 || brood.reqs[0].Container != "jenkins" || brood.reqs[0].Tail != 25 {
		t.Errorf("requests = %+v, want one jenkins read with tail 25", brood.reqs)
	}
}

func TestControllerJenkinsLog_LocalWithoutClientFails(t *testing.T) {
	srv := NewServer(&Dependencies{
		Brood:  newStoreBrood(nil),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	_, err := srv.ControllerJenkinsLog(context.Background(), "core", "tenant-a", "ctrl1", 25)
	if err == nil || err.Error() != "kubernetes client not configured" {
		t.Errorf("error = %v, want kubernetes client not configured", err)
	}
	var unreachable *ErrClusterUnreachable
	if errors.As(err, &unreachable) {
		t.Errorf("a local refusal must not read as an unreachable cluster")
	}
}

// followUntilPolls runs followMemberContainerLogs until the brood has answered
// minPolls reads. It returns the lines and the status frames sent meanwhile.
func followUntilPolls(t *testing.T, srv *Server, brood *memberLogBrood, minPolls int32) ([]logbuffer.LogEntry, []logStatus) {
	t.Helper()
	srv.podLogRetry = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan logbuffer.LogEntry, 100)
	status := make(chan logStatus, 100)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.followMemberContainerLogs(ctx, "member-b", "tenant-a", "ctrl1", "jenkins", podLogFirstTail, out, status)
	}()
	var lines []logbuffer.LogEntry
	var statuses []logStatus
	deadline := time.After(5 * time.Second)
	for brood.calls.Load() < minPolls {
		select {
		case e := <-out:
			lines = append(lines, e)
		case st := <-status:
			statuses = append(statuses, st)
		case <-deadline:
			cancel()
			<-done
			t.Fatalf("timed out after %d polls, want %d", brood.calls.Load(), minPolls)
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	for len(out) > 0 {
		lines = append(lines, <-out)
	}
	for len(status) > 0 {
		statuses = append(statuses, <-status)
	}
	return lines, statuses
}

// Each line reaches the stream once, although each poll returns the lines of
// the cursor second again.
func TestFollowMemberContainerLogs_DedupesAcrossPolls(t *testing.T) {
	replies := []string{
		"2026-11-04T10:00:00Z one\n2026-11-04T10:00:01Z two\n",
		"2026-11-04T10:00:00Z one\n2026-11-04T10:00:01Z two\n2026-11-04T10:00:02Z three\n",
		"2026-11-04T10:00:01Z two\n2026-11-04T10:00:02Z three\n",
		"2026-11-04T10:00:01Z two\n2026-11-04T10:00:02Z three\n2026-11-04T10:00:03Z four\n",
	}
	srv, brood := memberLogServer(t, nil)
	brood.answer = func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		n := brood.calls.Load() - 1
		if int(n) < len(replies) {
			return &bus.ControllersLogsResponse{Log: []byte(replies[n])}, nil
		}
		return &bus.ControllersLogsResponse{}, nil
	}
	lines, statuses := followUntilPolls(t, srv, brood, int32(len(replies)+1))
	want := []string{"one", "two", "three", "four"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %d, want %d: %+v", len(lines), len(want), lines)
	}
	for i, e := range lines {
		if e.Message != want[i] {
			t.Errorf("line %d = %q, want %q", i, e.Message, want[i])
		}
	}
	if len(statuses) != 0 {
		t.Errorf("statuses = %+v, want none while the reads succeed", statuses)
	}
}

// A member with no operator sends one error frame for the state, not one per
// poll, and the Warn line is logged once.
func TestFollowMemberContainerLogs_NoOperatorSendsOneErrorFrame(t *testing.T) {
	srv, brood := memberLogServer(t, func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return nil, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}
	})
	var logs syncBuffer
	srv.deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	lines, statuses := followUntilPolls(t, srv, brood, 4)
	if len(lines) != 0 {
		t.Errorf("lines = %+v, want none", lines)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v, want one error frame", statuses)
	}
	if got := statuses[0]; got.State != "error" || got.Container != "jenkins" || got.Message != noOperatorText("member-b") {
		t.Errorf("status = %+v, want the error of the missing operator", got)
	}
	if n := strings.Count(logs.String(), "member log read failed"); n != 1 {
		t.Errorf("Warn lines = %d, want 1", n)
	}
}

// A read that succeeds after a failure sends one ok frame.
func TestFollowMemberContainerLogs_RecoverySendsOneOkFrame(t *testing.T) {
	srv, brood := memberLogServer(t, nil)
	brood.answer = func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		if brood.calls.Load() <= 2 {
			return nil, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}
		}
		return &bus.ControllersLogsResponse{}, nil
	}
	_, statuses := followUntilPolls(t, srv, brood, 5)
	if len(statuses) != 2 || statuses[0].State != "error" || statuses[1].State != "ok" {
		t.Errorf("statuses = %+v, want one error then one ok", statuses)
	}
}

// The stream of a member with no operator shows the error text to the client.
func TestControllerLogs_MemberFollowShowsTheNoOperatorError(t *testing.T) {
	srv, brood := memberLogServer(t, func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return nil, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}
	})
	srv.podLogRetry = time.Millisecond
	ctx, cancel := context.WithTimeout(authContext(userAClaims()), 300*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/clusters/member-b/controllers/tenant-a/ctrl1/logs?follow=true", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "member-b", "tenant-a", "ctrl1")
	body := w.Body.String()
	if n := strings.Count(body, "event: status\n"); n != 2 {
		t.Errorf("status frames = %d, want one per container: %s", n, body)
	}
	if !strings.Contains(body, noOperatorText("member-b")) {
		t.Errorf("stream does not show the error text: %s", body)
	}
	if strings.Contains(body, `"timestamp"`) {
		t.Errorf("stream carries log lines for a member that answers nothing: %s", body)
	}
	if brood.calls.Load() == 0 {
		t.Error("the stream never polled the member")
	}
}

// A single line larger than the reply cap crosses two polls as one entry. The
// second poll repeats the line with the same timestamp, and the cursor drops it.
func TestFollowMemberContainerLogs_OversizedLineSentOnce(t *testing.T) {
	const ts = "2026-11-04T10:00:00.5Z"
	reply := ts + " " + strings.Repeat("z", 700<<10) + " [truncated]\n"
	srv, brood := memberLogServer(t, nil)
	brood.answer = func(bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
		return &bus.ControllersLogsResponse{Log: []byte(reply)}, nil
	}
	lines, _ := followUntilPolls(t, srv, brood, 2)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want the oversized line once", len(lines))
	}
	if !lines[0].Timestamp.Equal(mustKubeletTime(t, ts)) {
		t.Errorf("timestamp = %v, want the kubelet time %s", lines[0].Timestamp, ts)
	}
	if got := brood.reqs[1].SinceTime; got != ts {
		t.Errorf("second poll sinceTime = %q, want the cursor of the line", got)
	}
}

// syncBuffer is a bytes.Buffer that several goroutines can write and read.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
