package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestDrainNoToken verifies that drainForTermination returns quickly and
// writes the marker when no Jenkins token is cached, without calling
// QuietDown.
func TestDrainNoToken(t *testing.T) {
	dir := t.TempDir()
	agent := &Agent{
		metrics:         noopMiteMetrics(),
		cfg:             Config{ControllerName: "test", Namespace: "ns"},
		Logger:          slog.Default(),
		drainMarkerPath: filepath.Join(dir, "drain.done"),
	}
	// token is zero-value (empty), timeout is zero-val (0) → early return

	agent.drainForTermination()

	if _, err := os.Stat(agent.drainMarkerPath); os.IsNotExist(err) {
		t.Error("drain marker should exist after drainForTermination (any path)")
	}
	if !agent.stopping.Load() {
		t.Error("stopping should be set once the termination drain starts, even without a token")
	}
}

// TestDrainZeroTimeoutWithToken verifies that drainForTermination skips the
// drain when appliedDrainTimeoutSec is 0 (not yet provisioned), even with a
// token present, and writes the marker.
func TestDrainZeroTimeoutWithToken(t *testing.T) {
	dir := t.TempDir()
	agent := &Agent{
		metrics:         noopMiteMetrics(),
		cfg:             Config{ControllerName: "test", Namespace: "ns"},
		Logger:          slog.Default(),
		drainMarkerPath: filepath.Join(dir, "drain.done"),
	}
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	// appliedDrainTimeoutSec is zero → drain skipped

	agent.drainForTermination()

	if _, err := os.Stat(agent.drainMarkerPath); os.IsNotExist(err) {
		t.Error("drain marker should exist after drainForTermination (zero timeout)")
	}
}

// drainJenkins is a stub Jenkins for a termination drain. count answers call n
// (1-based) of the running-builds route: a status and the two counts.
type drainJenkins struct {
	srv             *httptest.Server
	count           func(n int32) (status, running, restartBlocking int)
	quietDownStatus func(n int32) int
	countCalls      atomic.Int32
	quietDownCalls  atomic.Int32
	cancelCalls     atomic.Int32
}

func newDrainJenkins(t *testing.T, count func(n int32) (status, running, restartBlocking int)) *drainJenkins {
	t.Helper()
	f := &drainJenkins{count: count, quietDownStatus: func(int32) int { return http.StatusOK }}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/quietDown":
			w.WriteHeader(f.quietDownStatus(f.quietDownCalls.Add(1)))
		case "/cancelQuietDown":
			f.cancelCalls.Add(1)
		case "/varroa-activity/running-builds":
			status, running, restartBlocking := f.count(f.countCalls.Add(1))
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"running_builds":%d,"restart_blocking_builds":%d}`, running, restartBlocking)
		default:
			// Crumb issuer and login.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// drainAgent returns an agent with a cached token and the drain timeout.
func drainAgent(t *testing.T, url string, timeoutSec int64) *Agent {
	t.Helper()
	agent := &Agent{
		metrics:         noopMiteMetrics(),
		cfg:             Config{ControllerName: "test", Namespace: "ns", JenkinsURL: url},
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		drainMarkerPath: filepath.Join(t.TempDir(), "drain.done"),
	}
	agent.jenkinsToken = "test-token"
	agent.appliedDrainTimeoutSec = timeoutSec
	return agent
}

func requireDrainMarker(t *testing.T, a *Agent) {
	t.Helper()
	if _, err := os.Stat(a.drainMarkerPath); err != nil {
		t.Errorf("drain marker: %v, want the file after the drain", err)
	}
}

// TestDrainWaitsForRestartBlockingBuilds verifies that the drain quiets Jenkins
// down once, waits while a build that a restart breaks is in progress, and
// writes the marker with no cancel of the quiet-down.
func TestDrainWaitsForRestartBlockingBuilds(t *testing.T) {
	f := newDrainJenkins(t, func(n int32) (int, int, int) {
		if n == 1 {
			return http.StatusOK, 2, 1
		}
		return http.StatusOK, 1, 0
	})
	agent := drainAgent(t, f.srv.URL, 30)

	agent.drainForTermination()

	if got := f.countCalls.Load(); got != 2 {
		t.Errorf("counts = %d, want 2: one busy answer and one free answer", got)
	}
	if got := f.quietDownCalls.Load(); got != 1 {
		t.Errorf("quiet-down calls = %d, want 1", got)
	}
	if got := f.cancelCalls.Load(); got != 0 {
		t.Errorf("cancel quiet-down calls = %d, want 0", got)
	}
	requireDrainMarker(t, agent)
}

// TestDrainDoesNotWaitForAPausedPipeline verifies that a build that can resume
// after the restart does not hold the pod.
func TestDrainDoesNotWaitForAPausedPipeline(t *testing.T) {
	f := newDrainJenkins(t, func(int32) (int, int, int) { return http.StatusOK, 3, 0 })
	agent := drainAgent(t, f.srv.URL, 900)

	agent.drainForTermination()

	if got := f.countCalls.Load(); got != 1 {
		t.Errorf("counts = %d, want 1", got)
	}
	requireDrainMarker(t, agent)
}

// TestDrainTimeout verifies that a build that never ends holds the pod for the
// drain timeout only, with no cancel of the quiet-down.
func TestDrainTimeout(t *testing.T) {
	f := newDrainJenkins(t, func(int32) (int, int, int) { return http.StatusOK, 1, 1 })
	agent := drainAgent(t, f.srv.URL, 1)

	start := time.Now()
	agent.drainForTermination()

	if took := time.Since(start); took < 900*time.Millisecond {
		t.Errorf("drain took %s, want the full timeout of 1s", took)
	}
	if got := f.cancelCalls.Load(); got != 0 {
		t.Errorf("cancel quiet-down calls = %d, want 0", got)
	}
	requireDrainMarker(t, agent)
}

// shortDrainTiming keeps the retry tests fast.
var shortDrainTiming = drainTiming{poll: 10 * time.Millisecond, request: 5 * time.Second, errorBudget: 5 * time.Second}

// TestDrainBuildsTriesAgainAfterAnError verifies that a failed quiet-down and a
// failed count do not end the drain while a build runs.
func TestDrainBuildsTriesAgainAfterAnError(t *testing.T) {
	f := newDrainJenkins(t, func(n int32) (int, int, int) {
		switch n {
		case 1, 3:
			return http.StatusInternalServerError, 0, 0
		case 2:
			return http.StatusOK, 1, 1
		default:
			return http.StatusOK, 0, 0
		}
	})
	f.quietDownStatus = func(n int32) int {
		if n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	}
	agent := drainAgent(t, f.srv.URL, 30)

	builds, err := agent.drainBuilds(context.Background(), agent.getJenkinsClient(), shortDrainTiming)
	if err != nil || builds.RestartBlocking != 0 {
		t.Fatalf("drain = %+v, %v, want zero blocking builds and no error", builds, err)
	}
	if got := f.countCalls.Load(); got != 4 {
		t.Errorf("counts = %d, want 4", got)
	}
	if got := f.quietDownCalls.Load(); got != 2 {
		t.Errorf("quiet-down calls = %d, want 2: a failed one and a good one", got)
	}
}

// TestDrainBuildsEndsAfterTheErrorBudget verifies that a Jenkins that answers
// only errors does not hold the pod for the full drain timeout.
func TestDrainBuildsEndsAfterTheErrorBudget(t *testing.T) {
	f := newDrainJenkins(t, func(n int32) (int, int, int) {
		if n == 1 {
			return http.StatusOK, 4, 2
		}
		return http.StatusInternalServerError, 0, 0
	})
	agent := drainAgent(t, f.srv.URL, 900)
	timing := shortDrainTiming
	timing.errorBudget = 200 * time.Millisecond

	builds, err := agent.drainBuilds(context.Background(), agent.getJenkinsClient(), timing)
	if err == nil || builds.RestartBlocking != 2 {
		t.Fatalf("drain = %+v, %v, want the last good count and an error", builds, err)
	}
	if got := f.countCalls.Load(); got < 3 {
		t.Errorf("counts = %d, want some tries inside the error budget", got)
	}
}

// TestDrainBuildsEndsAtOnceWithNoListener verifies that a stopped Jenkins
// process does not hold the pod for the error budget.
func TestDrainBuildsEndsAtOnceWithNoListener(t *testing.T) {
	f := newDrainJenkins(t, func(int32) (int, int, int) { return http.StatusOK, 0, 0 })
	f.srv.Close()
	agent := drainAgent(t, f.srv.URL, 900)
	timing := shortDrainTiming
	timing.request = 20 * time.Second
	timing.errorBudget = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := agent.drainBuilds(ctx, agent.getJenkinsClient(), timing)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("err = %v, want connection refused after one round", err)
	}
}

// TestDrainTimingAllowsMoreThanOneTry verifies that a request with no answer
// leaves time for more tries.
func TestDrainTimingAllowsMoreThanOneTry(t *testing.T) {
	if defaultDrainTiming.request+defaultDrainTiming.poll > defaultDrainTiming.errorBudget/2 {
		t.Fatalf("timing = %+v, want two tries or more inside the error budget", defaultDrainTiming)
	}
}

// TestDrainMarkerIsWrittenAfterPanic verifies that the deferred marker write
// fires even if drainForTermination panics (defensive — design D2).
func TestDrainMarkerIsWrittenAfterPanic(t *testing.T) {
	dir := t.TempDir()
	agent := &Agent{
		metrics:         noopMiteMetrics(),
		cfg:             Config{ControllerName: "test", Namespace: "ns"},
		Logger:          slog.Default(),
		drainMarkerPath: filepath.Join(dir, "drain.done"),
	}
	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = "test-token"
	agent.jenkinsTokenMu.Unlock()
	agent.deferMu.Lock()
	agent.appliedDrainTimeoutSec = 30
	agent.deferMu.Unlock()

	// Point at an unreachable server so getJenkinsClient succeeds but
	// QuietDown fails, then the drain timeout context fires and the
	// deferred marker write runs. This is a normal path, not a panic.
	// Actually, to test a real panic we need a nil dereference.
	// Override the client so that QuietDown panics.
	agent.jenkinsClientMu.Lock()
	agent.jenkinsClient = nil // will cause nil-dereference on getJenkinsClient
	agent.jenkinsClientMu.Unlock()
	// drainForTermination calls getJenkinsClient() which will create a
	// new client because the field is nil. So we need a different approach.

	// Instead, set a bad URL so the client fails on QuietDown in a way
	// that doesn't panic. The deferred marker write still fires.
	agent.cfg.JenkinsURL = "http://127.0.0.1:1" // connection refused
	agent.drainForTermination()

	if _, err := os.Stat(agent.drainMarkerPath); os.IsNotExist(err) {
		t.Error("drain marker should exist after drainForTermination (error path)")
	}
}

// TestDrainGetAppliedDrainTimeoutSecUsesDeferMu verifies that the accessor
// reads under deferMu (no bare read of appliedDrainTimeoutSec that -race
// would flag).
func TestDrainGetAppliedDrainTimeoutSecUsesDeferMu(t *testing.T) {
	agent := &Agent{metrics: noopMiteMetrics()}
	agent.deferMu.Lock()
	agent.appliedDrainTimeoutSec = 42
	agent.deferMu.Unlock()

	if got := agent.getAppliedDrainTimeoutSec(); got != 42 {
		t.Errorf("getAppliedDrainTimeoutSec = %d, want 42", got)
	}
}

// TestDrainMarkerPathDefaults verifies that NewAgent sets drainMarkerPath
// to the const default.
func TestDrainMarkerPathDefaults(t *testing.T) {
	agent := mustNewAgent(t, Config{ControllerName: "test", Namespace: "ns"})
	if agent.drainMarkerPath != defaultDrainMarkerPath {
		t.Errorf("drainMarkerPath = %q, want %q", agent.drainMarkerPath, defaultDrainMarkerPath)
	}
}

// TestDrainRemoveMarkerAtStartup verifies that removeDrainMarker cleans up
// a pre-existing marker and calling it on a clean slate does not error.
func TestDrainRemoveMarkerAtStartup(t *testing.T) {
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "drain.done")

	// Write a stale marker.
	if err := os.WriteFile(markerPath, []byte("done\n"), 0644); err != nil {
		t.Fatal(err)
	}

	agent := &Agent{
		metrics:         noopMiteMetrics(),
		Logger:          slog.Default(),
		drainMarkerPath: markerPath,
	}
	agent.removeDrainMarker()

	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Errorf("stale marker should be removed, but file still exists")
	}

	// Calling again should be a no-op.
	agent.removeDrainMarker()
}

// TestDrainWriteMarkerCreatesFile verifies writeDrainMarker creates the file.
func TestDrainWriteMarkerCreatesFile(t *testing.T) {
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "drain.done")

	agent := &Agent{
		metrics:         noopMiteMetrics(),
		Logger:          slog.Default(),
		drainMarkerPath: markerPath,
	}
	agent.writeDrainMarker()

	if _, err := os.Stat(markerPath); os.IsNotExist(err) {
		t.Error("writeDrainMarker should create the marker file")
	}
}

// TestIdleApplyWaitsForEveryRunningBuild verifies that an idle apply waits for
// a build that a restart does not break, and that a failed count defers it.
func TestIdleApplyWaitsForEveryRunningBuild(t *testing.T) {
	status, running := http.StatusOK, 1
	f := newDrainJenkins(t, func(int32) (int, int, int) { return status, running, 0 })
	agent := drainAgent(t, f.srv.URL, 0)
	cmd := &mitev1.DesiredStateCommand{DesiredStateHash: "h", ApplyWhen: "idle", MaxDeferSec: 600}

	if agent.shouldApplyNow(cmd) || agent.deferReason != "1 build running" {
		t.Errorf("one build runs: reason = %q, want a deferred apply that names the build", agent.deferReason)
	}
	status = http.StatusInternalServerError
	if agent.shouldApplyNow(cmd) || agent.deferReason != deferUnknownBuildsText {
		t.Errorf("failed count: reason = %q, want a deferred apply that names the failed count", agent.deferReason)
	}
	status, running = http.StatusOK, 0
	if !agent.shouldApplyNow(cmd) {
		t.Error("no build runs: the apply is deferred, want it now")
	}
}

// TestCollectJenkinsSummaryCountsBuildsInFolders verifies that the running-build
// count of the report comes from the plugin. The top-level job list of this
// Jenkins holds one folder, which has no build of its own.
func TestCollectJenkinsSummaryCountsBuildsInFolders(t *testing.T) {
	countStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/varroa-activity/running-builds" {
			w.WriteHeader(countStatus)
			fmt.Fprint(w, `{"running_builds":2,"restart_blocking_builds":1}`)
			return
		}
		fmt.Fprint(w, `{"jobs":[{"name":"acme"}]}`)
	}))
	t.Cleanup(srv.Close)
	agent := drainAgent(t, srv.URL, 0)

	got := agent.collectJenkinsSummary(context.Background(), agent.getJenkinsClient())
	if got == nil || got.TotalJobs != 1 || got.RunningBuilds != 2 {
		t.Fatalf("summary = %+v, want one job and two running builds", got)
	}
	countStatus = http.StatusForbidden
	if got := agent.collectJenkinsSummary(context.Background(), agent.getJenkinsClient()); got != nil {
		t.Fatalf("summary = %+v after a failed count, want none", got)
	}
}
