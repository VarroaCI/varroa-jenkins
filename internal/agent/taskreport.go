package agent

import (
	"encoding/json"
	"time"
)

// The keys of a session context that a run of an agent task gets after its
// start. The snapshot of the task has the other keys.
const (
	// CtxBaseCommit holds the commit that the sandbox checked out. It is a field
	// of the run snapshot.
	CtxBaseCommit = "baseCommit"
	// CtxReport holds what the platform records about a run.
	CtxReport = "report"
)

// The keys below CtxReport.
const (
	ReportStopped = "stopped"
	ReportUsage   = "usage"
	// ReportResultSet and ReportUsageSet are the marks of the two reports that a
	// run sends one time.
	ReportResultSet = "result"
	ReportUsageSet  = "usage_set"
	// ReportReviewed is the mark of the one review that a run posts.
	ReportReviewed = "reviewed"
	// ReportBundle is the mark of an upload of the bundle. ReportBundleStored is
	// the mark of its end: the object and its result event exist.
	ReportBundle       = "bundle"
	ReportBundleStored = "bundle_stored"
	// ReportPushing is the mark of a push that the end of the run started, and
	// ReportCancelRequested is a cancel that arrived during that push.
	ReportPushing         = "pushing"
	ReportCancelRequested = "cancel_requested"
	// ReportCancelRequestedBy is the actor of that cancel, and ReportCancelledBy is the
	// actor whose cancel ended the run. A denied approval holds its own actor.
	ReportCancelRequestedBy = "cancel_requested_by"
	ReportCancelledBy       = "cancelled_by"
	// ReportPullRequestURL is the address of the draft pull request of the run.
	ReportPullRequestURL = "pull_request_url"
	// ReportOutputs holds one counter for each limited output of a run.
	ReportOutputs = "outputs"
	// ReportWaiting is the mark of a run whose start found no free worker.
	ReportWaiting = "waiting"
)

// WaitNoWorker is the reason of a run that waits for a free worker.
const WaitNoWorker = "no_worker"

// The counters below ReportOutputs.
const (
	OutputIssues   = "issues"
	OutputWebhooks = "webhooks"
)

// TaskReport is the decoded value of CtxReport.
type TaskReport struct {
	// LastSeq is the sequence number of the last stored output chunk.
	LastSeq int64 `json:"lastSeq,omitempty"`
	// OutputBytes is the size of the stored output text.
	OutputBytes int64 `json:"outputBytes,omitempty"`
	// OutputChunks is the number of stored output chunks.
	OutputChunks int64 `json:"outputChunks,omitempty"`
	// Cut is true after the output passed its limit.
	Cut bool `json:"cut,omitempty"`
	// Stopped is true after the sandbox of an ended run stopped.
	Stopped bool `json:"stopped,omitempty"`
	// StartedAt is the time of the task_status event with the phase started.
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// Outputs counts the slots that the run used, by output.
	Outputs map[string]int64 `json:"outputs,omitempty"`
	// Usage is the usage report of the run. It is nil without a report.
	Usage any `json:"usage,omitempty"`
	// BundleStored is true after the bundle of the run is in the bucket.
	BundleStored bool `json:"bundle_stored,omitempty"`
	// Pushing is true from the start of a push at the end of the run.
	Pushing bool `json:"pushing,omitempty"`
	// CancelRequested is true after a cancel that arrived during that push.
	CancelRequested bool `json:"cancel_requested,omitempty"`
	// CancelledBy is the actor whose cancel ended the run.
	CancelledBy string `json:"cancelled_by,omitempty"`
	// PullRequestURL is the address of the draft pull request of the run.
	PullRequestURL string `json:"pull_request_url,omitempty"`
	// Waiting is true after a start found no free worker. It stays true after the
	// sandbox started.
	Waiting bool `json:"waiting,omitempty"`
}

// WaitsForWorker reports whether a running run waits for a free worker.
func (r TaskReport) WaitsForWorker() bool { return r.Waiting && r.StartedAt == nil }

// TaskReport reads the report of a run. A session without one gives the zero value.
func (s Session) TaskReport() TaskReport {
	raw, err := json.Marshal(s.Context[CtxReport])
	if err != nil {
		return TaskReport{}
	}
	var out TaskReport
	if err := json.Unmarshal(raw, &out); err != nil {
		return TaskReport{}
	}
	return out
}
