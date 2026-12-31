package recordstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// notifyClockStart is the fixed instant every notifier test starts its
// injected clock at, so one case reads the same times as another.
var notifyClockStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// newCaptureNotifier returns a notifier with no connection, a replaced
// send that records every payload, a captured log, and a clock a test
// moves by hand.
func newCaptureNotifier(t *testing.T) (*RunNotifier, *captureSend, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	n := NewRunNotifier(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	n.now = func() time.Time { return notifyClockStart }
	sent := &captureSend{}
	n.send = sent.publish
	return n, sent, &logs
}

// captureSend records the subject and the payload of every publish. It
// guards its own state, because a timer goroutine can publish while the
// test reads.
type captureSend struct {
	mu       sync.Mutex
	subjects []string
	payloads []RunNotification
}

// publish records one send, and fails a decode the test would otherwise
// read as a missing payload.
func (c *captureSend) publish(subject string, data []byte) error {
	var got RunNotification
	if err := json.Unmarshal(data, &got); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subjects = append(c.subjects, subject)
	c.payloads = append(c.payloads, got)
	return nil
}

// count returns how many payloads reached send.
func (c *captureSend) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.payloads)
}

// payload returns the i'th published notification.
func (c *captureSend) payload(i int) RunNotification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.payloads[i]
}

// subject returns the i'th published subject.
func (c *captureSend) subject(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subjects[i]
}

// kinds returns the kind of each published notification, in publish
// order.
func (c *captureSend) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	kinds := make([]string, 0, len(c.payloads))
	for _, p := range c.payloads {
		kinds = append(kinds, p.Kind)
	}
	return kinds
}

// entryCount returns how many runs the notifier still holds.
func entryCount(n *RunNotifier) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.state)
}

// slotCount returns how many run and kind slots the notifier still holds.
func slotCount(n *RunNotifier) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, slots := range n.state {
		count += len(slots)
	}
	return count
}

// flushRun flushes every slot of one run, in kind order, so a caller needs
// no knowledge of the kinds the run used.
func flushRun(n *RunNotifier, runID string) {
	n.mu.Lock()
	kinds := make([]string, 0, len(n.state[runID]))
	for kind := range n.state[runID] {
		kinds = append(kinds, kind)
	}
	n.mu.Unlock()
	slices.Sort(kinds)
	for _, kind := range kinds {
		n.flush(runID, kind)
	}
}

// notifyOne builds a non-terminal notification for one run.
func notifyOne(runID, kind, status string) RunNotification {
	return RunNotification{
		Kind:    kind,
		Cluster: testCluster,
		Tenant:  testTenant,
		JobPath: testJobPath,
		RunID:   runID,
		Status:  status,
	}
}

// TestRunNotifierCoalescesInsideInterval asserts two notifications of one
// slot that arrive inside the interval publish once, and the newest state
// wins.
func TestRunNotifierCoalescesInsideInterval(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	if got := sent.count(); got != 1 {
		t.Fatalf("published %d notifications for the first write, want 1", got)
	}

	n.now = func() time.Time { return notifyClockStart.Add(100 * time.Millisecond) }
	n.Notify(notifyOne("run-1", "run", ""))
	n.Notify(notifyOne("run-1", "run", "QUEUED"))
	if got := sent.count(); got != 1 {
		t.Fatalf("published %d notifications inside the interval, want 1", got)
	}

	n.now = func() time.Time { return notifyClockStart.Add(500 * time.Millisecond) }
	n.flush("run-1", "run")

	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications in total, want 2", got)
	}
	held := sent.payload(1)
	if held.Status != "QUEUED" {
		t.Fatalf("published status = %q, want QUEUED (the newest state)", held.Status)
	}
	if held.Seq != 2 {
		t.Fatalf("published seq = %d, want 2", held.Seq)
	}
	if want := notifyClockStart.Add(500 * time.Millisecond); !held.At.Equal(want) {
		t.Fatalf("published at = %s, want %s", held.At, want)
	}
	if want := bus.RunNotifySubject(testCluster, testTenant); sent.subject(1) != want {
		t.Fatalf("published subject = %q, want %q", sent.subject(1), want)
	}

	n.flush("run-1", "run")
	if got := sent.count(); got != 2 {
		t.Fatalf("a second flush published %d notifications in total, want 2", got)
	}
}

// TestRunNotifierTerminalPublishesAtOnce asserts a terminal notification
// publishes at once, and drops the state held for its run of every kind.
func TestRunNotifierTerminalPublishesAtOnce(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	n.Notify(notifyOne("run-1", "stage", ""))
	n.now = func() time.Time { return notifyClockStart.Add(100 * time.Millisecond) }
	n.Notify(notifyOne("run-1", "run", ""))
	n.Notify(notifyOne("run-1", "stage", ""))
	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications before the terminal write, want 2", got)
	}

	n.Notify(RunNotification{
		Kind:    "run",
		Cluster: testCluster,
		Tenant:  testTenant,
		JobPath: testJobPath,
		RunID:   "run-1",
		Status:  "COMPLETED",
		Result:  "SUCCESS",
	})

	if got := sent.count(); got != 3 {
		t.Fatalf("published %d notifications after the terminal write, want 3", got)
	}
	if got := sent.payload(2); got.Status != "COMPLETED" || got.Result != "SUCCESS" {
		t.Fatalf("published %+v, want a COMPLETED/SUCCESS notification", got)
	}
	if got := entryCount(n); got != 0 {
		t.Fatalf("held %d entries after the terminal write, want 0", got)
	}

	n.flush("run-1", "run")
	n.flush("run-1", "stage")
	if got := sent.count(); got != 3 {
		t.Fatalf("flush after the terminal write published %d notifications in total, want 3", got)
	}
}

// TestRunNotifierKeepsAHeldRunFrame asserts a notification of another kind
// never replaces a held run notification, so the run change reaches a
// reader that drops the other kind.
func TestRunNotifierKeepsAHeldRunFrame(t *testing.T) {
	for _, kind := range []string{"stage", "lock", "input", "wait"} {
		t.Run(kind, func(t *testing.T) {
			n, sent, _ := newCaptureNotifier(t)
			defer n.Close()

			n.Notify(notifyOne("run-1", "run", "QUEUED"))
			n.now = func() time.Time { return notifyClockStart.Add(100 * time.Millisecond) }
			n.Notify(notifyOne("run-1", "run", "RUNNING"))
			n.Notify(notifyOne("run-1", kind, ""))
			n.Notify(notifyOne("run-1", kind, ""))
			if got := sent.count(); got != 2 {
				t.Fatalf("published %d notifications inside the interval, want 2", got)
			}
			if got := sent.payload(1).Kind; got != kind {
				t.Fatalf("published kind = %q, want %q", got, kind)
			}

			n.now = func() time.Time { return notifyClockStart.Add(500 * time.Millisecond) }
			n.flush("run-1", "run")
			if got := sent.count(); got != 3 {
				t.Fatalf("published %d notifications after the run flush, want 3", got)
			}
			if got := sent.payload(2); got.Kind != "run" || got.Status != "RUNNING" {
				t.Fatalf("held run frame = %s/%q, want run/RUNNING", got.Kind, got.Status)
			}

			n.flush("run-1", kind)
			if got := sent.count(); got != 4 {
				t.Fatalf("published %d notifications after the %s flush, want 4", got, kind)
			}
			if got := sent.payload(3).Kind; got != kind {
				t.Fatalf("held kind = %q, want %q", got, kind)
			}
		})
	}
}

// TestRunNotifierRunFrameKeepsAHeldStageFrame asserts a run notification
// never replaces a held stage notification.
func TestRunNotifierRunFrameKeepsAHeldStageFrame(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "stage", ""))
	n.now = func() time.Time { return notifyClockStart.Add(100 * time.Millisecond) }
	n.Notify(notifyOne("run-1", "stage", ""))
	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications inside the interval, want 2", got)
	}

	n.now = func() time.Time { return notifyClockStart.Add(500 * time.Millisecond) }
	n.flush("run-1", "stage")
	if got := sent.count(); got != 3 {
		t.Fatalf("published %d notifications after the stage flush, want 3", got)
	}
	if got := sent.payload(2).Kind; got != "stage" {
		t.Fatalf("held kind = %q, want stage", got)
	}
}

// TestRunNotifierCoalescesAStageBurst asserts a burst of stage writes
// inside one interval publishes one notification at the interval's end.
func TestRunNotifierCoalescesAStageBurst(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "stage", ""))
	for i := 1; i <= 9; i++ {
		n.now = func() time.Time { return notifyClockStart.Add(time.Duration(i) * 40 * time.Millisecond) }
		n.Notify(notifyOne("run-1", "stage", ""))
	}
	if got := sent.count(); got != 1 {
		t.Fatalf("published %d notifications for the burst, want 1", got)
	}

	n.now = func() time.Time { return notifyClockStart.Add(500 * time.Millisecond) }
	n.flush("run-1", "stage")
	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications in total, want 2", got)
	}
	if got := sent.payload(1); got.Kind != "stage" || got.Seq != 2 {
		t.Fatalf("published %s with seq %d, want stage with seq 2", got.Kind, got.Seq)
	}
	if got := slotCount(n); got != 1 {
		t.Fatalf("held %d slots after the flush, want 1", got)
	}
}

// TestRunNotifierSweepDeletesEachIdleKind asserts the sweep deletes an
// idle slot of one kind, and keeps the run while another slot remains.
func TestRunNotifierSweepDeletesEachIdleKind(t *testing.T) {
	n, _, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	n.now = func() time.Time { return notifyClockStart.Add(4 * time.Minute) }
	n.Notify(notifyOne("run-1", "stage", ""))
	if got := slotCount(n); got != 2 {
		t.Fatalf("held %d slots, want 2", got)
	}

	n.sweep(notifyClockStart.Add(runNotifyIdle + time.Second))
	if got := slotCount(n); got != 1 {
		t.Fatalf("held %d slots after the first sweep, want 1", got)
	}
	if got := entryCount(n); got != 1 {
		t.Fatalf("held %d runs after the first sweep, want 1", got)
	}

	n.sweep(notifyClockStart.Add(4*time.Minute + runNotifyIdle + time.Second))
	if got := entryCount(n); got != 0 {
		t.Fatalf("held %d runs after the second sweep, want 0", got)
	}
}

// TestRunNotifierTimerFlushesEachKind asserts the timer of each slot
// publishes that slot's held notification, without a direct flush.
func TestRunNotifierTimerFlushesEachKind(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()
	n.interval = 20 * time.Millisecond

	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	n.Notify(notifyOne("run-1", "stage", ""))
	n.Notify(notifyOne("run-1", "run", ""))
	n.Notify(notifyOne("run-1", "stage", ""))
	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications before the timers, want 2", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for sent.count() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := sent.count(); got != 4 {
		t.Fatalf("published %d notifications after the timers, want 4", got)
	}
	kinds := []string{sent.payload(2).Kind, sent.payload(3).Kind}
	slices.Sort(kinds)
	if want := []string{"run", "stage"}; !slices.Equal(kinds, want) {
		t.Fatalf("timer kinds = %v, want %v", kinds, want)
	}
}

// TestRunNotifierEntryLife asserts the sweep deletes an idle entry, and
// Close publishes a held notification.
func TestRunNotifierEntryLife(t *testing.T) {
	t.Run("sweep deletes an idle entry", func(t *testing.T) {
		n, sent, _ := newCaptureNotifier(t)
		defer n.Close()

		n.Notify(notifyOne("run-1", "run", "RUNNING"))
		if got := entryCount(n); got != 1 {
			t.Fatalf("held %d entries after one write, want 1", got)
		}

		n.sweep(notifyClockStart.Add(runNotifyIdle + time.Second))
		if got := entryCount(n); got != 0 {
			t.Fatalf("held %d entries after an idle sweep, want 0", got)
		}

		// The forgotten entry leaves no stale send time behind: the next
		// write publishes at once.
		n.Notify(notifyOne("run-1", "run", "QUEUED"))
		if got := sent.count(); got != 2 {
			t.Fatalf("published %d notifications in total, want 2", got)
		}
	})

	t.Run("close publishes the held notification of every kind", func(t *testing.T) {
		n, sent, _ := newCaptureNotifier(t)

		n.Notify(notifyOne("run-1", "run", "RUNNING"))
		n.Notify(notifyOne("run-1", "stage", ""))
		n.now = func() time.Time { return notifyClockStart.Add(100 * time.Millisecond) }
		n.Notify(notifyOne("run-1", "run", "QUEUED"))
		n.Notify(notifyOne("run-1", "stage", ""))
		if got := sent.count(); got != 2 {
			t.Fatalf("published %d notifications before Close, want 2", got)
		}

		n.Close()
		if got := sent.count(); got != 4 {
			t.Fatalf("published %d notifications after Close, want 4", got)
		}
		kinds := []string{sent.payload(2).Kind, sent.payload(3).Kind}
		slices.Sort(kinds)
		if want := []string{"run", "stage"}; !slices.Equal(kinds, want) {
			t.Fatalf("published kinds = %v, want %v", kinds, want)
		}
		if got := entryCount(n); got != 0 {
			t.Fatalf("held %d entries after Close, want 0", got)
		}

		flushRun(n, "run-1")
		if got := sent.count(); got != 4 {
			t.Fatalf("flush after Close published %d notifications in total, want 4", got)
		}
	})
}

// TestNotificationForMapsEveryKind asserts the notification builder maps
// every ingest kind, and answers false for each kind that publishes
// nothing for a zero ApplyResult. The cases must hold every kind that
// ingestKinds lists, so a new kind fails here until it has a case.
func TestNotificationForMapsEveryKind(t *testing.T) {
	buildNumber := int64(42)
	success := "SUCCESS"
	cases := []struct {
		kind       string
		payload    any
		wantKind   string
		wantStatus string
		wantResult string
		wantBuild  int64
		wantOK     bool
	}{
		{KindRunStarted, RunStartedPayload{BuildNumber: &buildNumber}, "run", "RUNNING", "", 42, true},
		// A zero ApplyResult is a foreign completion, which carries the
		// identity alone. TestNotificationForRunCompleted holds the owner
		// cases.
		{KindRunCompleted, RunCompletedPayload{Result: &success}, "run", "", "", 0, true},
		{KindRunStage, RunStagePayload{StageID: "node-1", Name: "Build", NodeType: "stage", Status: "IN_PROGRESS"}, "stage", "", "", 0, true},
		{KindRunHeartbeat, map[string]any{"build_number": 7}, "run", "", "", 0, true},
		{KindRunLog, map[string]any{"build_number": 7}, "run", "", "", 0, true},
		{KindRunChanges, map[string]any{"build_number": 7}, "run", "", "", 0, true},
		{KindRunTests, map[string]any{"build_number": 7}, "run", "", "", 0, true},
		{KindRunQuality, map[string]any{"build_number": 7}, "run", "", "", 0, true},
		{KindRunState, map[string]any{"build_number": 7}, "", "", "", 0, false},
		// A zero ApplyResult is a resume failure that changed no row,
		// which publishes nothing. TestNotificationForResumeFailed holds
		// the cleared case.
		{KindRunResumeFailed, RunResumeFailedPayload{Instance: "pod-a", ReasonCode: "RESUME_FAILED"}, "", "", "", 0, false},
		// A zero ApplyResult is a skipped refusal notice, which publishes
		// nothing. The stored case follows the table.
		{KindRunCommandRefused, RunCommandRefusedPayload{Command: RefusedCommandCancel}, "", "", "", 0, false},
		// A zero ApplyResult is a queued cancel the guard skipped, which
		// publishes nothing. The stored case follows the table.
		{KindRunCancelled, RunCancelledPayload{Actor: "alice"}, "", "", "", 0, false},
		{KindRunSource, RunSourcePayload{Seq: 0}, "run", "", "", 0, true},
		{KindRunProvenance, RunProvenancePayload{BuildClass: "fork", RevisionDecision: "none"}, "", "", "", 0, false},
		{KindRunInput, RunInputPayload{Seq: inputSeqPtr(3), Inputs: runInputSet("input-1")}, "input", "", "", 0, true},
		// A zero ApplyResult is a skipped trigger write, which publishes
		// nothing. TestNotificationForTriggerKinds holds the stored cases.
		{KindRunTriggerAccepted, map[string]any{}, "", "", "", 0, false},
		{KindRunTriggerFailed, map[string]any{}, "", "", "", 0, false},
		{KindRunArtifacts, map[string]any{}, "", "", "", 0, false},
		{KindJobSchedules, map[string]any{}, "", "", "", 0, false},
		{KindJobBranches, map[string]any{}, "", "", "", 0, false},
	}

	covered := make(map[string]bool, len(cases))
	for _, tc := range cases {
		covered[tc.kind] = true
	}
	for kind := range ingestKinds {
		if !covered[kind] {
			t.Errorf("no case for ingest kind %q", kind)
		}
	}

	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			runID := uuid.MustParse(newTestUUIDv7String())
			env := newTestEnvelope(t, runID, "manual:notify-"+tc.kind, tc.kind, tc.payload)

			got, ok := notificationFor(env, ApplyResult{})
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				if got != (RunNotification{}) {
					t.Fatalf("notification = %+v, want the zero value", got)
				}
				return
			}
			if got.Kind != tc.wantKind || got.Status != tc.wantStatus || got.Result != tc.wantResult {
				t.Fatalf("got %s/%q/%q, want %s/%q/%q",
					got.Kind, got.Status, got.Result, tc.wantKind, tc.wantStatus, tc.wantResult)
			}
			if got.BuildNumber != tc.wantBuild {
				t.Fatalf("build number = %d, want %d", got.BuildNumber, tc.wantBuild)
			}
			if got.Cluster != testCluster || got.Tenant != testTenant || got.JobPath != testJobPath {
				t.Fatalf("coordinates = %s/%s/%s, want %s/%s/%s",
					got.Cluster, got.Tenant, got.JobPath, testCluster, testTenant, testJobPath)
			}
			if got.RunID != env.RunID {
				t.Fatalf("run id = %q, want %q", got.RunID, env.RunID)
			}
		})
	}

	// A superseded start wrote no row, so it publishes nothing.
	superseded := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
		"manual:notify-superseded", KindRunStarted, RunStartedPayload{BuildNumber: &buildNumber})
	if _, ok := notificationFor(superseded, ApplyResult{SupersededStart: true}); ok {
		t.Fatal("notificationFor reported a superseded run.started, want no notification")
	}

	// A refused run.input write changed no stored set, so it publishes
	// nothing.
	refused := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
		"manual:notify-input-refused", KindRunInput,
		RunInputPayload{Seq: inputSeqPtr(1), Inputs: runInputSet("input-1")})
	if _, ok := notificationFor(refused, ApplyResult{RefusedInput: true}); ok {
		t.Fatal("notificationFor reported a refused run.input, want no notification")
	}

	// A stored refusal notice changes the run detail, so an open build
	// page refetches it.
	notice := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
		"manual:notify-command-refused", KindRunCommandRefused,
		RunCommandRefusedPayload{Command: RefusedCommandCancel})
	got, ok := notificationFor(notice, ApplyResult{CommandRefusedStored: true})
	if !ok || got.Kind != "run" || got.Status != "" || got.RunID != notice.RunID {
		t.Fatalf("stored run.command_refused = %+v, %v; want one run notification", got, ok)
	}

	// A stored queued cancel ends the run, so it carries the terminal hint.
	cancelled := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
		"manual:notify-cancelled", KindRunCancelled, RunCancelledPayload{Actor: "alice"})
	got, ok = notificationFor(cancelled, ApplyResult{RunCancelledStored: true})
	if !ok || got.Kind != "run" || got.Status != StatusCompleted || got.Result != "ABORTED" ||
		got.RunID != cancelled.RunID {
		t.Fatalf("stored run.cancelled = %+v, %v; want one COMPLETED ABORTED run notification", got, ok)
	}
}

// TestNotificationForResumeFailed asserts a run.resume_failed envelope
// publishes one run notification only when its write cleared the
// dispatch. A held code and a guard that matched no row change no stored
// value, so each publishes nothing.
func TestNotificationForResumeFailed(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		res    ApplyResult
		wantOK bool
	}{
		{
			name:   "a cleared dispatch publishes",
			code:   "RESUME_FAILED",
			res:    ApplyResult{ResumeFailedCleared: true, ResumeFailedReason: "RESUME_FAILED", ResumeFailedInstance: "pod-a"},
			wantOK: true,
		},
		{
			name:   "a guard that matched no row publishes nothing",
			code:   "RESUME_FAILED",
			res:    ApplyResult{ResumeFailedReason: "RESUME_FAILED", ResumeFailedInstance: "pod-a"},
			wantOK: false,
		},
		{
			name:   "a held code publishes nothing",
			code:   "RESUME_LOAD_FAILED",
			res:    ApplyResult{ResumeFailedReason: "RESUME_LOAD_FAILED", ResumeFailedInstance: "pod-a"},
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
				"manual:notify-resume-failed", KindRunResumeFailed,
				RunResumeFailedPayload{Instance: "pod-a", ReasonCode: tc.code})

			got, ok := notificationFor(env, tc.res)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				if got != (RunNotification{}) {
					t.Fatalf("notification = %+v, want the zero value", got)
				}
				return
			}
			if got.Kind != "run" || got.Status != "" || got.Result != "" || got.BuildNumber != 0 {
				t.Fatalf("got %+v, want one run notification with no status, result, or build number", got)
			}
			if got.RunID != env.RunID || got.Cluster != testCluster || got.Tenant != testTenant || got.JobPath != testJobPath {
				t.Fatalf("got %+v, want the envelope's run and coordinates", got)
			}
		})
	}
}

// TestNotificationForRunCompleted asserts a run.completed envelope publishes
// a terminal hint only for the owner's write. A foreign write changes no
// terminal column, so its run notification carries the identity alone.
func TestNotificationForRunCompleted(t *testing.T) {
	success := "SUCCESS"
	cases := []struct {
		name         string
		payload      RunCompletedPayload
		res          ApplyResult
		wantStatus   string
		wantResult   string
		wantTerminal bool
	}{
		{
			name:         "an owner write publishes the result",
			payload:      RunCompletedPayload{Result: &success},
			res:          ApplyResult{CompletedOwner: true},
			wantStatus:   "COMPLETED",
			wantResult:   "SUCCESS",
			wantTerminal: true,
		},
		{
			name:         "an owner write with no result publishes the status",
			payload:      RunCompletedPayload{},
			res:          ApplyResult{CompletedOwner: true},
			wantStatus:   "COMPLETED",
			wantTerminal: true,
		},
		{
			name:         "an owner write on a duplicate row publishes DUPLICATE and the result",
			payload:      RunCompletedPayload{Result: &success},
			res:          ApplyResult{CompletedOwner: true, RunDuplicate: true},
			wantStatus:   StatusDuplicate,
			wantResult:   "SUCCESS",
			wantTerminal: true,
		},
		{
			name:    "a foreign write publishes the identity alone",
			payload: RunCompletedPayload{Result: &success},
			res:     ApplyResult{},
		},
		{
			name:    "a foreign write on a duplicate row publishes the identity alone",
			payload: RunCompletedPayload{Result: &success},
			res:     ApplyResult{RunDuplicate: true},
		},
		{
			name:    "a foreign write with no result publishes the identity alone",
			payload: RunCompletedPayload{},
			res:     ApplyResult{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
				"manual:notify-run-completed", KindRunCompleted, tc.payload)

			got, ok := notificationFor(env, tc.res)
			if !ok {
				t.Fatal("ok = false, want one run notification")
			}
			if got.Kind != "run" || got.Status != tc.wantStatus || got.Result != tc.wantResult || got.BuildNumber != 0 {
				t.Fatalf("got %s/%q/%q/%d, want run/%q/%q/0",
					got.Kind, got.Status, got.Result, got.BuildNumber, tc.wantStatus, tc.wantResult)
			}
			if terminal := isTerminalNotification(got); terminal != tc.wantTerminal {
				t.Fatalf("terminal = %v, want %v", terminal, tc.wantTerminal)
			}
			if got.RunID != env.RunID || got.Cluster != testCluster || got.Tenant != testTenant || got.JobPath != testJobPath {
				t.Fatalf("got %+v, want the envelope's run and coordinates", got)
			}
		})
	}
}

// TestNotificationForRunStartedDuplicate asserts a run.started write that
// leaves its own run DUPLICATE publishes that status with the build
// number, and that the notification is terminal.
func TestNotificationForRunStartedDuplicate(t *testing.T) {
	buildNumber := int64(42)
	env := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
		"manual:notify-started-duplicate", KindRunStarted, RunStartedPayload{BuildNumber: &buildNumber})

	got, ok := notificationFor(env, ApplyResult{RunDuplicate: true})
	if !ok {
		t.Fatal("ok = false, want one run notification")
	}
	if got.Kind != "run" || got.Status != StatusDuplicate || got.Result != "" || got.BuildNumber != buildNumber {
		t.Fatalf("got %s/%q/%q/%d, want run/%q/\"\"/%d",
			got.Kind, got.Status, got.Result, got.BuildNumber, StatusDuplicate, buildNumber)
	}
	if !isTerminalNotification(got) {
		t.Fatalf("got %+v, want a terminal notification", got)
	}
	if got.RunID != env.RunID || got.Cluster != testCluster || got.Tenant != testTenant || got.JobPath != testJobPath {
		t.Fatalf("got %+v, want the envelope's run and coordinates", got)
	}
}

// TestRunNotifierDuplicatePublishesAtOnce asserts a DUPLICATE notification
// is terminal: it publishes at once and drops the held state of its run.
func TestRunNotifierDuplicatePublishesAtOnce(t *testing.T) {
	n, sent, _ := newCaptureNotifier(t)
	defer n.Close()

	n.Notify(notifyOne("run-1", "run", "QUEUED"))
	n.Notify(notifyOne("run-1", "stage", ""))
	n.Notify(notifyOne("run-1", "stage", ""))
	if got := sent.count(); got != 2 {
		t.Fatalf("published %d notifications before the mark, want 2", got)
	}

	n.Notify(duplicateNotification(testCluster, testTenant, testJobPath, "run-1"))
	if got := sent.count(); got != 3 {
		t.Fatalf("published %d notifications after the mark, want 3", got)
	}
	if got := sent.payload(2); got.Status != StatusDuplicate || got.Result != "" || got.Kind != "run" {
		t.Fatalf("published %+v, want a run/DUPLICATE notification", got)
	}
	if got := entryCount(n); got != 0 {
		t.Fatalf("held %d entries after the mark, want 0", got)
	}
}

// TestNotificationForTriggerKinds asserts a run.trigger_accepted or a
// run.trigger_failed envelope publishes one run notification only when its
// write stored a row. A skipped write changed no stored value, so it
// publishes nothing.
func TestNotificationForTriggerKinds(t *testing.T) {
	cases := []struct {
		name       string
		kind       string
		res        ApplyResult
		wantOK     bool
		wantStatus string
		wantResult string
	}{
		{
			name:       "a stored accept publishes a queued run",
			kind:       KindRunTriggerAccepted,
			res:        ApplyResult{TriggerAcceptedStored: true},
			wantOK:     true,
			wantStatus: "QUEUED",
		},
		{
			name:       "a stored accept of a taken key publishes a duplicate run",
			kind:       KindRunTriggerAccepted,
			res:        ApplyResult{TriggerAcceptedStored: true, RunDuplicate: true},
			wantOK:     true,
			wantStatus: StatusDuplicate,
		},
		{
			name: "a skipped accept publishes nothing",
			kind: KindRunTriggerAccepted,
			res:  ApplyResult{},
		},
		{
			name:       "a stored failure publishes a completed run",
			kind:       KindRunTriggerFailed,
			res:        ApplyResult{TriggerFailedReason: "JOB_NOT_FOUND", TriggerFailedStored: true},
			wantOK:     true,
			wantStatus: "COMPLETED",
			wantResult: "TRIGGER_FAILED",
		},
		{
			name: "a skipped failure publishes nothing",
			kind: KindRunTriggerFailed,
			res:  ApplyResult{TriggerFailedReason: "JOB_NOT_FOUND"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvelope(t, uuid.MustParse(newTestUUIDv7String()),
				"manual:notify-"+tc.kind, tc.kind, map[string]any{})

			got, ok := notificationFor(env, tc.res)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				if got != (RunNotification{}) {
					t.Fatalf("notification = %+v, want the zero value", got)
				}
				return
			}
			if got.Kind != "run" || got.Status != tc.wantStatus || got.Result != tc.wantResult || got.BuildNumber != 0 {
				t.Fatalf("got %s/%q/%q/%d, want run/%q/%q/0",
					got.Kind, got.Status, got.Result, got.BuildNumber, tc.wantStatus, tc.wantResult)
			}
			if got.RunID != env.RunID || got.Cluster != testCluster || got.Tenant != testTenant || got.JobPath != testJobPath {
				t.Fatalf("got %+v, want the envelope's run and coordinates", got)
			}
		})
	}
}

// TestRunNotifierDropsUnusableSubjectToken asserts a notification whose
// cluster or tenant holds a character NATS refuses publishes nothing and
// logs the drop.
func TestRunNotifierDropsUnusableSubjectToken(t *testing.T) {
	n, sent, logs := newCaptureNotifier(t)
	defer n.Close()

	bad := []struct {
		runID, cluster, tenant string
	}{
		{"run-1", testCluster, testTenant + ">"},
		{"run-2", testCluster, testTenant + " tenant"},
		{"run-3", testCluster, "*"},
		{"run-4", testCluster + ">", testTenant},
		{"run-5", "core tenant", testTenant},
	}
	for _, tc := range bad {
		notify := notifyOne(tc.runID, "run", "RUNNING")
		notify.Cluster = tc.cluster
		notify.Tenant = tc.tenant
		n.Notify(notify)
	}
	if got := sent.count(); got != 0 {
		t.Fatalf("published %d notifications with an unusable subject token, want 0", got)
	}
	if got := strings.Count(logs.String(), "dropping run notification with an unusable subject token"); got != len(bad) {
		t.Fatalf("logged %d drops, want %d\n%s", got, len(bad), logs.String())
	}

	// A held notification meets the same drop when its run's interval ends.
	held := notifyOne("run-1", "run", "QUEUED")
	held.Tenant = testTenant + ">"
	n.Notify(held)
	n.flush("run-1", "run")
	if got := sent.count(); got != 0 {
		t.Fatalf("flushing a held notification published %d payloads, want 0", got)
	}
	if got := strings.Count(logs.String(), "dropping run notification with an unusable subject token"); got != len(bad)+1 {
		t.Fatalf("logged %d drops after the flush, want %d\n%s", got, len(bad)+1, logs.String())
	}
}

// TestRunNotifierDropsEmptySubjectToken asserts a notification whose
// tenant is empty publishes nothing and logs one drop.
func TestRunNotifierDropsEmptySubjectToken(t *testing.T) {
	n, sent, logs := newCaptureNotifier(t)
	defer n.Close()

	notify := notifyOne("run-1", "run", "RUNNING")
	notify.Tenant = ""
	n.Notify(notify)

	if got := sent.count(); got != 0 {
		t.Fatalf("published %d notifications with an empty tenant, want 0", got)
	}
	if got := strings.Count(logs.String(), "dropping run notification with an unusable subject token"); got != 1 {
		t.Fatalf("logged %d drops, want 1\n%s", got, logs.String())
	}
}

// TestRunNotifierLogsFailedSendAndKeepsWorking asserts a failed publish
// logs one line and leaves the notifier able to publish the next
// notification.
func TestRunNotifierLogsFailedSendAndKeepsWorking(t *testing.T) {
	var logs bytes.Buffer
	n := NewRunNotifier(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	n.now = func() time.Time { return notifyClockStart }
	defer n.Close()

	calls := 0
	n.send = func(string, []byte) error {
		calls++
		if calls == 1 {
			return errors.New("bus down")
		}
		return nil
	}

	n.Notify(notifyOne("run-1", "run", "RUNNING"))
	if got := strings.Count(logs.String(), "publish run notification failed"); got != 1 {
		t.Fatalf("logged %d publish failures, want 1\n%s", got, logs.String())
	}

	n.Notify(notifyOne("run-2", "run", "RUNNING"))
	if calls != 2 {
		t.Fatalf("send calls = %d, want 2 (the notifier must keep working)", calls)
	}
	if got := strings.Count(logs.String(), "publish run notification failed"); got != 1 {
		t.Fatalf("logged %d publish failures after the second write, want 1\n%s", got, logs.String())
	}
}

// TestLockNotificationJSONShape asserts the lock fields reach the wire
// for a lock notification alone, and that a lock notification still
// carries an empty status and result.
func TestLockNotificationJSONShape(t *testing.T) {
	t.Run("a lock notification carries lock_name and state", func(t *testing.T) {
		lockName := testTenant + "/smoke-lock"
		n := lockNotification(testCluster, testTenant, testJobPath, lockName, "run-1", FleetLockStateHeld)
		body := marshalNotification(t, n)

		if got := body["kind"]; got != "lock" {
			t.Errorf("kind = %v, want lock", got)
		}
		if got := body["lock_name"]; got != lockName {
			t.Errorf("lock_name = %v, want %s", got, lockName)
		}
		if got := body["state"]; got != FleetLockStateHeld {
			t.Errorf("state = %v, want %s", got, FleetLockStateHeld)
		}
		if got := body["cluster"]; got != testCluster {
			t.Errorf("cluster = %v, want %s", got, testCluster)
		}
		if got := body["tenant"]; got != testTenant {
			t.Errorf("tenant = %v, want %s", got, testTenant)
		}
		if got := body["job_path"]; got != testJobPath {
			t.Errorf("job_path = %v, want %s", got, testJobPath)
		}
		if got := body["run_id"]; got != "run-1" {
			t.Errorf("run_id = %v, want run-1", got)
		}

		// A lock write changes no run state, so both fields are present
		// as the empty string, never omitted.
		for _, key := range []string{"status", "result"} {
			value, present := body[key]
			if !present {
				t.Errorf("%s is absent, want the empty string", key)
				continue
			}
			if value != "" {
				t.Errorf("%s = %v, want the empty string", key, value)
			}
		}
		if value, present := body["build_number"]; present {
			t.Errorf("build_number = %v, want the field absent", value)
		}
	})

	t.Run("a run or stage notification carries neither key", func(t *testing.T) {
		for _, kind := range []string{"run", "stage"} {
			body := marshalNotification(t, notifyOne("run-1", kind, "RUNNING"))
			for _, key := range []string{"lock_name", "state"} {
				if value, present := body[key]; present {
					t.Errorf("%s notification carries %s = %v, want the field absent", kind, key, value)
				}
			}
		}
	})
}

// TestRunNotifierNilReceiverPublishesNothing asserts a nil notifier
// accepts a notification and publishes nothing, so no caller guards
// against a nil notifier of its own.
func TestRunNotifierNilReceiverPublishesNothing(t *testing.T) {
	var n *RunNotifier
	n.Notify(lockNotification(testCluster, testTenant, testJobPath, testTenant+"/smoke-lock", "run-1", "released"))
}

// marshalNotification decodes one notification's own JSON body, so a
// test reads the keys the wire carries rather than the struct's fields.
func marshalNotification(t *testing.T, n RunNotification) map[string]any {
	t.Helper()
	raw, err := json.Marshal(n)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode notification: %v", err)
	}
	return body
}

// TestForeignTaskNotification covers the scenario "A task of another tenant tells
// nothing to its tenant": the subject names the tenant of the build alone.
func TestForeignTaskNotification(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	fx.exportsOf(t, "uid-beta", `[{"tasks":["review"],"callers":["acme"]}]`)
	run := fx.newRun(t)
	// wantSent tests the tenant of each payload too.
	step := func(name string, fn func()) {
		t.Helper()
		before := fx.sent.count()
		fx.wantSent(t, run, 1, fn)
		if got, want := fx.sent.subject(before), "runs."+testCluster+"."+testTenant; got != want {
			t.Errorf("%s: the notification is on %s, want %s", name, got, want)
		}
	}
	req := startOf(run, "beta/review")
	step("the reservation", func() { fx.wantAdmission(t, req, taskAdmissionPending) })
	session := fx.foreignSession(t, run, req)
	notices := &taskNotices{deps: fx.workerDeps()}
	notice := []byte(`{"session_id":"` + session.String() + `","kind":"agent_task","tenant":"beta"}`)
	step("the link", func() { notices.handle(t.Context(), notice) })
	fx.endSession(t, session, "completed")
	step("the end", func() { notices.handle(t.Context(), notice) })

	// The round is the other path to a link.
	run = fx.newRun(t)
	req = startOf(run, "beta/review")
	step("the second reservation", func() { fx.wantAdmission(t, req, taskAdmissionPending) })
	fx.foreignSession(t, run, req)
	step("the link of the round", func() { fx.round(t, nil) })
}
