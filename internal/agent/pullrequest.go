package agent

// CtxPullRequest is the key of the record of the pull request in the context of a
// run of an agent task. It is a field of the run snapshot.
const CtxPullRequest = "pull_request"

// CtxCause is the key of the cause of a follow-up in the context of a run. It is a field
// of the run snapshot.
const CtxCause = "cause"

// The causes of a follow-up.
const (
	// CauseRequest is a person who asks for changes.
	CauseRequest = "request"
	// CauseUpdate is a person who asks for the present target branch.
	CauseUpdate = "update"
	// CauseConflict is an update or a push to the target branch that git cannot merge.
	CauseConflict = "conflict"
	// CauseBuildFailed is a failed build at the recorded head.
	CauseBuildFailed = "build_failed"
	// CauseChangesRequested is a review that requests changes.
	CauseChangesRequested = "changes_requested"
)

// PullRequest is the record of the pull request that a run of an agent task opened.
type PullRequest struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
	Branch     string `json:"branch"`
	// Base is the target branch. It is never empty.
	Base string `json:"base"`
	// OpenedBy is the id of the run that opened the pull request.
	OpenedBy string `json:"opened_by"`
	// Head is the last commit that Varroa pushed or that a run started at.
	Head string `json:"head"`
	// Round is the number of runs with no person since the last request of a person.
	Round int `json:"round"`
	// StartHead and TargetHead are the heads of the pull request and of its base branch
	// at the start of a follow-up. A first run has none.
	StartHead  string `json:"start_head,omitempty"`
	TargetHead string `json:"target_head,omitempty"`
}
