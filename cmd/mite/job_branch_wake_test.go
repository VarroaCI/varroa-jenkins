package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// wakeTestSet is a polled inventory: a multibranch project, a project whose
// heads the plugin cut, and an organization folder with one repository.
func wakeTestSet() *mitev1.JobBranchSet {
	return &mitev1.JobBranchSet{Items: []*mitev1.JobBranchProject{
		{JobPath: "payments/mb", Heads: []*mitev1.JobBranchHead{
			{Name: "main", JobPath: "payments/mb/main", Kind: "branch"},
			{Name: "PR-7", JobPath: "payments/mb/PR-7", Kind: "changeRequest", Orphaned: true},
			{Name: "v1", JobPath: "payments/mb/v1", Kind: "tag"},
		}},
		{JobPath: "payments/big", HeadsTruncated: true},
		{JobPath: "payments/org", Heads: []*mitev1.JobBranchHead{
			{Name: "app", JobPath: "payments/org/app", Kind: "repository"},
		}},
	}}
}

func TestLacksLiveHead(t *testing.T) {
	truncated := wakeTestSet()
	truncated.Truncated = true
	for _, tc := range []struct {
		name    string
		set     *mitev1.JobBranchSet
		jobPath string
		want    bool
	}{
		{"a new head", wakeTestSet(), "payments/mb/topic", true},
		{"a head that is orphaned in the set", wakeTestSet(), "payments/mb/PR-7", true},
		{"a new repository of an organization folder", wakeTestSet(), "payments/org/new/main", true},
		{"a known head", wakeTestSet(), "payments/mb/main", false},
		{"a known tag", wakeTestSet(), "payments/mb/v1", false},
		{"a project with a cut list", wakeTestSet(), "payments/big/topic", false},
		{"a new repository in a truncated set", truncated, "payments/org/new/main", false},
		{"a job outside a multibranch project", wakeTestSet(), "payments/nightly", false},
		{"no polled set", nil, "payments/mb/topic", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := lacksLiveHead(tc.set, tc.jobPath); got != tc.want {
				t.Fatalf("lacksLiveHead(%s) = %v, want %v", tc.jobPath, got, tc.want)
			}
		})
	}
}

// TestStartedEventOfANewHeadWakesThePoller asserts that the build event of a
// job that the inventory does not hold wakes the poller, and that the event of
// a known job does not.
func TestStartedEventOfANewHeadWakesThePoller(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		want  bool
	}{
		{"the start of a new head", `{"run_id":"r1","seq":1,"phase":"STARTED","job_path":"payments/mb/topic"}`, true},
		{"the start of a known head", `{"run_id":"r1","seq":1,"phase":"STARTED","job_path":"payments/mb/main"}`, false},
		{"another event of a new head", `{"run_id":"r1","seq":1,"phase":"COMPLETED","job_path":"payments/mb/topic"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := mustNewAgent(t, Config{})
			agent.Logger = slog.Default()
			agent.loopbackToken = "tok"
			setTestStream(agent, &concurrentSendStream{sendFn: func(*mitev1.MiteMessage) error { return nil }})
			agent.jobBranchSet = wakeTestSet()
			req := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader("["+tc.event+"]"))
			req.Header.Set("Authorization", "Bearer tok")
			rec := httptest.NewRecorder()
			agent.handleEvents(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", rec.Code)
			}
			woken := false
			select {
			case <-agent.jobSchedulePollNow:
				woken = true
			case <-time.After(200 * time.Millisecond):
			}
			if woken != tc.want {
				t.Fatalf("poller woken = %v, want %v", woken, tc.want)
			}
		})
	}
}

// TestNewHeadsKeepTheMinimumPollInterval asserts that a new head waits until
// the minimum interval after the last poll ends, that more new heads add no
// second wake, and that the next poll takes new wakes again.
func TestNewHeadsKeepTheMinimumPollInterval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(branchFixtureBody))
	}))
	defer srv.Close()
	a := newJobScheduleTestAgent(t, srv.URL)
	a.jobScheduleMinInterval = time.Hour
	woken := func(wait time.Duration) bool {
		select {
		case <-a.jobSchedulePollNow:
			return true
		case <-time.After(wait):
			return false
		}
	}

	a.pollJobBranchesOnce(context.Background(), a.Logger)
	polledAt := a.jobBranchPolledAt
	a.noteStartedJob("payments/mb/topic", polledAt.Add(time.Minute))
	if !a.jobBranchWakePending {
		t.Fatal("the new head asked for no poll")
	}
	// The interval is over for this start, but one wake is already pending.
	a.noteStartedJob("payments/mb/other", polledAt.Add(2*time.Hour))
	if woken(50 * time.Millisecond) {
		t.Fatal("a new head woke the poller inside the minimum interval")
	}

	a.pollJobBranchesOnce(context.Background(), a.Logger)
	if a.jobBranchWakePending {
		t.Fatal("the poll left the wake pending")
	}
	a.noteStartedJob("payments/mb/topic", a.jobBranchPolledAt.Add(time.Hour))
	if !woken(5 * time.Second) {
		t.Fatal("a new head did not wake the poller after the minimum interval")
	}
}
