package agent

// CtxPullRequest is the key of the record of the pull request in the context of a
// run of an agent task. It is a field of the run snapshot.
const CtxPullRequest = "pull_request"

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
}
