package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
)

// TestCanPush pins the answers of each forge. Only an answer that names the token proves
// that the token cannot push.
func TestCanPush(t *testing.T) {
	const (
		noPermission = `{"message":"Resource not accessible by personal access token"}`
		noScope      = `{"message":"token does not have at least one of required scope(s): [write:repository]"}`
	)
	type answer struct {
		status int
		body   string
		want   bool
		err    error
	}
	limited, fault := &RateLimitError{}, &StatusError{}
	for name, tc := range map[string]struct {
		client  func(*testing.T, map[string]http.HandlerFunc) Client
		route   string
		body    map[string]string
		answers map[string]answer
	}{
		"github": {
			client: githubClientFor,
			route:  "POST /repos/o/r/git/refs",
			body:   map[string]string{"ref": "refs/heads/varroa-push-test", "sha": "0000000000000000000000000000000000000000"},
			answers: map[string]answer{
				"may push":           {422, `{"message":"Object does not exist"}`, true, nil},
				"empty repository":   {409, `{"message":"Git Repository is empty."}`, true, nil},
				"personal token":     {403, noPermission, false, nil},
				"installation token": {403, `{"message":"Resource not accessible by integration"}`, false, nil},
				"archived":           {403, `{"message":"Repository was archived so is read-only."}`, false, ErrForbidden},
				"not visible":        {404, `{"message":"Not Found"}`, false, ErrNotFound},
				"expired":            {401, `{"message":"Bad credentials"}`, false, ErrAuth},
				"secondary limit":    {403, `{"message":"You have exceeded a secondary rate limit"}`, false, limited},
				"forge fault":        {502, noPermission, false, fault},
			},
		},
		"gitea": {
			client: giteaClientFor,
			route:  "POST /repos/o/r/branches",
			body:   map[string]string{},
			answers: map[string]answer{
				"may push":     {422, `{"message":"[BranchName]: Required"}`, true, nil},
				"archived":     {423, `{"message":"repo is archived"}`, true, nil},
				"read scope":   {403, noScope, false, nil},
				"read account": {403, `{"message":"user should have a permission to write to a repo"}`, false, ErrForbidden},
				"forge fault":  {500, noScope, false, fault},
			},
		},
	} {
		for kind, a := range tc.answers {
			t.Run(name+"/"+kind, func(t *testing.T) {
				c := tc.client(t, map[string]http.HandlerFunc{tc.route: func(w http.ResponseWriter, r *http.Request) {
					var got map[string]string
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != len(tc.body) {
						t.Errorf("body = %v, %v; want %v", got, err, tc.body)
					}
					for k, v := range tc.body {
						if got[k] != v {
							t.Errorf("%s = %q, want %q", k, got[k], v)
						}
					}
					textReply(a.status, a.body)(w, r)
				}})
				got, err := c.CanPush(context.Background(), testRepo)
				ok := errors.Is(err, a.err)
				switch a.err {
				case error(limited):
					ok = errors.As(err, new(*RateLimitError))
				case error(fault):
					ok = errors.As(err, new(*StatusError))
				}
				if got != a.want || !ok {
					t.Fatalf("CanPush = %v, %v; want %v, %v", got, err, a.want, a.err)
				}
				if err != nil && strings.Contains(err.Error(), "message") {
					t.Errorf("the error %q holds the body", err)
				}
			})
		}
	}
}

// TestGitHub_TokenReadsOnly pins the proof for each kind of token. A route that a case
// does not name fails the test, so each case also pins the calls.
func TestGitHub_TokenReadsOnly(t *testing.T) {
	const (
		write     = "POST /repos/o/r/git/refs"
		selection = "GET /repos/o/r/collaborators"
		files     = "GET /repos/o/r/git/ref/heads/main"
		pat       = "github_pat_x"
		app       = "ghs_x"
	)
	var (
		named   = textReply(403, `{"message":"Resource not accessible by personal access token"}`)
		named2  = textReply(403, `{"message":"Resource not accessible by integration"}`)
		role    = textReply(403, `{"message":"Must have push access to view repository collaborators."}`)
		listed  = jsonReply(`[{"login":"a"}]`)
		mayPush = textReply(422, `{"message":"Object does not exist"}`)
		limited = textReply(429, "")
		branch  = jsonReply(`{"object":{"sha":"` + testSHA + `"}}`)
	)
	scopes := func(s string) []string { return []string{s} }
	for name, tc := range map[string]struct {
		token string
		// scopes is nil when the answer has no list.
		scopes  []string
		private bool
		routes  map[string]http.HandlerFunc
		want    bool
		err     error
	}{
		"fine-grained, read":                {pat, nil, true, map[string]http.HandlerFunc{write: named, selection: listed, files: branch}, true, nil},
		"fine-grained, read, public":        {pat, nil, false, map[string]http.HandlerFunc{write: named, selection: listed}, true, nil},
		"fine-grained, write":               {pat, nil, true, map[string]http.HandlerFunc{write: mayPush}, false, nil},
		"fine-grained, not selected":        {pat, nil, false, map[string]http.HandlerFunc{write: named, selection: named}, false, nil},
		"fine-grained, read account":        {pat, nil, true, map[string]http.HandlerFunc{write: named, selection: role, files: branch}, true, nil},
		"fine-grained, no Contents":         {pat, nil, true, map[string]http.HandlerFunc{write: named, selection: listed, files: named}, false, ErrForbidden},
		"fine-grained, empty repository":    {pat, nil, true, map[string]http.HandlerFunc{write: named, selection: listed, files: textReply(409, "")}, true, nil},
		"fine-grained, archived":            {pat, nil, true, map[string]http.HandlerFunc{write: textReply(403, "archived")}, false, ErrForbidden},
		"fine-grained, selection not known": {pat, nil, false, map[string]http.HandlerFunc{write: named, selection: limited}, false, &RateLimitError{}},
		"fine-grained, no selection answer": {pat, nil, false, map[string]http.HandlerFunc{write: named, selection: textReply(404, "")}, false, ErrNotFound},
		"installation, read":                {app, nil, true, map[string]http.HandlerFunc{write: named2, selection: listed, files: branch}, true, nil},
		"installation, write":               {app, nil, true, map[string]http.HandlerFunc{write: mayPush}, false, nil},
		"installation, not selected":        {app, nil, false, map[string]http.HandlerFunc{write: named2, selection: named2}, false, nil},
		"classic, no scope":                 {"ghp_x", scopes(""), false, nil, true, nil},
		"classic, other scopes":             {"ghp_x", scopes("read:org, repo:status"), false, nil, true, nil},
		"classic, repo":                     {"ghp_x", scopes("read:org, repo"), true, nil, false, nil},
		"classic, public_repo":              {"ghp_x", scopes("public_repo"), false, nil, false, nil},
		"classic, workflow":                 {"ghp_x", scopes("workflow"), false, nil, false, nil},
		"classic, no list":                  {"ghp_x", nil, false, nil, false, nil},
		"OAuth, repo":                       {"gho_x", scopes("repo"), false, nil, false, nil},
		"App user token with an empty list": {"ghu_x", scopes(""), false, nil, false, nil},
		"unknown token with an empty list":  {"0123abcd", scopes(""), false, nil, false, nil},
		"fine-grained with an empty list":   {pat, scopes(""), true, map[string]http.HandlerFunc{write: mayPush}, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			routes := map[string]http.HandlerFunc{"GET /repos/o/r": func(w http.ResponseWriter, r *http.Request) {
				if tc.scopes != nil {
					w.Header()["X-Oauth-Scopes"] = tc.scopes
				}
				jsonReply(fmt.Sprintf(`{"default_branch":"main","private":%t,"permissions":{"push":true}}`, tc.private))(w, r)
			}}
			maps.Copy(routes, tc.routes)
			srv := serveRoutes(t, routes)
			c := newClient(KindGitHub, srv.URL, NewToken([]byte(tc.token)), srv.Client())
			info, err := c.Repository(context.Background(), testRepo)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.TokenReadsOnly(context.Background(), testRepo, info)
			ok := errors.Is(err, tc.err)
			if _, limit := tc.err.(*RateLimitError); limit {
				ok = errors.As(err, new(*RateLimitError))
			}
			if got != tc.want || !ok {
				t.Fatalf("TokenReadsOnly = %v, %v; want %v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// TestGitea_TokenReadsOnly checks that only the missing scope is a proof.
func TestGitea_TokenReadsOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   bool
		err    error
	}{
		"read scope":                {403, `{"message":"token does not have at least one of required scope(s)"}`, true, nil},
		"write scope":               {422, `{"message":"[BranchName]: Required"}`, false, nil},
		"write scope, archived":     {423, `{"message":"repo is archived"}`, false, nil},
		"write scope, read account": {403, `{"message":"user should have a permission to write to a repo"}`, false, ErrForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			c := giteaClientFor(t, map[string]http.HandlerFunc{"POST /repos/o/r/branches": textReply(tc.status, tc.body)})
			got, err := c.TokenReadsOnly(context.Background(), testRepo, Info{})
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("TokenReadsOnly = %v, %v; want %v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
