// Package forgeapi holds the wire types of the operator forge verbs. It
// imports the standard library only, so the API tier can decode the replies
// without importing the forge client.
package forgeapi

import "time"

// Verbs of the operator forge subject. The subject is built by bus.OperatorForgeSubject.
const (
	VerbCheck       = "check"
	VerbRead        = "read"
	VerbPullRequest = "pullrequest"
	// VerbIssue opens an issue for a Tenant agent. The operator shard that owns
	// the Tenant answers it.
	VerbIssue = "issue"
	// VerbPermission reads the repository permission of a forge user. The
	// operator shard that owns the Tenant answers it.
	VerbPermission = "permission"
	// VerbPullInfo reads the commits and the branches of a pull request. Only an
	// install with agent tasks serves it.
	VerbPullInfo = "pullinfo"
	// VerbReview posts a comment review for an agent task. Only an install with
	// agent tasks serves it.
	VerbReview = "review"
	// VerbBundleCheck checks the bundle of an agent task run. Only an install with
	// agent tasks serves it.
	VerbBundleCheck = "bundlecheck"
	// VerbReviewInfo reads one review that requests changes. Only an operator with agent
	// tasks on answers it.
	VerbReviewInfo = "reviewinfo"
	// VerbMergeCheck tests whether git can merge the target head into the head of a pull
	// request. Only an operator with agent tasks on answers it.
	VerbMergeCheck = "mergecheck"
	// VerbPullUpdate merges the target branch into the branch of a pull request of an
	// agent task. Only an install with agent tasks answers it.
	VerbPullUpdate = "pullupdate"
)

// SourceAgentTask is the Source of an issue request that an agent task makes.
const SourceAgentTask = "agent_task"

// Limits of one review request, in bytes and in comments.
const (
	MaxReviewBody        = 16 << 10
	MaxReviewComments    = 30
	MaxReviewCommentBody = 4 << 10
)

// ProposalBranch is the branch that a pipeline proposal writes.
const ProposalBranch = "varroa/propose-pipeline"

// MaxRead is the largest file body that one read reply carries before the
// reply is cut.
const MaxRead = 262144

// RequestTimeout bounds one check or read request on the requester side.
const RequestTimeout = 30 * time.Second

// BundleCheckTimeout bounds one bundle check on the requester side.
const BundleCheckTimeout = 90 * time.Second

// PullRequestTimeout bounds one pull-request request on the requester side. A
// pull request takes many forge calls.
const PullRequestTimeout = 90 * time.Second

// Reply codes. A reply with OK false sets exactly one of these.
const (
	CodeRepoURLInvalid       = "repo_url_invalid"
	CodeNoMatchingCredential = "no_matching_credential"
	CodeForgeUnsupported     = "forge_unsupported"
	CodeForgeAuthFailed      = "forge_auth_failed"
	CodeForgeWriteDenied     = "forge_write_denied"
	CodeForgeUnreachable     = "forge_unreachable"
	// CodeOutcomeUnknown reports a write that the forge can have done, because
	// its answer is lost or is a 5xx. The caller must not send the write again.
	CodeOutcomeUnknown = "outcome_unknown"
	// CodePermissionUnreadable refuses a permission read that the forge denied to
	// each credential of the tenant. A new try gets the same answer until a person
	// changes a credential.
	CodePermissionUnreadable = "permission_unreadable"
	CodeJenkinsfileExists    = "jenkinsfile_exists"
	CodeProposalBranchExists = "proposal_branch_exists"
	// CodeProposalBaseMoved refuses a pull request whose base branch no
	// longer holds the commit that the check read.
	CodeProposalBaseMoved = "proposal_base_moved"
	// CodeRequestExpired refuses a pull request, an issue, or a review whose deadline leaves too little
	// work time, for example after a wait in the operator queue. No forge call was made.
	CodeRequestExpired = "request_expired"
	// CodePullRequestBusy refuses a pull request while another pull request for
	// the same Tenant runs on the shard owner. No forge call was made. The caller
	// can call again.
	CodePullRequestBusy = "pull_request_busy"
	CodeInvalidRequest  = "invalid_request"
	CodeNotFound        = "not_found"
	CodeInternal        = "internal"
)

// Refusals of the bundle of an agent task run. A new call gets the same answer.
const (
	// CodeTenantChanged means that the Tenant object of the run is gone, or that
	// another object has its name.
	CodeTenantChanged = "tenant_changed"
	CodeBundleHash    = "bundle_hash"
	CodeBundleRefs    = "bundle_refs"
	CodeBundleInvalid = "bundle_invalid"
	CodeBundleHistory = "bundle_history"
	CodeBundleCommits = "bundle_commits"
	CodeBundleFiles   = "bundle_files"
	// CodeBundleGone means that the bucket holds no bundle of the run.
	CodeBundleGone = "bundle_gone"
	// CodeRepositoryTooLarge means that git cannot fetch the base commit inside its bounds.
	CodeRepositoryTooLarge = "repository_too_large"
	// CodeForkRun refuses the bundle of a run for a fork. Its commits can hold the
	// history of the fork, and a branch of the repository is trusted.
	CodeForkRun = "fork_run"
	// CodeBranchExists refuses the push when the branch of the run exists with
	// another head.
	CodeBranchExists = "branch_exists"
	// These four codes refuse a push to the branch of an open pull request. A repeat
	// gets the same answer.
	CodeBranchMoved       = "branch_moved"
	CodeBaseChanged       = "base_changed"
	CodeBranchGone        = "branch_gone"
	CodePullRequestClosed = "pull_request_closed"
)

// Status is the envelope of every forge reply.
type Status struct {
	OK    bool   `json:"ok"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// TenantAgentRef names the TenantAgent object that asks for an issue. The UID
// must match the stored object.
type TenantAgentRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

// IssueRequest asks the operator to open an issue for a Tenant agent or for an
// agent task. With Source agent_task, the requester took Repo, Forge, and Labels
// from the snapshot of the run, and the operator loads no TenantAgent. With an
// empty Source, the TenantAgent object gives these values, and the operator
// ignores Repo and Forge.
type IssueRequest struct {
	Tenant      string         `json:"tenant"`
	Source      string         `json:"source,omitempty"`
	Repo        string         `json:"repo,omitempty"`
	Forge       string         `json:"forge,omitempty"`
	TenantAgent TenantAgentRef `json:"tenantagent"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Labels      []string       `json:"labels,omitempty"`
	Actor       string         `json:"actor"`
	SessionID   string         `json:"session_id"`
	// Deadline is the time when the requester stops waiting for the reply. The
	// operator refuses a request that has too little time left before it, and
	// makes no forge call.
	Deadline time.Time `json:"deadline"`
}

// IssueReply reports the issue that the forge opened.
type IssueReply struct {
	Status
	Number int    `json:"number,omitempty"`
	URL    string `json:"url,omitempty"`
}

// PermissionRequest asks for the repository permission of a forge user.
type PermissionRequest struct {
	Tenant string `json:"tenant"`
	Repo   string `json:"repo"`
	Login  string `json:"login"`
}

// PermissionReply reports the repository permission of the user. It is one of
// none, read, triage, write, maintain, or admin. It is empty when OK is false.
type PermissionReply struct {
	Status
	Permission string `json:"permission,omitempty"`
}

// CanWrite reports whether the user may write to the repository. It is the one
// rule for a comment that starts a pipeline run or an agent task. A reply with
// OK false never grants.
func (r PermissionReply) CanWrite() bool {
	if !r.OK {
		return false
	}
	switch r.Permission {
	case "write", "maintain", "admin":
		return true
	}
	return false
}

// PullInfoRequest asks for the commits and the branches of one pull request.
type PullInfoRequest struct {
	Tenant string `json:"tenant"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

// PullInfoReply reports the pull request. Fork is true when the head commit does
// not come from a branch of the base repository.
type PullInfoReply struct {
	Status
	// State is open, closed, or merged. An operator of an earlier version answers no
	// State and no TargetSHA.
	State   string `json:"state,omitempty"`
	URL     string `json:"url,omitempty"`
	HeadSHA string `json:"headSHA,omitempty"`
	HeadRef string `json:"headRef,omitempty"`
	BaseSHA string `json:"baseSHA,omitempty"`
	BaseRef string `json:"baseRef,omitempty"`
	// TargetSHA is the present head of the base branch. BaseSHA can be older.
	TargetSHA string `json:"targetSHA,omitempty"`
	Fork      bool   `json:"fork,omitempty"`
}

// ReviewComment is one line comment of a review.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

// ReviewRequest asks the operator to post one comment review on a pull request.
// The posted body always ends with Footer.
type ReviewRequest struct {
	Tenant    string          `json:"tenant"`
	Repo      string          `json:"repo"`
	Number    int             `json:"number"`
	Commit    string          `json:"commit"`
	Body      string          `json:"body"`
	Comments  []ReviewComment `json:"comments,omitempty"`
	Actor     string          `json:"actor"`
	SessionID string          `json:"session_id"`
	Footer    string          `json:"footer"`
	// Deadline is the time when the requester stops waiting for the reply. The
	// operator refuses a request that has too little time left before it, and
	// makes no forge call.
	Deadline time.Time `json:"deadline"`
}

// ReviewInfoRequest asks for one review that requests changes. ID is 0 for a forge whose
// event holds no review id. The newest such review of Reviewer then counts.
type ReviewInfoRequest struct {
	Tenant   string `json:"tenant"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	ID       int64  `json:"id,omitempty"`
	Reviewer string `json:"reviewer"`
}

// The bounds of the text of a ReviewInfoReply.
const (
	MaxReviewInfoComments = 50
	MaxReviewInfoBytes    = 16 << 10
)

// ReviewInfoReply holds the text of one review. Truncated is true when the review has
// more text or more comments than the bounds permit.
type ReviewInfoReply struct {
	Status
	Author    string          `json:"author,omitempty"`
	Body      string          `json:"body,omitempty"`
	URL       string          `json:"url,omitempty"`
	Comments  []ReviewComment `json:"comments,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
}

// MergeCheckRequest asks whether git can merge Target into Head. Nothing is pushed.
type MergeCheckRequest struct {
	Tenant    string    `json:"tenant"`
	TenantUID string    `json:"tenant_uid"`
	Repo      string    `json:"repo"`
	Head      string    `json:"head"`
	Target    string    `json:"target"`
	Deadline  time.Time `json:"deadline"`
}

// MergeCheckReply holds MergeClean, MergeUpToDate, or MergeConflict.
type MergeCheckReply struct {
	Status
	Result string `json:"result,omitempty"`
}

// ReviewReply reports the review that the forge stored.
type ReviewReply struct {
	Status
	URL string `json:"url,omitempty"`
}

// CheckRequest asks whether a repository can take a proposal.
type CheckRequest struct {
	Tenant string `json:"tenant"`
	Repo   string `json:"repo"`
}

// CheckReply reports the result of a check.
type CheckReply struct {
	Status
	Forge        string `json:"forge,omitempty"`
	BaseBranch   string `json:"baseBranch,omitempty"`
	CredentialID string `json:"credentialId,omitempty"`
	// Revision is the commit of the base branch that the check read.
	Revision string `json:"revision,omitempty"`
}

// ReadRequest asks for a directory listing or a file of a repository.
type ReadRequest struct {
	Tenant   string `json:"tenant"`
	Repo     string `json:"repo"`
	Path     string `json:"path"`
	Revision string `json:"revision,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// ReadFile carries the bytes of a file. Encoding is "binary" when the file is
// not valid UTF-8, and Content is then empty.
type ReadFile struct {
	Size      int64  `json:"size"`
	Offset    int64  `json:"offset"`
	Length    int64  `json:"length"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content"`
	Encoding  string `json:"encoding,omitempty"`
}

// DirEntry is one child of a directory. Type is "file" or "dir".
type DirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// ReadDir carries the children of a directory. It is never nil on a directory reply.
type ReadDir struct {
	Entries []DirEntry `json:"entries"`
}

// ReadReply answers a read request. A file reply sets the ReadFile fields and
// a directory reply sets the ReadDir fields.
type ReadReply struct {
	Status
	Revision string `json:"revision,omitempty"`
	Path     string `json:"path"`
	*ReadFile
	*ReadDir
}

// File is one file of a pull-request commit.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// PullRequestRequest asks the operator to open a pull request. Its handler is
// added with the pullrequest verb.
type PullRequestRequest struct {
	Tenant        string `json:"tenant"`
	Repo          string `json:"repo"`
	Branch        string `json:"branch"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	Files         []File `json:"files"`
	CommitMessage string `json:"commitMessage"`
	// BaseRevision, when set, is the base commit that the check read. The
	// pull request refuses when the base branch has moved past it.
	BaseRevision string `json:"baseRevision,omitempty"`
	// Bundle selects the push of the bundle of an agent task run. The operator
	// then derives the branch, and it ignores Branch, Files, CommitMessage, and
	// BaseRevision.
	Bundle *BundleRef `json:"bundle,omitempty"`
	// Base is the target branch of the pull request of a bundle. Empty selects the
	// default branch.
	Base string `json:"base,omitempty"`
	// Task names the agent task of a bundle.
	Task string `json:"task,omitempty"`
	// Number selects a push to the branch of an open pull request. The commits then
	// start at the base commit of the bundle, which is the head of that branch. Title
	// and Body are not used, and Base is the branch into which the pull request goes.
	Number int `json:"number,omitempty"`
	// URL is the link of that pull request, for the audit event.
	URL string `json:"url,omitempty"`
	// OpenedBy is the run that opened the pull request. It names the branch.
	OpenedBy string `json:"opened_by,omitempty"`
	// Target is the head of the target branch that the bundle can merge.
	Target string `json:"target,omitempty"`
	// Deadline is the time when the requester stops waiting for the reply. The
	// operator refuses a request that has too little time left before it, and
	// makes no forge call.
	Deadline time.Time `json:"deadline"`
}

// BundleRef names the bundle that a check accepted.
type BundleRef struct {
	RunID      string `json:"run_id"`
	SHA256     string `json:"sha256"`
	Head       string `json:"head"`
	BaseCommit string `json:"base_commit"`
	// TenantUID is the UID of the Tenant object at the start of the run.
	TenantUID string `json:"tenant_uid"`
	// Fork is the fork flag of the run. The operator refuses such a run.
	Fork bool `json:"fork,omitempty"`
}

// The results of a merge of the target branch.
const (
	MergeClean    = "clean"
	MergeUpToDate = "up_to_date"
	MergeConflict = "conflict"
	// MergePushed means that the merge commit is on the branch of the pull request.
	MergePushed = "updated"
)

// PullUpdateRequest asks for a merge of the target branch into the branch of a pull
// request. Start and Target are the heads that the run recorded at its start.
type PullUpdateRequest struct {
	Tenant    string `json:"tenant"`
	TenantUID string `json:"tenant_uid"`
	Repo      string `json:"repo"`
	Task      string `json:"task"`
	RunID     string `json:"run_id"`
	OpenedBy  string `json:"opened_by"`
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Base      string `json:"base"`
	Start     string `json:"start"`
	Target    string `json:"target"`
	// StartedAt is the time of the merge commit. Each repeat for one run sends the
	// same time, so it makes the same commit.
	StartedAt time.Time `json:"started_at"`
	Deadline  time.Time `json:"deadline"`
}

// PullUpdateReply holds MergePushed with the new head, MergeUpToDate, or
// MergeConflict.
type PullUpdateReply struct {
	Status
	Result string `json:"result,omitempty"`
	Head   string `json:"head,omitempty"`
}

// BundleCheckRequest asks the operator to check the bundle of an agent task run.
type BundleCheckRequest struct {
	Tenant string `json:"tenant"`
	// TenantUID is the UID of the Tenant object at the start of the run.
	TenantUID  string `json:"tenant_uid"`
	Repo       string `json:"repo"`
	RunID      string `json:"run_id"`
	SHA256     string `json:"sha256"`
	BaseCommit string `json:"base_commit"`
	// Target is the only other commit that the bundle can merge. Empty permits none.
	Target string `json:"target,omitempty"`
	// Fork is the fork flag of the run. The operator refuses such a run.
	Fork bool `json:"fork,omitempty"`
	// Deadline is the time when the requester stops waiting for the reply.
	Deadline time.Time `json:"deadline"`
}

// BundleCommit is one commit of a bundle.
type BundleCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// BundleCheckReply describes a bundle that passed the check.
type BundleCheckReply struct {
	Status
	Head    string         `json:"head,omitempty"`
	Commits []BundleCommit `json:"commits,omitempty"`
	Files   []string       `json:"files,omitempty"`
	// Conflicts names the files that git could not merge. Files holds them too.
	Conflicts  []string `json:"conflicts,omitempty"`
	Insertions int      `json:"insertions,omitempty"`
	Deletions  int      `json:"deletions,omitempty"`
}

// PullRequestReply answers a pull-request request.
type PullRequestReply struct {
	Status
	URL    string `json:"url,omitempty"`
	Number int    `json:"number,omitempty"`
	// Base is the target branch and Head is the pushed commit. Only the reply to a
	// bundle holds them.
	Base string `json:"base,omitempty"`
	Head string `json:"head,omitempty"`
}

// CommitStatusRequest asks the operator to end the pending commit statuses
// of one build. The recorder sends it when it ends a run that Jenkins never
// completes, and when a completed run of a dead branch job lost its branch
// source. The operator writes only a status whose target URL is under
// JenkinsURL, the location URL of the Jenkins that ran the build, or, for a
// Reason request, under the door of another cell in CellDoors. It has no
// reply: the operator logs the outcome.
type CommitStatusRequest struct {
	Tenant      string `json:"tenant"`
	Repo        string `json:"repo"`
	SHA         string `json:"sha"`
	JobPath     string `json:"jobPath"`
	BuildNumber int64  `json:"buildNumber"`
	// Reason is the synthetic end reason of a run the recorder ended.
	Reason string `json:"reason,omitempty"`
	// Result is the Jenkins result of a completed run whose branch job lost its
	// branch source. A request sets exactly one of Reason and Result.
	Result     string `json:"result,omitempty"`
	JenkinsURL string `json:"jenkinsURL"`
	// CellDoors is the part of every dashboard door of the cluster before the
	// namespace (v1alpha1.HeadlessDoorPrefix). A Reason request also matches
	// the build URL under the door of another cell of the tenant, because a
	// resume can move a run to another cell. Empty matches JenkinsURL alone.
	// A Result request ignores it.
	CellDoors string `json:"cellDoors,omitempty"`
}

// NewestStatusRequest asks the operator to put the result of the newest
// build of a job back on a commit. BuildNumber and Result name that build.
// SupersededBuilds names the other builds of the job on the commit. The
// operator writes only a context whose latest status names one of them under
// JenkinsURL, the location URL of the Jenkins that ran the newest build. It
// has no reply: the operator logs the outcome.
type NewestStatusRequest struct {
	Tenant           string  `json:"tenant"`
	Repo             string  `json:"repo"`
	SHA              string  `json:"sha"`
	JobPath          string  `json:"jobPath"`
	BuildNumber      int64   `json:"buildNumber"`
	Result           string  `json:"result"`
	SupersededBuilds []int64 `json:"supersededBuilds"`
	JenkinsURL       string  `json:"jenkinsURL"`
}
