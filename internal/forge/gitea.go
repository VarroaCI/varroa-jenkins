package forge

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
)

// giteaClient implements Client for a Gitea-API forge.
type giteaClient struct {
	*httpClient
}

// detectGitea probes the Gitea version route on host. A JSON body with a
// version string answers KindGitea. Any other answer is ErrUnsupported.
func detectGitea(ctx context.Context, h *http.Client, host string) (Kind, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var answered atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { answered.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostURL(host)+"/api/v1/version", nil)
	if err != nil {
		return "", fmt.Errorf("forge: build detect request: %w", err)
	}
	resp, err := h.Do(req)
	if err != nil {
		return "", fmt.Errorf("forge: detect: %w", clientError(err, answered.Load()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", ErrUnsupported
	}
	var out struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out); err != nil || out.Version == "" {
		return "", ErrUnsupported
	}
	return KindGitea, nil
}

// giteaRawPrefix is the raw file endpoint of the Gitea API.
const giteaRawPrefix = "/raw/"

// Repository returns the default branch and the push right of the account.
func (g *giteaClient) Repository(ctx context.Context, r Repo) (Info, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
		Permissions   struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	if err := g.getJSON(ctx, repoPath(r), nil, &out); err != nil {
		return Info{}, err
	}
	return Info{DefaultBranch: out.DefaultBranch, Push: out.Permissions.Push}, nil
}

// CanPush asks for a branch with no name. The forge checks the scope of the token and
// the right of the account first, and it then refuses the request.
func (g *giteaClient) CanPush(ctx context.Context, r Repo) (bool, error) {
	return canPush(g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/branches", struct{}{}, nil))
}

// TokenReadsOnly needs only the write test, because a scope counts for each repository.
// The answer of Repository proves the read scope. Each refusal that does not name the
// scope means that the token holds the write scope.
func (g *giteaClient) TokenReadsOnly(ctx context.Context, r Repo, _ Info) (bool, error) {
	push, err := g.CanPush(ctx, r)
	return err == nil && !push, err
}

// SeesAllOwnerRepos reports whether the credential sees every repository
// that owner holds. It answers true for a site administrator, for the owner
// account itself, and for an organization owner, and only when the
// credential also lists one private repository of the owner. A public-only
// token answers false. An owner with no visible private repository answers
// false. A lookup error answers false with the error.
func (g *giteaClient) SeesAllOwnerRepos(ctx context.Context, owner string) (bool, error) {
	var me struct {
		ID      int64  `json:"id"`
		Login   string `json:"login"`
		IsAdmin bool   `json:"is_admin"`
	}
	if err := g.getJSON(ctx, "/user", nil, &me); err != nil {
		return false, err
	}
	if me.Login == "" {
		return false, errors.New("forge: the credential reports no login")
	}
	var ownerID int64
	switch {
	case strings.EqualFold(me.Login, owner):
		ownerID = me.ID
	case me.IsAdmin:
		// The owner ID is looked up below.
	default:
		var perm struct {
			IsOwner bool `json:"is_owner"`
		}
		p := "/users/" + url.PathEscape(me.Login) + "/orgs/" + url.PathEscape(owner) + "/permissions"
		if err := g.getJSON(ctx, p, nil, &perm); err != nil {
			return false, err
		}
		if !perm.IsOwner {
			return false, nil
		}
	}
	return g.readsPrivateOwnerRepo(ctx, owner, ownerID)
}

// readsPrivateOwnerRepo reports whether the credential lists at least one
// private repository of owner. A public-only token lists none, so it never
// proves private read access. An owner with no visible private repository
// answers false. ownerID is zero when the caller does not know it.
func (g *giteaClient) readsPrivateOwnerRepo(ctx context.Context, owner string, ownerID int64) (bool, error) {
	if ownerID == 0 {
		var u struct {
			ID int64 `json:"id"`
		}
		if err := g.getJSON(ctx, "/users/"+url.PathEscape(owner), nil, &u); err != nil {
			return false, err
		}
		if u.ID == 0 {
			return false, errors.New("forge: the owner reports no id")
		}
		ownerID = u.ID
	}
	q := url.Values{
		"uid":        {strconv.FormatInt(ownerID, 10)},
		"exclusive":  {"true"},
		"is_private": {"true"},
		"limit":      {"1"},
	}
	var out struct {
		OK   bool `json:"ok"`
		Data []struct {
			Private bool `json:"private"`
		} `json:"data"`
	}
	if err := g.getJSON(ctx, "/repos/search", q, &out); err != nil {
		return false, err
	}
	for _, r := range out.Data {
		if r.Private {
			return true, nil
		}
	}
	return false, nil
}

// BranchHead returns the head commit of a branch.
func (g *giteaClient) BranchHead(ctx context.Context, r Repo, branch string) (string, bool, error) {
	var out struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	err := g.getJSON(ctx, repoPath(r)+"/branches/"+escapePath(branch), nil, &out)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return out.Commit.ID, true, nil
}

// Resolve returns the full commit SHA of a revision.
func (g *giteaClient) Resolve(ctx context.Context, r Repo, revision string) (string, error) {
	q := url.Values{"stat": {"false"}, "verification": {"false"}, "files": {"false"}}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := g.getJSON(ctx, repoPath(r)+"/git/commits/"+escapePath(revision), q, &out); err != nil {
		return "", err
	}
	sha := strings.ToLower(out.SHA)
	if !isSHA(sha) {
		return "", errors.New("forge: revision did not resolve to a commit")
	}
	return sha, nil
}

// Read returns a directory listing or the first bytes of a file.
func (g *giteaClient) Read(ctx context.Context, r Repo, sha, path string, limit int) (Entry, error) {
	return g.read(ctx, repoPath(r), sha, path, limit, giteaRawPrefix, nil)
}

// CreateBranch creates a branch at fromSHA.
func (g *giteaClient) CreateBranch(ctx context.Context, r Repo, branch, fromSHA string) error {
	in := map[string]string{"new_branch_name": branch, "old_ref_name": fromSHA}
	return g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/branches", in, nil)
}

// PutFile creates or replaces one file on branch in one commit.
func (g *giteaClient) PutFile(ctx context.Context, r Repo, branch, path string, content []byte, message string) error {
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
	method := http.MethodPost
	if sha != "" {
		in["sha"] = sha
		method = http.MethodPut
	}
	return g.sendJSON(ctx, method, repo+"/contents/"+escapePath(path), in, nil)
}

// OpenPullRequest opens a pull request from head into base.
func (g *giteaClient) OpenPullRequest(ctx context.Context, r Repo, base, head, title, bodyText string) (PullRequest, error) {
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

// maxPullPages bounds the listing that OpenPullByHead reads. The most recent
// pull requests come first. Past the bound, Gitea refuses a second pull request
// for the same branches, so the caller gets an error and no duplicate.
const maxPullPages = 20

// OpenPullByHead finds the open pull request of a branch. Gitea has no filter for
// the head branch.
func (g *giteaClient) OpenPullByHead(ctx context.Context, r Repo, branch string) (number int, link string, found bool, err error) {
	for page := 1; page <= maxPullPages; page++ {
		var items []pullItem
		q := url.Values{"state": {"open"}, "sort": {"recentupdate"}, "limit": {"50"}, "page": {strconv.Itoa(page)}}
		if err := g.getJSON(ctx, repoPath(r)+"/pulls", q, &items); err != nil {
			return 0, "", false, err
		}
		if number, link, found = pullOf(items, branch); found || len(items) == 0 {
			break
		}
	}
	return number, link, found, nil
}

// OpenDraftPullRequest opens a pull request from head into base. Gitea and
// Forgejo read the title prefix as the draft mark.
func (g *giteaClient) OpenDraftPullRequest(ctx context.Context, r Repo, base, head, title, bodyText string) (number int, link string, err error) {
	pr, err := g.OpenPullRequest(ctx, r, base, head, "WIP: "+title, bodyText)
	return pr.Number, pr.URL, err
}

// PullRequest reads the commits and the branches of one pull request.
func (g *giteaClient) PullRequest(ctx context.Context, r Repo, number int) (PullInfo, error) {
	return g.pullRequest(ctx, r, number)
}

// The pages of the list of reviews that Review reads.
const (
	reviewPages    = 4
	reviewPageSize = 50
)

// Review reads one review and its line comments. The event of Gitea and Forgejo holds no
// review id, so an id of 0 is the usual case.
func (g *giteaClient) Review(ctx context.Context, r Repo, number int, id int64, reviewer string, limit int) (Review, error) {
	list := repoPath(r) + "/pulls/" + strconv.Itoa(number) + "/reviews"
	type review struct {
		ID      int64  `json:"id"`
		State   string `json:"state"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		User    *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	var found review
	for page := 1; page <= reviewPages; page++ {
		var rows []review
		q := url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(reviewPageSize)}}
		if err := g.getJSON(ctx, list, q, &rows); err != nil {
			return Review{}, err
		}
		for _, v := range rows {
			if v.User == nil || v.ID <= found.ID || !strings.EqualFold(v.User.Login, reviewer) ||
				v.State != "REQUEST_CHANGES" || (id != 0 && v.ID != id) {
				continue
			}
			found = v
		}
		if len(rows) < reviewPageSize {
			break
		}
	}
	if found.ID == 0 {
		return Review{}, ErrNotFound
	}
	var comments []struct {
		Path    string `json:"path"`
		Line    int    `json:"position"`
		OldLine int    `json:"original_position"`
		Body    string `json:"body"`
	}
	if err := g.getJSON(ctx, list+"/"+strconv.FormatInt(found.ID, 10)+"/comments", nil, &comments); err != nil {
		return Review{}, err
	}
	out := Review{Reviewer: found.User.Login, Body: found.Body, URL: found.HTMLURL}
	for _, c := range comments[:min(limit, len(comments))] {
		out.Comments = append(out.Comments, ReviewComment{Path: c.Path, Line: cmp.Or(c.Line, c.OldLine), Body: c.Body})
	}
	return out, nil
}

// CreateReview posts one comment review. Gitea names the line of the new file
// version new_position.
func (g *giteaClient) CreateReview(ctx context.Context, r Repo, number int, commit, body string, comments []ReviewComment) (string, error) {
	lines := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		lines = append(lines, map[string]any{"path": c.Path, "new_position": c.Line, "body": c.Body})
	}
	return g.createReview(ctx, r, number, commit, body, lines)
}

// CollaboratorPermission returns the repository permission of login. A user
// that the forge does not know answers none. Gitea answers owner for the owner
// of the repository, and that value is reported as admin. The route needs a
// credential with administration access to the repository, else it answers 403.
func (g *giteaClient) CollaboratorPermission(ctx context.Context, r Repo, login string) (string, error) {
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
	if out.Permission == "owner" {
		return "admin", nil
	}
	return out.Permission, nil
}

// DeleteBranch deletes a branch.
func (g *giteaClient) DeleteBranch(ctx context.Context, r Repo, branch string) error {
	return g.sendJSON(ctx, http.MethodDelete, repoPath(r)+"/branches/"+escapePath(branch), nil, nil)
}

// CommitStatuses returns the latest status of each context on sha. Gitea
// names the state under "status" in the combined endpoint.
func (g *giteaClient) CommitStatuses(ctx context.Context, r Repo, sha string) ([]CommitStatus, error) {
	return readStatusPages(func(page int) ([]CommitStatus, int, error) {
		var out struct {
			TotalCount int `json:"total_count"`
			Statuses   []struct {
				Context     string `json:"context"`
				Status      string `json:"status"`
				State       string `json:"state"`
				TargetURL   string `json:"target_url"`
				Description string `json:"description"`
			} `json:"statuses"`
		}
		q := url.Values{"limit": {strconv.Itoa(statusPageSize)}, "page": {strconv.Itoa(page)}}
		if err := g.getJSON(ctx, repoPath(r)+"/commits/"+url.PathEscape(sha)+"/status", q, &out); err != nil {
			return nil, 0, err
		}
		items := make([]CommitStatus, 0, len(out.Statuses))
		for _, s := range out.Statuses {
			state := s.Status
			if state == "" {
				state = s.State
			}
			items = append(items, CommitStatus{Context: s.Context, State: state, TargetURL: s.TargetURL, Description: s.Description})
		}
		return items, out.TotalCount, nil
	})
}

// SetCommitStatus writes one status on sha.
func (g *giteaClient) SetCommitStatus(ctx context.Context, r Repo, sha string, s CommitStatus) error {
	in := map[string]string{
		"state":       s.State,
		"target_url":  s.TargetURL,
		"description": s.Description,
		"context":     s.Context,
	}
	return g.sendJSON(ctx, http.MethodPost, repoPath(r)+"/statuses/"+url.PathEscape(sha), in, nil)
}
