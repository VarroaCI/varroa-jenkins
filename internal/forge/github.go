package forge

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// githubRawHeader selects the raw file body of the contents endpoint.
var githubRawHeader = http.Header{"Accept": {"application/vnd.github.raw"}}

// githubClient implements Client for the GitHub REST API.
type githubClient struct {
	*httpClient
}

// Repository returns the default branch and the push right of the account. For the
// token of a GitHub App installation, GitHub always answers no push right.
func (g *githubClient) Repository(ctx context.Context, r Repo) (Info, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
		Private       bool   `json:"private"`
		Permissions   struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	resp, err := g.do(ctx, http.MethodGet, repoPath(r), nil, nil, nil)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := decodeJSON(resp.Body, &out); err != nil {
		return Info{}, err
	}
	return Info{
		DefaultBranch: out.DefaultBranch,
		Push:          out.Permissions.Push,
		Private:       out.Private,
		ReadScopes:    readScopes(resp.Header),
	}, nil
}

// readScopes reports whether GitHub lists the scopes of the token and none of them
// writes a file or deletes a repository. An empty list is a token with no scope.
func readScopes(h http.Header) bool {
	lists := h.Values("X-OAuth-Scopes")
	for _, s := range strings.Split(strings.Join(lists, ","), ",") {
		switch strings.TrimSpace(s) {
		case "repo", "public_repo", "workflow", "delete_repo":
			return false
		}
	}
	return len(lists) > 0
}

// CanPush asks for a branch at the commit with the id zero. No repository holds that
// commit, so GitHub creates no branch.
func (g *githubClient) CanPush(ctx context.Context, r Repo) (bool, error) {
	return canPush(g.CreateBranch(ctx, r, "varroa-push-test", strings.Repeat("0", 40)))
}

// TokenReadsOnly selects the proof by the documented prefix of the token.
//
// A classic or OAuth token holds scopes, and a scope counts for each repository. A
// fine-grained or installation token holds the same permissions for each repository
// that it selects. The write test proves them only for a selected repository, because
// GitHub gives the same answer for a public repository that the token does not select.
// The list of the collaborators needs only the Metadata permission, which each such
// token has for a selected repository.
//
// Each other token is refused. The user token of a GitHub App (ghu_) can hold other
// permissions in each installation, and GitHub sends an empty scope list for it.
func (g *githubClient) TokenReadsOnly(ctx context.Context, r Repo, info Info) (bool, error) {
	if g.token.hasPrefix("ghp_", "gho_") {
		return info.ReadScopes, nil
	}
	if !g.token.hasPrefix("github_pat_", "ghs_") {
		return false, nil
	}
	if push, err := g.CanPush(ctx, r); push || err != nil {
		return false, err
	}
	err := g.getJSON(ctx, repoPath(r)+"/collaborators", url.Values{"per_page": {"1"}}, new(json.RawMessage))
	switch {
	case errors.Is(err, ErrTokenPermission):
		return false, nil
	case errors.Is(err, ErrForbidden):
		// The role of the account cannot list the collaborators.
	case err != nil:
		return false, err
	}
	if !info.Private {
		return true, nil
	}
	// A token with no Contents permission also passes the two tests.
	_, _, err = g.BranchHead(ctx, r, info.DefaultBranch)
	if errors.Is(err, ErrConflict) {
		err = nil // GitHub answers 409 for an empty repository.
	}
	return err == nil, err
}

// BranchHead returns the head commit of a branch.
func (g *githubClient) BranchHead(ctx context.Context, r Repo, branch string) (string, bool, error) {
	var out struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := g.getJSON(ctx, repoPath(r)+"/git/ref/heads/"+escapePath(branch), nil, &out)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return out.Object.SHA, true, nil
}

// Resolve returns the full commit SHA of a revision.
func (g *githubClient) Resolve(ctx context.Context, r Repo, revision string) (string, error) {
	hdr := http.Header{"Accept": {"application/vnd.github.sha"}}
	resp, err := g.do(ctx, http.MethodGet, repoPath(r)+"/commits/"+escapePath(revision), nil, nil, hdr)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSpace(string(b)))
	if !isSHA(sha) {
		return "", errors.New("forge: revision did not resolve to a commit")
	}
	return sha, nil
}

// Read returns a directory listing or the first bytes of a file.
func (g *githubClient) Read(ctx context.Context, r Repo, sha, path string, limit int) (Entry, error) {
	return g.read(ctx, repoPath(r), sha, path, limit, "/contents/", githubRawHeader)
}

// CreateBranch creates a branch at fromSHA.
func (g *githubClient) CreateBranch(ctx context.Context, r Repo, branch, fromSHA string) error {
	in := map[string]string{"ref": "refs/heads/" + branch, "sha": fromSHA}
	return g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/git/refs", in, nil)
}

// PutFile creates or replaces one file on branch in one commit.
func (g *githubClient) PutFile(ctx context.Context, r Repo, branch, path string, content []byte, message string) error {
	repo := repoPath(r)
	sha, err := g.existingBlob(ctx, repo, branch, path)
	if err != nil {
		return err
	}
	in := map[string]string{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
	}
	if sha != "" {
		in["sha"] = sha
	}
	return g.sendJSON(ctx, http.MethodPut, repo+"/contents/"+escapePath(path), in, nil)
}

// OpenPullRequest opens a pull request from head into base.
func (g *githubClient) OpenPullRequest(ctx context.Context, r Repo, base, head, title, bodyText string) (PullRequest, error) {
	in := map[string]string{"title": title, "body": bodyText, "head": head, "base": base}
	var out struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/pulls", in, &out); err != nil {
		return PullRequest{}, err
	}
	return PullRequest{URL: out.HTMLURL, Number: out.Number}, nil
}

// OpenPullByHead finds the open pull request of a branch.
func (g *githubClient) OpenPullByHead(ctx context.Context, r Repo, branch string) (number int, link string, found bool, err error) {
	var items []pullItem
	q := url.Values{"state": {"open"}, "head": {r.Owner + ":" + branch}}
	if err := g.getJSON(ctx, repoPath(r)+"/pulls", q, &items); err != nil {
		return 0, "", false, err
	}
	number, link, found = pullOf(items, branch)
	return number, link, found, nil
}

// OpenDraftPullRequest opens a draft pull request from head into base.
func (g *githubClient) OpenDraftPullRequest(ctx context.Context, r Repo, base, head, title, bodyText string) (number int, link string, err error) {
	in := map[string]any{"title": title, "body": bodyText, "head": head, "base": base, "draft": true}
	var out pullItem
	if err := g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/pulls", in, &out); err != nil {
		return 0, "", err
	}
	return out.Number, out.HTMLURL, nil
}

// CreateIssue opens an issue. The labels are sent by name, which GitHub
// accepts for a label that the repository carries.
func (g *githubClient) CreateIssue(ctx context.Context, r Repo, title, bodyText string, labels []string) (Issue, error) {
	in := map[string]any{"title": title, "body": bodyText}
	if len(labels) > 0 {
		in["labels"] = labels
	}
	var out struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/issues", in, &out); err != nil {
		return Issue{}, err
	}
	return Issue{Number: out.Number, URL: out.HTMLURL}, nil
}

// CollaboratorPermission returns the repository permission of login. A user
// with no access answers none. GitHub reports maintain as write, so an
// answer of write covers maintain too.
func (g *githubClient) CollaboratorPermission(ctx context.Context, r Repo, login string) (string, error) {
	var out struct {
		Permission string `json:"permission"`
	}
	err := g.getJSON(ctx, repoPath(r)+"/collaborators/"+url.PathEscape(login)+"/permission", nil, &out)
	if errors.Is(err, ErrNotFound) {
		return "none", nil
	}
	if err != nil {
		return "", err
	}
	return out.Permission, nil
}

// PullRequest reads the commits and the branches of one pull request.
func (g *githubClient) PullRequest(ctx context.Context, r Repo, number int) (PullInfo, error) {
	return g.pullRequest(ctx, r, number)
}

// Review reads one review and its line comments. An outdated comment has only the line
// of the commit that it was written on.
func (g *githubClient) Review(ctx context.Context, r Repo, number int, id int64, _ string, limit int) (Review, error) {
	p := repoPath(r) + "/pulls/" + strconv.Itoa(number) + "/reviews/" + strconv.FormatInt(id, 10)
	var head struct {
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := g.getJSON(ctx, p, nil, &head); err != nil {
		return Review{}, err
	}
	var comments []struct {
		Path         string `json:"path"`
		Line         int    `json:"line"`
		OriginalLine int    `json:"original_line"`
		Body         string `json:"body"`
	}
	if err := g.getJSON(ctx, p+"/comments", url.Values{"per_page": {strconv.Itoa(limit)}}, &comments); err != nil {
		return Review{}, err
	}
	out := Review{Reviewer: head.User.Login, Body: head.Body, URL: head.HTMLURL}
	for _, c := range comments {
		out.Comments = append(out.Comments, ReviewComment{Path: c.Path, Line: cmp.Or(c.Line, c.OriginalLine), Body: c.Body})
	}
	return out, nil
}

// CreateReview posts one comment review. GitHub answers 422 for a line that is
// not in the diff, and that status is ErrConflict.
func (g *githubClient) CreateReview(ctx context.Context, r Repo, number int, commit, body string, comments []ReviewComment) (string, error) {
	lines := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		lines = append(lines, map[string]any{"path": c.Path, "line": c.Line, "side": "RIGHT", "body": c.Body})
	}
	return g.createReview(ctx, r, number, commit, body, lines)
}

// DeleteBranch deletes a branch.
func (g *githubClient) DeleteBranch(ctx context.Context, r Repo, branch string) error {
	return g.sendJSON(ctx, http.MethodDelete, repoPath(r)+"/git/refs/heads/"+escapePath(branch), nil, nil)
}

// CommitStatuses returns the latest status of each context on sha. The
// combined endpoint is read page by page.
func (g *githubClient) CommitStatuses(ctx context.Context, r Repo, sha string) ([]CommitStatus, error) {
	return readStatusPages(func(page int) ([]CommitStatus, int, error) {
		var out struct {
			TotalCount int `json:"total_count"`
			Statuses   []struct {
				Context     string `json:"context"`
				State       string `json:"state"`
				TargetURL   string `json:"target_url"`
				Description string `json:"description"`
			} `json:"statuses"`
		}
		q := url.Values{"per_page": {strconv.Itoa(statusPageSize)}, "page": {strconv.Itoa(page)}}
		if err := g.getJSON(ctx, repoPath(r)+"/commits/"+escapePath(sha)+"/status", q, &out); err != nil {
			return nil, 0, err
		}
		items := make([]CommitStatus, 0, len(out.Statuses))
		for _, s := range out.Statuses {
			items = append(items, CommitStatus{Context: s.Context, State: s.State, TargetURL: s.TargetURL, Description: s.Description})
		}
		return items, out.TotalCount, nil
	})
}

// SetCommitStatus writes one status on sha.
func (g *githubClient) SetCommitStatus(ctx context.Context, r Repo, sha string, s CommitStatus) error {
	in := map[string]string{
		"state":       s.State,
		"target_url":  s.TargetURL,
		"description": s.Description,
		"context":     s.Context,
	}
	return g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/statuses/"+escapePath(sha), in, nil)
}
