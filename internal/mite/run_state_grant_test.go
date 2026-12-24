package mite

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// resumeCommandFor builds the RESUME_BUILD command that moves runID to a
// controller.
func resumeCommandFor(runID string) *mitev1.ImperativeCommand {
	return &mitev1.ImperativeCommand{
		CommandId:   "resume-" + runID,
		Type:        mitev1.CommandTypeResumeBuild,
		ResumeBuild: &mitev1.ResumeBuildPayload{RunId: runID, Instance: "inst1"},
	}
}

// restartCommandFor builds the RESTART_BUILD command that starts a new run
// from the restart copy of sourceRunID.
func restartCommandFor(sourceRunID string) *mitev1.ImperativeCommand {
	return &mitev1.ImperativeCommand{
		CommandId: "restart-" + sourceRunID,
		Type:      mitev1.CommandTypeRestartBuild,
		RestartBuild: &mitev1.RestartBuildPayload{
			RunId: newTestRunID(), SourceRunId: sourceRunID, SourceBuildNumber: 7, Stage: "Build",
			SourceFiles: []*mitev1.RestartSourceFile{{Relpath: restartTestBuildPath + "build.xml", Bytes: 1}},
		},
	}
}

// forwardTestCommand forwards imp to controller ns1/name through
// forwardImperative, the production path that files a pending command.
func forwardTestCommand(t *testing.T, h *BusHandler, name string, token int64, imp *mitev1.ImperativeCommand) {
	t.Helper()
	data, err := json.Marshal(&mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_Imperative{Imperative: imp},
	})
	if err != nil {
		t.Fatalf("marshal command: %v", err)
	}
	h.forwardImperative(context.Background(), &nats.Msg{Data: data}, "ns1", name, token,
		func(*mitev1.OperatorMessage) error { return nil })
}

// fetchRunStateAs sends one fetch as controller ns1/name and answers the
// body or the error text. The fetch must answer exactly one message.
func fetchRunStateAs(t *testing.T, h *BusHandler, name string, req *mitev1.RunStateRequest) (string, string) {
	t.Helper()
	requestID := uint64(1)
	req.RequestId = &requestID
	fetcher := &recordingSender{}
	h.OnRunStateRequest(name, "ns1", req, fetcher.send)
	if len(fetcher.sent) != 1 {
		t.Fatalf("the fetch answered %d messages, want one", len(fetcher.sent))
	}
	resp := fetcher.sent[0].GetRunStateResponse()
	if resp == nil {
		t.Fatalf("answer is not a run-state response: %+v", fetcher.sent[0])
	}
	if resp.Error != "" {
		if len(resp.GzipContent) != 0 {
			t.Fatal("an error answer carries file bytes")
		}
		return "", resp.Error
	}
	body, err := inflateOneResponse(resp)
	if err != nil {
		t.Fatalf("inflate: %v", err)
	}
	return body, ""
}

// newStoredRunHandler answers a handler whose store holds one mesh file and
// one restart copy file of runID. meshFetch and copyFetch name them.
func newStoredRunHandler(t *testing.T) (h *BusHandler, runID string, meshFetch, copyFetch func() *mitev1.RunStateRequest) {
	t.Helper()
	runID = newTestRunID()
	owner := newFakeOwnerRequester()
	owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell1", Instance: "inst1"})
	h = newRunStateTestHandler(t, owner, &recordingSender{})

	const relpath = restartTestBuildPath + "build.xml"
	h.OnRunStateChunk("cell1", "ns1", oneChunk(runID, relpath, 1, []byte("mesh-state")))
	h.OnRunStateChunk("cell1", "ns1", restartOneChunk(runID, relpath, 100, 1, 12, []byte("restart-copy")))

	meshFetch = func() *mitev1.RunStateRequest {
		return &mitev1.RunStateRequest{RunId: runID, Relpath: relpath, PusherEpoch: oneChunkEpoch, StateGen: 1}
	}
	copyFetch = func() *mitev1.RunStateRequest {
		return &mitev1.RunStateRequest{RunId: runID, Relpath: relpath, RestartSource: true}
	}
	return h, runID, meshFetch, copyFetch
}

// TestOnRunStateRequest_ForeignControllerIsRefused proves that a controller
// with no command for a run gets no stored file of it, while the controller
// that holds the command gets the file. The refusal also leaves the cached
// owner alone, so a foreign fetch forces no ledger read.
func TestOnRunStateRequest_ForeignControllerIsRefused(t *testing.T) {
	h, runID, meshFetch, copyFetch := newStoredRunHandler(t)
	forwardTestCommand(t, h, "cell1", 1, resumeCommandFor(runID))
	forwardTestCommand(t, h, "cell1", 1, restartCommandFor(runID))
	// The foreign controller holds commands too, but for another run.
	forwardTestCommand(t, h, "cell2", 2, resumeCommandFor(newTestRunID()))
	forwardTestCommand(t, h, "cell2", 2, restartCommandFor(newTestRunID()))

	h.ownerCache.set(runID, ownerCacheEntry{
		found:   true,
		tuple:   ownerTuple{cluster: "core", namespace: "ns1", cell: "cell1", instance: "inst1"},
		expires: time.Now().Add(time.Hour),
	})

	for _, tc := range []struct {
		name  string
		fetch func() *mitev1.RunStateRequest
	}{{"mesh state", meshFetch}, {"restart copy", copyFetch}} {
		if body, errText := fetchRunStateAs(t, h, "cell2", tc.fetch()); errText != runStateNoCommandError {
			t.Errorf("%s: the foreign fetch answered body %q, error %q, want error %q", tc.name, body, errText, runStateNoCommandError)
		}
	}
	if _, ok := h.ownerCache.get(runID); !ok {
		t.Error("a refused fetch dropped the cached owner of the run")
	}

	if body, errText := fetchRunStateAs(t, h, "cell1", meshFetch()); body != "mesh-state" || errText != "" {
		t.Errorf("the resume target got body %q, error %q", body, errText)
	}
	if body, errText := fetchRunStateAs(t, h, "cell1", copyFetch()); body != "restart-copy" || errText != "" {
		t.Errorf("the restart target got body %q, error %q", body, errText)
	}
}

// TestOnRunStateRequest_CommandGrantsItsOwnFilesOnly proves which files each
// command opens. A resume opens the mesh state of its run. A restart opens
// the restart copy of its source run. No other command opens a file.
func TestOnRunStateRequest_CommandGrantsItsOwnFilesOnly(t *testing.T) {
	restartWithoutCopy := func(runID string) *mitev1.ImperativeCommand {
		cmd := restartCommandFor(runID)
		cmd.RestartBuild.SourceFiles = nil
		return cmd
	}
	restartIntoRun := func(runID string) *mitev1.ImperativeCommand {
		cmd := restartCommandFor(newTestRunID())
		cmd.RestartBuild.RunId = runID
		return cmd
	}
	cancelRun := func(runID string) *mitev1.ImperativeCommand {
		return &mitev1.ImperativeCommand{
			CommandId: "cancel-" + runID, Type: mitev1.CommandTypeCancelBuild,
			CancelBuild: &mitev1.CancelBuildPayload{RunId: runID},
		}
	}
	resumeWithoutPayload := func(string) *mitev1.ImperativeCommand {
		return &mitev1.ImperativeCommand{CommandId: "resume-empty", Type: mitev1.CommandTypeResumeBuild}
	}

	for _, tc := range []struct {
		name               string
		command            func(runID string) *mitev1.ImperativeCommand
		wantMesh, wantCopy bool
	}{
		{"resume of the run", resumeCommandFor, true, false},
		{"restart from the run", restartCommandFor, false, true},
		{"restart from the run with no copy", restartWithoutCopy, false, false},
		{"restart into the run", restartIntoRun, false, false},
		{"cancel of the run", cancelRun, false, false},
		{"resume with no payload", resumeWithoutPayload, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, runID, meshFetch, copyFetch := newStoredRunHandler(t)
			forwardTestCommand(t, h, "cell1", 1, tc.command(runID))
			if _, errText := fetchRunStateAs(t, h, "cell1", meshFetch()); (errText == "") != tc.wantMesh {
				t.Errorf("mesh state fetch answered error %q, want served = %v", errText, tc.wantMesh)
			}
			if _, errText := fetchRunStateAs(t, h, "cell1", copyFetch()); (errText == "") != tc.wantCopy {
				t.Errorf("restart copy fetch answered error %q, want served = %v", errText, tc.wantCopy)
			}
		})
	}
}

// TestOnRunStateRequest_GrantEndsWithTheCommand proves that the command
// result and the end of the stream each end the grant, and that a
// redelivered command opens the files again.
func TestOnRunStateRequest_GrantEndsWithTheCommand(t *testing.T) {
	h, runID, meshFetch, _ := newStoredRunHandler(t)
	conn, err := bus.Connect(startNATS(t).ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(conn.Close)
	h.conn = conn

	served := func() bool {
		_, errText := fetchRunStateAs(t, h, "cell1", meshFetch())
		return errText == ""
	}

	cmd := resumeCommandFor(runID)
	forwardTestCommand(t, h, "cell1", 1, cmd)
	if !served() {
		t.Fatal("the pending command did not open the files")
	}

	h.releasePendingImperatives("ns1", "cell1", 1)
	if served() {
		t.Fatal("the files stayed open after the end of the stream")
	}

	forwardTestCommand(t, h, "cell1", 2, cmd)
	if !served() {
		t.Fatal("the redelivered command did not open the files")
	}

	h.OnStreamCommandResult("cell1", "ns1", "inst1", &mitev1.CommandResult{CommandId: cmd.CommandId, Success: true})
	if served() {
		t.Fatal("the files stayed open after the command result")
	}
}
