// Package forge is the operator-only client for a repository forge. It reads
// and writes repositories on GitHub and on Gitea-API forges. It imports the
// standard library only. The wire types that carry its results to other
// tiers live in forge/forgeapi.
package forge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Kind names a forge API family.
type Kind string

// The forge API families this package speaks.
const (
	KindGitHub Kind = "github"
	KindGitea  Kind = "gitea"
)

// MaxRead is the largest file body that one Read call returns.
const MaxRead = 256 << 10

// Repo names a repository by its owner and its name.
type Repo struct {
	Owner string
	Name  string
}

// Info holds the repository facts that the write path needs. Push is the right of the
// account. The token can hold less, so only CanPush tells whether the token may push.
type Info struct {
	DefaultBranch string
	Push          bool
	// Private reports that the repository is not public. Only GitHub fills it.
	Private bool
	// ReadScopes reports that GitHub lists the scopes of the token and that none of
	// them writes a file. It has no meaning for a token that holds permissions.
	ReadScopes bool
}

// Child is one entry of a directory listing. Type is "file" or "dir".
type Child struct {
	Name string
	Type string
}

// Entry is the result of Read. A directory fills Children. A file fills
// Size and Content, where Content holds at most the requested limit.
type Entry struct {
	Revision string
	Dir      bool
	// Other marks a symlink or a submodule. It has no content and no children.
	Other    bool
	Children []Child
	Size     int64
	Content  []byte
}

// PullRequest identifies an opened pull request.
type PullRequest struct {
	URL    string
	Number int
}

// Sentinel errors returned by every Client method.
var (
	ErrNotFound    = errors.New("forge: not found")
	ErrAuth        = errors.New("forge: authentication failed")
	ErrForbidden   = errors.New("forge: forbidden")
	ErrConflict    = errors.New("forge: conflict")
	ErrUnsupported = errors.New("forge: unsupported forge")
	ErrRedirect    = errors.New("forge: redirect refused")
	// ErrNotSent reports a request that never left this process, such as a
	// failed connect or a refused address. The forge did nothing for it.
	ErrNotSent = errors.New("forge: request not sent")
	// ErrListingTruncated reports a directory whose listing reached the
	// forge's entry cap. The entries past the cap are not readable here.
	ErrListingTruncated = errors.New("forge: directory listing is truncated")
	// ErrTokenPermission is an ErrForbidden whose answer names the token: the token
	// does not hold the permission. Each other cause of a 403 stays ErrForbidden.
	ErrTokenPermission = fmt.Errorf("%w: the token lacks the permission", ErrForbidden)
)

// OutcomeUnknown reports whether the forge can have done the write that failed
// with err. It is false only for a sure refusal: an error before the request was
// sent, a redirect, or a 4xx answer. A 5xx answer, a timeout, a lost connection,
// and an answer that does not decode are unknown.
func OutcomeUnknown(err error) bool {
	for _, sure := range []error{ErrNotSent, ErrNotFound, ErrAuth, ErrForbidden, ErrConflict, ErrRedirect, ErrNoSuchLabel} {
		if errors.Is(err, sure) {
			return false
		}
	}
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status >= http.StatusInternalServerError
	}
	return err != nil
}

// Client reads and writes one forge. Each method takes the repository and
// returns an error that never carries a response body or a credential.
type Client interface {
	// Repository returns the default branch and the push right of the account.
	Repository(ctx context.Context, r Repo) (Info, error)
	// CanPush asks the forge for a write that it can never do, and it changes
	// nothing. The answer is false only when the forge says that the token lacks the
	// permission. Each other refusal is an error, because the token can still hold it.
	CanPush(ctx context.Context, r Repo) (bool, error)
	// TokenReadsOnly reports whether the token reads the files of r and is proven to
	// write the files of no repository. The role of the account is no proof. info is
	// the answer of Repository for r. An error is no proof.
	TokenReadsOnly(ctx context.Context, r Repo, info Info) (bool, error)
	// BranchHead returns the head commit of a branch. ok is false when the
	// branch does not exist.
	BranchHead(ctx context.Context, r Repo, branch string) (sha string, ok bool, err error)
	// Resolve turns a branch name or commit SHA into a full commit SHA.
	Resolve(ctx context.Context, r Repo, revision string) (sha string, err error)
	// Read returns a directory listing or the first limit bytes of a file.
	// A limit of zero or less, or above MaxRead, means MaxRead.
	Read(ctx context.Context, r Repo, sha, path string, limit int) (Entry, error)
	// CreateBranch creates branch at the commit fromSHA.
	CreateBranch(ctx context.Context, r Repo, branch, fromSHA string) error
	// PutFile creates the file, or replaces it when it exists, in one commit.
	PutFile(ctx context.Context, r Repo, branch, path string, content []byte, message string) error
	// OpenPullRequest opens a pull request from head into base.
	OpenPullRequest(ctx context.Context, r Repo, base, head, title, body string) (PullRequest, error)
	// DeleteBranch deletes a branch.
	DeleteBranch(ctx context.Context, r Repo, branch string) error
	// CreateIssue opens an issue with the labels. A label that the
	// repository does not carry fails with a LabelError.
	CreateIssue(ctx context.Context, r Repo, title, body string, labels []string) (Issue, error)
	// CommitStatuses returns the latest status of each context on the
	// commit sha.
	CommitStatuses(ctx context.Context, r Repo, sha string) ([]CommitStatus, error)
	// SetCommitStatus writes one status on the commit sha.
	SetCommitStatus(ctx context.Context, r Repo, sha string, s CommitStatus) error
}

// PermissionReader is implemented by a client whose forge reports the
// repository permission of one user. The answer is one of none, read,
// triage, write, maintain, or admin.
type PermissionReader interface {
	CollaboratorPermission(ctx context.Context, r Repo, login string) (string, error)
}

// PullInfo holds the commits and the branches of one pull request. Fork is
// true when the head commit does not come from a branch of the base repository.
type PullInfo struct {
	// State is PullOpen, PullClosed, or PullMerged.
	State   string
	URL     string
	HeadSHA string
	HeadRef string
	BaseSHA string
	BaseRef string
	Fork    bool
}

// The states of a pull request.
const (
	PullOpen   = "open"
	PullClosed = "closed"
	PullMerged = "merged"
)

// PullReader is implemented by a client that reads one pull request.
type PullReader interface {
	PullRequest(ctx context.Context, r Repo, number int) (PullInfo, error)
}

// ReviewComment is one line comment of a review. Line is a line of the new
// version of the file.
type ReviewComment struct {
	Path string
	Line int
	Body string
}

// Review is one review that requests changes. Comments holds its line comments.
type Review struct {
	Reviewer, Body, URL string
	Comments            []ReviewComment
}

// ReviewReader is implemented by a client that reads one review of a pull request. An
// id of 0 selects the newest review of reviewer that requests changes. The answer holds
// at most limit comments.
type ReviewReader interface {
	Review(ctx context.Context, r Repo, number int, id int64, reviewer string, limit int) (Review, error)
}

// ReviewWriter is implemented by a client that posts a comment review on a
// pull request. The review never approves and never requests a change. A line
// that is not in the diff answers ErrConflict on a forge that checks it.
type ReviewWriter interface {
	CreateReview(ctx context.Context, r Repo, number int, commit, body string, comments []ReviewComment) (url string, err error)
}

// PullFinder is implemented by a client that finds the open pull request of a
// branch of the repository. A pull request from a fork does not count.
type PullFinder interface {
	OpenPullByHead(ctx context.Context, r Repo, branch string) (number int, url string, found bool, err error)
}

// DraftOpener is implemented by a client that opens a pull request as a draft.
type DraftOpener interface {
	OpenDraftPullRequest(ctx context.Context, r Repo, base, head, title, body string) (number int, url string, err error)
}

// pullItem is one entry of a pull request listing.
type pullItem struct {
	pullBody
	Number int `json:"number"`
}

// pullOf returns the pull request of a branch of the base repository.
func pullOf(items []pullItem, branch string) (number int, url string, found bool) {
	for _, p := range items {
		if info := p.info(); info.HeadRef == branch && !info.Fork {
			return p.Number, p.HTMLURL, true
		}
	}
	return 0, "", false
}

// agitRefPrefix starts the head ref that Gitea and Forgejo report for a pull
// request with no head branch. A person with read access can open such a pull
// request (the AGit flow), and its head repository is the base repository.
const agitRefPrefix = "refs/pull/"

// pullBody is the part of a pull request answer that both forge kinds share.
type pullBody struct {
	State   string   `json:"state"`
	Merged  bool     `json:"merged"`
	HTMLURL string   `json:"html_url"`
	Head    pullSide `json:"head"`
	Base    pullSide `json:"base"`
}

type pullSide struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

// info maps the answer. A head with no repository is a deleted fork.
func (p pullBody) info() PullInfo {
	same := p.Head.Repo != nil && p.Base.Repo != nil && p.Base.Repo.FullName != "" &&
		strings.EqualFold(p.Head.Repo.FullName, p.Base.Repo.FullName) &&
		!strings.HasPrefix(p.Head.Ref, agitRefPrefix)
	state := p.State
	if p.Merged {
		state = PullMerged
	}
	return PullInfo{
		State: state, URL: p.HTMLURL,
		HeadSHA: p.Head.SHA, HeadRef: p.Head.Ref,
		BaseSHA: p.Base.SHA, BaseRef: p.Base.Ref,
		Fork: !same,
	}
}

// pullRequest reads one pull request. Both forge kinds serve the same route.
func (c *httpClient) pullRequest(ctx context.Context, r Repo, number int) (PullInfo, error) {
	var out pullBody
	if err := c.getJSON(ctx, repoPath(r)+"/pulls/"+strconv.Itoa(number), nil, &out); err != nil {
		return PullInfo{}, err
	}
	return out.info(), nil
}

// createReview posts one comment review. comments holds the line comments in
// the shape of the forge kind.
func (c *httpClient) createReview(ctx context.Context, r Repo, number int, commit, body string, comments []map[string]any) (string, error) {
	in := map[string]any{"commit_id": commit, "body": body, "event": "COMMENT"}
	if len(comments) > 0 {
		in["comments"] = comments
	}
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	if err := c.sendJSON(ctx, http.MethodPost, repoPath(r)+"/pulls/"+strconv.Itoa(number)+"/reviews", in, &out); err != nil {
		return "", err
	}
	return out.HTMLURL, nil
}

// OwnerScope is implemented by a client whose forge can say whether the
// credential sees every repository of an owner, private ones included. The
// operator asks for it before it treats a 404 as a gone repository. A client that does not
// implement it never confirms a gone repository.
type OwnerScope interface {
	SeesAllOwnerRepos(ctx context.Context, owner string) (bool, error)
}

// statusPageSize is the page size of a commit-status listing. maxStatusPages
// bounds how many pages one listing reads. A listing past the bound answers
// ErrListingTruncated, so no matching status is skipped silently.
const (
	statusPageSize = 50
	maxStatusPages = 20
)

// readStatusPages collects the contexts of a combined commit status listing.
// fetch reads one page and reports its statuses and the total count the forge
// states, or zero when it states none. Duplicate contexts are dropped, so a
// forge that ignores the page parameter cannot repeat a status. The listing
// ends when the total is reached, when a page adds no new context, or when a
// short page ends it. A listing still open after maxStatusPages answers
// ErrListingTruncated.
func readStatusPages(fetch func(page int) (items []CommitStatus, total int, err error)) ([]CommitStatus, error) {
	seen := map[string]bool{}
	res := []CommitStatus{}
	for page := 1; page <= maxStatusPages; page++ {
		items, total, err := fetch(page)
		if err != nil {
			return nil, err
		}
		added := 0
		for _, s := range items {
			if seen[s.Context] {
				continue
			}
			seen[s.Context] = true
			res = append(res, s)
			added++
		}
		if total > 0 && len(res) >= total {
			return res, nil
		}
		if added == 0 {
			// A repeated page, with the total still open, means the forge
			// does not page this listing. The contexts it holds are not all.
			if total > len(res) {
				return nil, ErrListingTruncated
			}
			return res, nil
		}
		if total == 0 && len(items) < statusPageSize {
			return res, nil
		}
	}
	return nil, ErrListingTruncated
}

// Commit status states that Varroa writes or reads.
const (
	StatePending = "pending"
	StateError   = "error"
	StateSuccess = "success"
	StateFailure = "failure"
)

// canPush maps the answer of a write that the forge can never do. The forge checks the
// permission of the token first. An answer about the request itself or about an
// archived repository (423) thus proves the permission.
func canPush(err error) (bool, error) {
	var se *StatusError
	switch {
	case err == nil, errors.Is(err, ErrConflict), errors.As(err, &se) && se.Status == http.StatusLocked:
		return true, nil
	case errors.Is(err, ErrTokenPermission):
		return false, nil
	}
	return false, err
}

// CommitStatus is one status on a commit. Context names the check and
// TargetURL links to the build that reports it.
type CommitStatus struct {
	Context     string
	State       string
	TargetURL   string
	Description string
}

// Issue is an issue that a forge created.
type Issue struct {
	Number int
	URL    string
}

// ErrNoSuchLabel reports a label name that the repository does not carry.
var ErrNoSuchLabel = errors.New("label not found in the repository")

// LabelError names the label that the repository does not carry. It matches
// ErrNoSuchLabel with errors.Is.
type LabelError struct {
	Name string
}

// Error names the label.
func (e *LabelError) Error() string {
	return fmt.Sprintf("label %q not found in the repository", e.Name)
}

// Is matches ErrNoSuchLabel.
func (e *LabelError) Is(target error) bool { return target == ErrNoSuchLabel }

// StatusError reports an HTTP status that has no sentinel error. It never
// holds the response body.
type StatusError struct {
	Status int
}

// Error returns the status code only.
func (e *StatusError) Error() string {
	return "forge: HTTP " + strconv.Itoa(e.Status)
}

// RateLimitError reports a forge 403 or 429 that a rate limit caused. Reset
// is the time the forge states for a retry. It is zero when the forge states
// no time. It never matches ErrForbidden, so no credential fallback runs.
type RateLimitError struct {
	Status int
	Reset  time.Time
}

// Error names the status and the reset time. It never holds the response body.
func (e *RateLimitError) Error() string {
	if e.Reset.IsZero() {
		return fmt.Sprintf("forge: rate limited (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("forge: rate limited (HTTP %d) until %s", e.Status, e.Reset.UTC().Format(time.RFC3339))
}

// Detect names the forge API that answers on host. The host github.com
// needs no request. Any other host must answer the Gitea version route.
func Detect(ctx context.Context, h *http.Client, host string) (Kind, error) {
	if host == "github.com" {
		return KindGitHub, nil
	}
	return detectGitea(ctx, h, host)
}

// New returns the client for kind on host. The token authenticates every
// request, and h carries the transport rules of NewHTTPClient.
func New(kind Kind, host string, token Token, h *http.Client) Client {
	switch kind {
	case KindGitHub:
		return newClient(KindGitHub, githubAPIBase(host), token, h)
	case KindGitea:
		return newClient(KindGitea, "https://"+hostURL(host)+"/api/v1", token, h)
	}
	return nil
}

// githubAPIBase returns the API address of a GitHub host. GitHub Enterprise Server
// serves its REST API under /api/v3.
func githubAPIBase(host string) string {
	if host == "" || strings.EqualFold(host, "github.com") {
		return "https://api.github.com"
	}
	return "https://" + hostURL(host) + "/api/v3"
}

// hostURL returns host in the form a URL takes. An IPv6 literal needs brackets,
// or its colons read as a port.
func hostURL(host string) string {
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// newClient builds the client for kind over apiBase. Tests use it to point a
// client at an httptest server.
func newClient(kind Kind, apiBase string, token Token, h *http.Client) Client {
	switch kind {
	case KindGitHub:
		return &githubClient{httpClient: githubHTTP(apiBase, token, h)}
	case KindGitea:
		return &giteaClient{httpClient: &httpClient{base: apiBase, auth: "token ", token: token, h: h}}
	}
	return nil
}

// githubHTTP returns the request code with the headers of the GitHub API.
func githubHTTP(apiBase string, token Token, h *http.Client) *httpClient {
	return &httpClient{base: apiBase, auth: "Bearer ", token: token, h: h, hdr: http.Header{
		"Accept":               []string{"application/vnd.github+json"},
		"X-Github-Api-Version": []string{"2022-11-28"},
	}}
}
