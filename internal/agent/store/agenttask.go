package store

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// StopWindow is the time after the end of a run in which TaskRuns still returns
// it when no stop of its sandbox succeeded.
const StopWindow = 15 * time.Minute

// taskRunsLimit is the default and the maximum of TaskRunQuery.Limit.
const taskRunsLimit = 500

// outputCutText is the text of the last output event of a run whose output
// passed its limit.
const outputCutText = "The transcript is cut here, because the output of the run passed its limit."

// OutputLimit bounds the stored output of one run. The event that names the cut
// counts in neither value.
type OutputLimit struct {
	// Bytes is the maximum size of the text of all chunks.
	Bytes int64
	// Chunks is the maximum number of chunks. Each chunk is one event row.
	Chunks int64
}

// TaskRunQuery selects the runs that one agent runner replica can act on.
type TaskRunQuery struct {
	// Owner is the lease owner name of the replica.
	Owner string
	Now   time.Time
	// Limit is the maximum number of rows. Zero means 500, which is also the
	// maximum.
	Limit int
}

// ClaimFor is the life of the claim of an approval. It is longer than the push
// that the holder does, so no second push starts while the first one runs.
const ClaimFor = 2 * time.Minute

// TaskOutcome is the result of a store call that decides on the state of a run.
type TaskOutcome string

// The outcomes of CreateTaskApproval, CancelTaskRun, and UpdateConflict.
const (
	TaskApprovalCreated TaskOutcome = "created"
	TaskCancelled       TaskOutcome = "cancelled"
	TaskCancelDeferred  TaskOutcome = "deferred"
	TaskNotRunning      TaskOutcome = "not_running"
	TaskConflict        TaskOutcome = "conflict"
)

// claimTime is the precision that both stores keep, so a claim that comes back
// from the database equals the claim that was written.
func claimTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// claimLive reports whether an approval has a claim that is not over.
func claimLive(claimedAt *time.Time, now time.Time) bool {
	return claimedAt != nil && claimedAt.After(now.Add(-ClaimFor))
}

// reportFlag reads one mark of the report of a run.
func reportFlag(report any, key string) bool {
	obj, _ := report.(map[string]any)
	set, _ := obj[key].(bool)
	return set
}

// requestCancel records a cancel that waits for the end of a push. The first request keeps
// its actor.
func requestCancel(report any, by string) any {
	first := !reportFlag(report, agent.ReportCancelRequested)
	report = setPath(report, []string{agent.ReportCancelRequested}, true)
	if first && by != "" {
		report = setPath(report, []string{agent.ReportCancelRequestedBy}, by)
	}
	return report
}

// applyCancel names the actor of the recorded cancel request as the one that ended the run.
func applyCancel(report any) any {
	obj, _ := report.(map[string]any)
	by, _ := obj[agent.ReportCancelRequestedBy].(string)
	return cancelledBy(report, by)
}

// cancelledBy names the actor that ended the run. It writes no empty actor.
func cancelledBy(report any, by string) any {
	if by == "" {
		return report
	}
	return setPath(report, []string{agent.ReportCancelledBy}, by)
}

// jsonValue returns the plain JSON form of v, so both stores hold the same types.
func jsonValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: context value: %w", ErrInvalid, err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: context value: %w", ErrInvalid, err)
	}
	return out, nil
}

// setPath sets value at path below cur and returns the new value. It creates
// each missing object, and replaces a value on the path that is no object.
func setPath(cur any, path []string, value any) any {
	if len(path) == 0 {
		return value
	}
	obj, ok := cur.(map[string]any)
	if !ok {
		obj = map[string]any{}
	}
	obj[path[0]] = setPath(obj[path[0]], path[1:], value)
	return obj
}

// markReport sets key of the report to true. It reports false when the key has a
// value already.
func markReport(report any, key string) (any, bool) {
	if obj, ok := report.(map[string]any); ok && obj[key] != nil {
		return report, false
	}
	return setPath(report, []string{key}, true), true
}

// changeSlot adds delta to one output counter of the report. It reports false and
// changes nothing when the new value is below zero or above limit.
func changeSlot(report any, output string, delta, limit int64) (any, bool) {
	rep := agent.Session{Context: map[string]any{agent.CtxReport: report}}.TaskReport()
	n := rep.Outputs[output] + delta
	if n < 0 || n > limit {
		return report, false
	}
	return setPath(report, []string{agent.ReportOutputs, output}, n), true
}

// addOutput applies one output chunk to the report of a run. A nil event means
// that the chunk writes nothing. The cut result is true when the output of the
// run is cut, also when an earlier chunk passed the limit.
func addOutput(report any, seq int64, stream, text string, limit OutputLimit) (any, *agent.EventInput, bool, error) {
	rep := agent.Session{Context: map[string]any{agent.CtxReport: report}}.TaskReport()
	if rep.Cut || seq <= rep.LastSeq {
		return report, nil, rep.Cut, nil
	}
	size := rep.OutputBytes + int64(len(text))
	chunks := rep.OutputChunks + 1
	cut := size > limit.Bytes || chunks > limit.Chunks
	if cut {
		text = outputCutText
		report = setPath(report, []string{"cut"}, true)
	} else {
		report = setPath(report, []string{"outputBytes"}, size)
		report = setPath(report, []string{"outputChunks"}, chunks)
	}
	report = setPath(report, []string{"lastSeq"}, seq)
	ev, err := agent.NewEvent(agent.EventOutput, agent.OutputPayload{Chunk: seq, Stream: stream, Text: text})
	if err != nil {
		return nil, nil, false, err
	}
	return report, &ev, cut, nil
}

// startedReport records the start time in the report of a run and returns the
// event of the start.
func startedReport(report any, now time.Time) (any, agent.EventInput, error) {
	ev, err := agent.NewEvent(agent.EventTaskStatus, agent.TaskStatusPayload{Phase: agent.PhaseStarted})
	return setPath(report, []string{"startedAt"}, now.UTC().Format(time.RFC3339Nano)), ev, err
}

// skippedKinds is the text form of the kinds that a sweep skips. It is never
// nil, because SQL gives no match and no mismatch for a NULL array.
func skippedKinds(skip []agent.SessionKind) []string {
	out := make([]string, 0, len(skip))
	for _, k := range skip {
		out = append(out, string(k))
	}
	return out
}

// lostUnleased reports whether a run of an agent task has no owner and started
// before cut. A run starts with no lease, so its expiry never shows the loss.
func lostUnleased(s *agent.Session, cut time.Time) bool {
	return s.Kind == agent.KindAgentTask && s.LeaseExpiresAt == nil && s.StartedAt.Before(cut)
}

// stopPending reports whether an ended run still needs a stop of its sandbox.
func stopPending(s *agent.Session, now time.Time) bool {
	return s.EndedAt != nil && !slices.Contains([]agent.SessionState{
		agent.StateRunning, agent.StateWaitingApproval, agent.StateSkipped,
	}, s.State) && !s.EndedAt.Before(now.Add(-StopWindow)) && !s.TaskReport().Stopped
}
