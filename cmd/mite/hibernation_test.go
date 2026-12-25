package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// --- 3.1 Gauge cache → heartbeat tests ---

// TestHeartbeatOmitsIdleBeforeFirstPoll verifies that sendHeartbeats sends
// a Heartbeat with a nil Idle field when no activity poll has ever
// succeeded (the atomic pointer is nil).
func TestHeartbeatOmitsIdleBeforeFirstPoll(t *testing.T) {
	var captured *mitev1.Heartbeat
	stream := &concurrentSendStream{}
	stream.sendFn = func(m *mitev1.MiteMessage) error {
		if hb := m.GetHeartbeat(); hb != nil {
			captured = hb
		}
		return nil
	}
	stream.recvFn = func() (*mitev1.OperatorMessage, error) {
		<-time.After(200 * time.Millisecond)
		return nil, context.DeadlineExceeded
	}

	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	setTestStream(agent, stream)
	agent.heartbeatInterval = 30 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	// idleGauges is nil by default — no poll has run yet.
	agent.sendHeartbeats(ctx)

	if captured == nil {
		t.Fatal("expected at least one heartbeat to be sent")
	}
	if captured.Idle != nil {
		t.Errorf("expected nil Idle before first poll, got %+v", captured.Idle)
	}
}

// TestGaugesMatchFixture verifies that after a successful activity poll
// with a fixture JSON containing the idle object, the cached gauges match
// the expected values.
func TestGaugesMatchFixture(t *testing.T) {
	fixture := map[string]interface{}{
		"events":  []interface{}{},
		"dropped": 0,
		"idle": map[string]interface{}{
			"last_http_activity_unix": float64(1719000000),
			"last_event_unix":         float64(1719000100),
			"running_builds":          float64(2),
			"queue_length":            float64(5),
			"timer_trigger_jobs":      float64(1),
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/varroa-activity/events" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(fixture); err != nil {
			t.Errorf("encode fixture: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     srv.URL,
	})
	agent.Logger = slog.Default()
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()

	resp, err := agent.pollActivityEvents(context.Background(), 256)
	if err != nil {
		t.Fatalf("pollActivityEvents failed: %v", err)
	}
	if resp.Idle == nil {
		t.Fatal("expected Idle gauges in poll response, got nil")
	}

	// Store as the real poller would.
	agent.idleGauges.Store(resp.Idle)

	got := agent.idleGauges.Load()
	if got == nil {
		t.Fatal("idleGauges atomic pointer is nil after store")
	}
	if got.LastHttpActivityUnix != 1719000000 {
		t.Errorf("LastHttpActivityUnix = %d, want 1719000000", got.LastHttpActivityUnix)
	}
	if got.LastEventUnix != 1719000100 {
		t.Errorf("LastEventUnix = %d, want 1719000100", got.LastEventUnix)
	}
	if got.RunningBuilds != 2 {
		t.Errorf("RunningBuilds = %d, want 2", got.RunningBuilds)
	}
	if got.QueueLength != 5 {
		t.Errorf("QueueLength = %d, want 5", got.QueueLength)
	}
	if got.TimerTriggerJobs != 1 {
		t.Errorf("TimerTriggerJobs = %d, want 1", got.TimerTriggerJobs)
	}
}

// gaugeAgent returns an agent with a short heartbeat interval whose Jenkins
// is h, and the channel that receives each heartbeat it sends.
func gaugeAgent(ctx context.Context, t *testing.T, h http.HandlerFunc) (*Agent, <-chan *mitev1.Heartbeat) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	beats := make(chan *mitev1.Heartbeat)
	stream := &concurrentSendStream{}
	stream.sendFn = func(m *mitev1.MiteMessage) error {
		if hb := m.GetHeartbeat(); hb != nil {
			select {
			case beats <- hb:
			case <-ctx.Done():
			}
		}
		return nil
	}
	agent := mustNewAgent(t, Config{ControllerName: "test", Namespace: "ns", JenkinsURL: srv.URL})
	agent.Logger = slog.Default()
	setTestStream(agent, stream)
	agent.heartbeatInterval = 10 * time.Millisecond
	return agent, beats
}

// nextBeat returns the next heartbeat.
func nextBeat(ctx context.Context, t *testing.T, beats <-chan *mitev1.Heartbeat) *mitev1.Heartbeat {
	t.Helper()
	select {
	case hb := <-beats:
		return hb
	case <-ctx.Done():
		t.Fatal("no heartbeat before the deadline")
		return nil
	}
}

// TestHeartbeatCarriesEachPollResultOnce pins that a heartbeat after a
// failed poll carries no gauges. The gateway stamps gauges with the arrival
// time of the heartbeat, so an old count of zero builds would look new, and
// the operator could hibernate a controller that runs a build.
func TestHeartbeatCarriesEachPollResultOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var polls atomic.Int32
	var recovered atomic.Bool
	agent, beats := gaugeAgent(ctx, t, func(w http.ResponseWriter, _ *http.Request) {
		idle := map[string]int{"last_event_unix": 1719000100}
		switch {
		case recovered.Load():
			idle["running_builds"] = 1
		case polls.Add(1) > 1:
			http.Error(w, "too busy", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "idle": idle})
	})
	go agent.startActivityPoller(ctx)
	go agent.sendHeartbeats(ctx)

	hb := nextBeat(ctx, t, beats)
	for hb.Idle == nil {
		hb = nextBeat(ctx, t, beats)
	}
	if hb.Idle.LastEventUnix != 1719000100 || hb.Idle.RunningBuilds != 0 {
		t.Fatalf("Idle = %+v, want the gauges of the first poll", hb.Idle)
	}
	for range 3 {
		if hb = nextBeat(ctx, t, beats); hb.Idle != nil {
			t.Fatalf("Idle = %+v after the poll result was sent, want nil", hb.Idle)
		}
	}
	recovered.Store(true)
	for hb.Idle == nil {
		hb = nextBeat(ctx, t, beats)
	}
	if hb.Idle.RunningBuilds != 1 {
		t.Fatalf("RunningBuilds = %d after the poll works again, want 1", hb.Idle.RunningBuilds)
	}
}

// TestNewSessionDropsUnsentGauges pins that a poll result that an earlier
// session did not send is not sent by the next session.
func TestNewSessionDropsUnsentGauges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	polled := make(chan struct{}, 1)
	agent, beats := gaugeAgent(ctx, t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case polled <- struct{}{}:
		default:
		}
		http.Error(w, "too busy", http.StatusNotFound)
	})
	agent.idleGauges.Store(&mitev1.IdleGauges{LastEventUnix: 1719000100})
	go agent.startActivityPoller(ctx)
	select {
	case <-polled:
	case <-ctx.Done():
		t.Fatal("no poll before the deadline")
	}
	go agent.sendHeartbeats(ctx)
	for range 2 {
		if hb := nextBeat(ctx, t, beats); hb.Idle != nil {
			t.Fatalf("Idle = %+v, want nil: the gauges are of an earlier session", hb.Idle)
		}
	}
}

// --- 3.2 REPLAY_WEBHOOK handler tests ---

// testReplayStream creates a mock stream that captures a single CommandResult.
func testReplayStream(t *testing.T) (*concurrentSendStream, *atomic.Pointer[mitev1.CommandResult]) {
	t.Helper()
	var captured atomic.Pointer[mitev1.CommandResult]
	stream := &concurrentSendStream{}
	stream.sendFn = func(m *mitev1.MiteMessage) error {
		if cr := m.GetCommandResult(); cr != nil {
			captured.Store(cr)
		}
		return nil
	}
	stream.recvFn = func() (*mitev1.OperatorMessage, error) {
		<-time.After(200 * time.Millisecond)
		return nil, context.DeadlineExceeded
	}
	return stream, &captured
}

// startLocalJenkins serves h as the local Jenkins of one test and returns
// its base URL. Set that URL on Agent.localJenkinsURL. The server listens
// on a free port, so no other test or process can reach it. Its Close
// also closes the idle connections of http.DefaultTransport, so a later
// test cannot reuse a connection to this closed server.
func startLocalJenkins(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestLocalJenkinsBaseDefaultsToTheLocalJenkins proves that an agent with
// no override posts its loopback calls to the Jenkins in its own pod.
func TestLocalJenkinsBaseDefaultsToTheLocalJenkins(t *testing.T) {
	agent := mustNewAgent(t, Config{})
	if got := agent.localJenkinsBase(); got != "http://localhost:8080" {
		t.Errorf("localJenkinsBase() = %q, want http://localhost:8080", got)
	}
	agent.localJenkinsURL = "http://127.0.0.1:1234"
	if got := agent.localJenkinsBase(); got != "http://127.0.0.1:1234" {
		t.Errorf("localJenkinsBase() = %q, want the override http://127.0.0.1:1234", got)
	}
}

const replayCmdID = "replay-test-001"

// TestReplayWebhook200 verifies that replaying to a listening upstream
// returns a success result carrying the HTTP status code.
func TestReplayWebhook200(t *testing.T) {
	jenkinsURL := startLocalJenkins(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the request structure.
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/github-webhook/" {
			t.Errorf("expected /github-webhook/, got %s", r.URL.Path)
		}
		if r.URL.RawQuery != "test=1" {
			t.Errorf("expected query test=1, got %s", r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Custom") != "val" {
			t.Errorf("X-Custom = %q, want val", r.Header.Get("X-Custom"))
		}
		w.WriteHeader(http.StatusOK)
	}))

	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	agent.localJenkinsURL = jenkinsURL
	setTestStream(agent, stream)
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	// The items gate is open, so the replay posts at once.
	agent.markItemsApplied()

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "github-webhook/",
			Query:      "test=1",
			Headers:    map[string]string{"X-Custom": "val"},
			Body:       []byte("payload-body"),
			DeliveryId: "delivery-200",
		},
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	if !result.Success {
		t.Errorf("expected success for upstream 200, got error: %s", result.Error)
	}
	if result.HttpStatus != 200 {
		t.Errorf("expected HttpStatus=200, got %d", result.HttpStatus)
	}
	if result.Error != "" {
		t.Errorf("expected empty Error on success, got: %q", result.Error)
	}
}

// TestReplayWebhookSetsDeliveryHeaderAfterOverwritingForgery asserts task
// 11.2b: the mite sets X-Varroa-Delivery from payload.DeliveryId after it
// copies the envelope's own headers, so a forged inbound X-Varroa-Delivery
// header inside payload.Headers cannot survive the replay.
func TestReplayWebhookSetsDeliveryHeaderAfterOverwritingForgery(t *testing.T) {
	var gotDelivery string
	jenkinsURL := startLocalJenkins(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDelivery = r.Header.Get("X-Varroa-Delivery")
		w.WriteHeader(http.StatusOK)
	}))

	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	agent.localJenkinsURL = jenkinsURL
	setTestStream(agent, stream)
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	// The items gate is open, so the replay posts at once.
	agent.markItemsApplied()

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path: "github-webhook/",
			// A forged inbound header under the same name the buffered
			// envelope carries. It must not survive.
			Headers:    map[string]string{"X-Varroa-Delivery": "forged"},
			Body:       []byte("payload-body"),
			DeliveryId: "github:8f2c-real",
		},
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil || !result.Success {
		t.Fatalf("expected a successful replay, got %+v", result)
	}
	if gotDelivery != "github:8f2c-real" {
		t.Errorf("X-Varroa-Delivery = %q, want the overwrite github:8f2c-real, not the forged value", gotDelivery)
	}
}

// TestReplayWebhookSkipsDeliveryHeaderWhenEmpty asserts task 11.2b's other
// half: an empty payload.DeliveryId sets no X-Varroa-Delivery header at
// all.
func TestReplayWebhookSkipsDeliveryHeaderWhenEmpty(t *testing.T) {
	var sawHeader bool
	jenkinsURL := startLocalJenkins(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawHeader = r.Header["X-Varroa-Delivery"]
		w.WriteHeader(http.StatusOK)
	}))

	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	agent.localJenkinsURL = jenkinsURL
	setTestStream(agent, stream)
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	// The items gate is open, so the replay posts at once.
	agent.markItemsApplied()

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path: "github-webhook/",
			Body: []byte("payload-body"),
			// DeliveryId left empty.
		},
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil || !result.Success {
		t.Fatalf("expected a successful replay, got %+v", result)
	}
	if sawHeader {
		t.Error("X-Varroa-Delivery header was set despite an empty delivery id")
	}
}

// TestReplayWebhookAllowlist verifies that the handler checks the path
// allowlist: allowlisted paths proceed, non-allowlisted paths are
// rejected without any HTTP call.
func TestReplayWebhookAllowlist(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantOK  bool
		wantErr string // non-empty: error must contain this
	}{
		{name: "github-webhook slash", path: "github-webhook/", wantOK: true},
		{name: "generic-webhook-trigger invoke", path: "generic-webhook-trigger/invoke", wantOK: true},
		{name: "github-webhook with suffix", path: "github-webhook/something", wantOK: true},
		{name: "gitea-webhook post", path: "gitea-webhook/post", wantOK: true},
		{name: "arbitrary path", path: "anything-else", wantOK: false, wantErr: "not allowlisted"},
		{name: "path traversal", path: "../etc/passwd", wantOK: false, wantErr: "not allowlisted"},
		{name: "empty path", path: "", wantOK: false, wantErr: "not allowlisted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream, captured := testReplayStream(t)
			agent := mustNewAgent(t, Config{
				ControllerName: "test",
				Namespace:      "ns",
				JenkinsURL:     "http://localhost:1",
			})
			agent.Logger = slog.Default()
			agent.localJenkinsURL = "http://localhost:1"
			setTestStream(agent, stream)
			// A generic trigger waits for the items gate. Open it, so the
			// allowlist check is the only thing under test.
			agent.markItemsApplied()
			// Token is required for allowlisted paths to avoid
			// connection-refused masking the allowlist check.
			agent.jenkinsTokenMu.Lock()
			agent.jenkinsToken = "test-token"
			agent.jenkinsTokenMu.Unlock()

			cmd := &mitev1.ImperativeCommand{
				CommandId: replayCmdID,
				Type:      mitev1.CommandTypeReplayWebhook,
				ReplayWebhook: &mitev1.ReplayWebhookPayload{
					Path:       tt.path,
					Query:      "",
					Headers:    map[string]string{},
					Body:       []byte("test-body"),
					DeliveryId: "delivery-allowlist",
				},
			}

			agent.runCommand(context.Background(), commandWork{
				imperativeCmd: cmd,
				ctx:           context.Background(),
			})

			result := captured.Load()
			if result == nil {
				t.Fatal("expected a CommandResult to be sent")
			}
			if result.CommandId != replayCmdID {
				t.Errorf("CommandId = %q, want %q", result.CommandId, replayCmdID)
			}
			if tt.wantOK {
				if !result.Success {
					// Allowlisted path may still fail with connection refused,
					// but that's a different kind of failure from allowlist rejection.
					// Just verify it's not the "not allowlisted" error.
					if strings.Contains(result.Error, "not allowlisted") {
						t.Errorf("allowlisted path %q was rejected: %s", tt.path, result.Error)
					}
				}
			} else {
				if result.Success {
					t.Errorf("expected failure for non-allowlisted path %q", tt.path)
				}
				if !strings.Contains(result.Error, tt.wantErr) {
					t.Errorf("error = %q, want containing %q", result.Error, tt.wantErr)
				}
			}
		})
	}
}

// TestReplayWebhookConnectionRefused verifies that when the upstream Jenkins
// is not listening, the handler returns a failure result without panicking.
func TestReplayWebhookConnectionRefused(t *testing.T) {
	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	setTestStream(agent, stream)
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	// The items gate is open, so the replay posts at once.
	agent.markItemsApplied()

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "github-webhook/",
			Query:      "test=1",
			Headers:    map[string]string{"X-Test": "value"},
			Body:       []byte("payload"),
			DeliveryId: "delivery-refused",
		},
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	if result.Success {
		t.Errorf("expected failure for connection refused, got success")
	}
	if result.Error == "" {
		t.Error("expected non-empty error for connection refused")
	}
}

// TestReplayWebhookNilPayload verifies that a REPLAY_WEBHOOK command with
// a nil ReplayWebhook payload returns a failure result (not a crash).
func TestReplayWebhookNilPayload(t *testing.T) {
	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	setTestStream(agent, stream)

	cmd := &mitev1.ImperativeCommand{
		CommandId:     replayCmdID,
		Type:          mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: nil,
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	if result.Success {
		t.Errorf("expected failure for nil payload")
	}
	if !strings.Contains(result.Error, "nil") {
		t.Errorf("error should mention nil payload, got: %q", result.Error)
	}
}

// TestReplayWebhookNonAllowlistedRefusedWithoutHTTP ensures that a
// non-allowlisted path is rejected without any HTTP call (the error
// message about allowlist appears, not a connection error).
func TestReplayWebhookNonAllowlistedRefusedWithoutHTTP(t *testing.T) {
	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	setTestStream(agent, stream)
	// No token set — if the handler tried an HTTP call it would get
	// connection refused. But the allowlist check should reject first.

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "not-allowlisted-path",
			Query:      "",
			Headers:    map[string]string{},
			Body:       []byte("body"),
			DeliveryId: "delivery-blocked",
		},
	}

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})

	result := captured.Load()
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	// Must be rejected with "not allowlisted", not a connection error.
	if strings.Contains(result.Error, "connection") || strings.Contains(result.Error, "refused") {
		t.Errorf("non-allowlisted path should be rejected before HTTP call, got: %q", result.Error)
	}
	if !strings.Contains(result.Error, "not allowlisted") {
		t.Errorf("error should say 'not allowlisted', got: %q", result.Error)
	}
}

// TestIsGenericTriggerPath asserts that only the exact invoke path, with at
// most one leading or trailing slash and no query, selects the no-Bearer
// replay. Prefix matches such as "invoker" keep the Bearer.
func TestIsGenericTriggerPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"generic-webhook-trigger/invoke", true},
		{"/generic-webhook-trigger/invoke", true},
		{"generic-webhook-trigger/invoke/", true},
		{"generic-webhook-trigger/invoke?token=t", true},
		{"generic-webhook-trigger/invoker", false},
		{"generic-webhook-trigger/invoke/extra", false},
		{"generic-webhook-trigger/invoke//", false},
		{"github-webhook/", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isGenericTriggerPath(tt.path); got != tt.want {
			t.Errorf("isGenericTriggerPath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

// replayGenericTrigger replays a generic-webhook-trigger payload to a stub
// upstream and returns the headers and query Jenkins saw.
func replayGenericTrigger(t *testing.T, headers map[string]string) (http.Header, string, *mitev1.CommandResult) {
	t.Helper()
	var gotHeader http.Header
	var gotQuery string
	jenkinsURL := startLocalJenkins(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))

	stream, captured := testReplayStream(t)
	agent := mustNewAgent(t, Config{
		ControllerName: "test",
		Namespace:      "ns",
		JenkinsURL:     "http://localhost:1",
	})
	agent.Logger = slog.Default()
	agent.localJenkinsURL = jenkinsURL
	setTestStream(agent, stream)
	agent.markItemsApplied()
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()

	cmd := &mitev1.ImperativeCommand{
		CommandId: replayCmdID,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "generic-webhook-trigger/invoke",
			Query:      "",
			Headers:    headers,
			Body:       []byte("payload-body"),
			DeliveryId: "delivery-gitlab",
		},
	}
	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: cmd,
		ctx:           context.Background(),
	})
	return gotHeader, gotQuery, captured.Load()
}

// TestReplayWebhookGenericTriggerOmitsBearer asserts that a GitLab replay on
// the generic trigger path carries X-Gitlab-Token and no Authorization
// header. The trigger would otherwise read the operator JWT as the job token.
func TestReplayWebhookGenericTriggerOmitsBearer(t *testing.T) {
	gotHeader, gotQuery, result := replayGenericTrigger(t, map[string]string{
		"X-Gitlab-Event": "Push Hook",
		"X-Gitlab-Token": "deploy-token",
	})
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	if !result.Success {
		t.Errorf("expected success for upstream 200, got error: %s", result.Error)
	}
	if v, ok := gotHeader["Authorization"]; ok {
		t.Errorf("Authorization must be absent on the generic trigger path, got %q", v)
	}
	if got := gotHeader.Get("X-Gitlab-Token"); got != "deploy-token" {
		t.Errorf("X-Gitlab-Token = %q, want deploy-token", got)
	}
	if gotQuery != "" {
		t.Errorf("RawQuery = %q, want empty", gotQuery)
	}
}

// TestReplayWebhookGenericTriggerDropsEnvelopeAuthorization asserts that an
// Authorization header a forge sent in the envelope does not reach Jenkins on
// the generic trigger path.
func TestReplayWebhookGenericTriggerDropsEnvelopeAuthorization(t *testing.T) {
	gotHeader, _, result := replayGenericTrigger(t, map[string]string{
		"Authorization":  "Bearer forged",
		"X-Gitlab-Token": "deploy-token",
	})
	if result == nil {
		t.Fatal("expected a CommandResult to be sent")
	}
	if v, ok := gotHeader["Authorization"]; ok {
		t.Errorf("forged Authorization must not reach Jenkins, got %q", v)
	}
}
