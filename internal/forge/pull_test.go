package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

// pullClients returns one client of each forge kind for the same routes.
func pullClients(t *testing.T, routes map[string]http.HandlerFunc) map[Kind]Client {
	t.Helper()
	out := map[Kind]Client{}
	for _, k := range []Kind{KindGitHub, KindGitea} {
		srv := serveRoutes(t, routes)
		out[k] = newClient(k, srv.URL, NewToken([]byte("canary-tok")), srv.Client())
	}
	return out
}

func TestPullRequest_ReadsCommitsAndFork(t *testing.T) {
	const base = `"base":{"ref":"main","sha":"b1","repo":{"full_name":"o/r"}}`
	clients := pullClients(t, map[string]http.HandlerFunc{
		"GET /repos/o/r/pulls/1": jsonReply(`{"state":"open","html_url":"https://forge.example/o/r/pulls/1","head":{"ref":"feature","sha":"h1","repo":{"full_name":"O/R"}},` + base + `}`),
		"GET /repos/o/r/pulls/6": jsonReply(`{"state":"closed","merged":false,"html_url":"https://forge.example/o/r/pulls/6","head":{"ref":"feature","sha":"h1","repo":{"full_name":"o/r"}},` + base + `}`),
		"GET /repos/o/r/pulls/7": jsonReply(`{"state":"closed","merged":true,"html_url":"https://forge.example/o/r/pulls/7","head":{"ref":"feature","sha":"h1","repo":{"full_name":"o/r"}},` + base + `}`),
		"GET /repos/o/r/pulls/2": jsonReply(`{"head":{"ref":"feature","sha":"h1","repo":{"full_name":"x/r"}},` + base + `}`),
		"GET /repos/o/r/pulls/3": jsonReply(`{"head":{"ref":"feature","sha":"h1","repo":null},` + base + `}`),
		"GET /repos/o/r/pulls/4": jsonReply(`{"head":{"ref":"refs/pull/4/head","sha":"h1","repo":{"full_name":"o/r"}},` + base + `}`),
		"GET /repos/o/r/pulls/5": textReply(http.StatusNotFound, `{}`),
	})
	for kind, c := range clients {
		r, ok := c.(PullReader)
		if !ok {
			t.Fatalf("the %s client does not implement PullReader", kind)
		}
		for number, fork := range map[int]bool{1: false, 2: true, 3: true, 4: true} {
			got, err := r.PullRequest(context.Background(), testRepo, number)
			if err != nil {
				t.Fatalf("%s #%d: %v", kind, number, err)
			}
			if got.HeadSHA != "h1" || got.BaseSHA != "b1" || got.BaseRef != "main" || got.HeadRef == "" || got.Fork != fork {
				t.Errorf("%s #%d: got %+v, want fork %v", kind, number, got, fork)
			}
		}
		// The state is open, closed, or merged. A merged pull request is closed with merged set.
		for number, want := range map[int]PullInfo{
			1: {State: PullOpen, URL: "https://forge.example/o/r/pulls/1"},
			6: {State: PullClosed, URL: "https://forge.example/o/r/pulls/6"},
			7: {State: PullMerged, URL: "https://forge.example/o/r/pulls/7"},
		} {
			got, err := r.PullRequest(context.Background(), testRepo, number)
			if err != nil {
				t.Fatalf("%s #%d: %v", kind, number, err)
			}
			if got.State != want.State || got.URL != want.URL {
				t.Errorf("%s #%d: state %q url %q, want %q %q", kind, number, got.State, got.URL, want.State, want.URL)
			}
		}
		if _, err := r.PullRequest(context.Background(), testRepo, 5); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: missing pull request: err = %v", kind, err)
		}
	}
}

func TestCreateReview_BodyOfEachForge(t *testing.T) {
	var got map[string]any
	clients := pullClients(t, map[string]http.HandlerFunc{
		"POST /repos/o/r/pulls/7/reviews": func(w http.ResponseWriter, r *http.Request) {
			got = nil
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode: %v", err)
			}
			jsonReply(`{"html_url":"https://git.example.org/o/r/pulls/7#review"}`)(w, r)
		},
		"POST /repos/o/r/pulls/8/reviews": textReply(http.StatusUnprocessableEntity, `{"message":"canary-body"}`),
	})
	for kind, c := range clients {
		w, ok := c.(ReviewWriter)
		if !ok {
			t.Fatalf("the %s client does not implement ReviewWriter", kind)
		}
		link, err := w.CreateReview(context.Background(), testRepo, 7, "h1", "summary", []ReviewComment{{Path: "a.go", Line: 3, Body: "nit"}})
		if err != nil || link == "" {
			t.Fatalf("%s: url %q err %v", kind, link, err)
		}
		if got["commit_id"] != "h1" || got["body"] != "summary" || got["event"] != "COMMENT" {
			t.Errorf("%s: request %v", kind, got)
		}
		line := got["comments"].([]any)[0].(map[string]any)
		want := map[Kind]map[string]any{
			KindGitHub: {"path": "a.go", "line": 3.0, "side": "RIGHT", "body": "nit"},
			KindGitea:  {"path": "a.go", "new_position": 3.0, "body": "nit"},
		}[kind]
		if len(line) != len(want) {
			t.Errorf("%s: comment %v, want %v", kind, line, want)
		}
		for k, v := range want {
			if line[k] != v {
				t.Errorf("%s: comment %s = %v, want %v", kind, k, line[k], v)
			}
		}
		if _, err := w.CreateReview(context.Background(), testRepo, 7, "h1", "summary", nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := got["comments"]; ok {
			t.Errorf("%s: a review with no line comment sends the field comments", kind)
		}
		if _, err := w.CreateReview(context.Background(), testRepo, 8, "h1", "b", nil); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: 422 maps to %v, want ErrConflict", kind, err)
		}
	}
}

func TestGiteaCollaboratorPermission(t *testing.T) {
	c := pullClients(t, map[string]http.HandlerFunc{
		"GET /repos/o/r/collaborators/alice/permission": jsonReply(`{"permission":"write","role_name":"write"}`),
		"GET /repos/o/r/collaborators/olive/permission": jsonReply(`{"permission":"owner"}`),
		"GET /repos/o/r/collaborators/carol/permission": textReply(http.StatusNotFound, `{}`),
		"GET /repos/o/r/collaborators/dave/permission":  textReply(http.StatusForbidden, `{}`),
	})[KindGitea].(PermissionReader)
	for login, want := range map[string]string{"alice": "write", "olive": "admin", "carol": "none"} {
		got, err := c.CollaboratorPermission(context.Background(), testRepo, login)
		if err != nil || got != want {
			t.Errorf("%s: permission = %q err %v, want %q", login, got, err, want)
		}
	}
	if _, err := c.CollaboratorPermission(context.Background(), testRepo, "dave"); !errors.Is(err, ErrForbidden) {
		t.Errorf("403 maps to %v, want ErrForbidden", err)
	}
}

// TestOutcomeUnknown checks which failed write the forge can have done. The
// server stores each review that reaches it.
func TestOutcomeUnknown(t *testing.T) {
	const path = "POST /repos/o/r/pulls/7/reviews"
	hangup := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for name, tc := range map[string]struct {
		reply   http.HandlerFunc
		unknown bool
	}{
		"500":           {textReply(http.StatusInternalServerError, `{}`), true},
		"502":           {textReply(http.StatusBadGateway, `{}`), true},
		"504":           {textReply(http.StatusGatewayTimeout, `{}`), true},
		"a lost answer": {hangup, true},
		"a cut answer":  {jsonReply(`{"html_url":`), true},
		"401":           {textReply(http.StatusUnauthorized, `{}`), false},
		"403":           {textReply(http.StatusForbidden, `{}`), false},
		"404":           {textReply(http.StatusNotFound, `{}`), false},
		"413":           {textReply(http.StatusRequestEntityTooLarge, `{}`), false},
		"422":           {textReply(http.StatusUnprocessableEntity, `{}`), false},
		"429":           {textReply(http.StatusTooManyRequests, `{}`), false},
	} {
		for kind, c := range pullClients(t, map[string]http.HandlerFunc{path: tc.reply}) {
			_, err := c.(ReviewWriter).CreateReview(context.Background(), testRepo, 7, "h1", "b", nil)
			if err == nil || OutcomeUnknown(err) != tc.unknown {
				t.Errorf("%s %s: %v is unknown %v, want %v", kind, name, err, !tc.unknown, tc.unknown)
			}
		}
	}
	if OutcomeUnknown(nil) {
		t.Error("a write with no error is unknown")
	}
}

// TestOutcomeUnknown_NotSent checks the errors before the client has a
// connection: a closed port, and an address that the dial rule refuses.
func TestOutcomeUnknown_NotSent(t *testing.T) {
	srv := serveRoutes(t, nil)
	closed := srv.Client()
	srv.Close()
	for name, h := range map[string]*http.Client{"a closed port": closed, "a refused address": NewHTTPClient()} {
		c := newClient(KindGitea, srv.URL, NewToken([]byte("canary-tok")), h)
		_, err := c.(ReviewWriter).CreateReview(context.Background(), testRepo, 7, "h1", "b", nil)
		if !errors.Is(err, ErrNotSent) || OutcomeUnknown(err) {
			t.Errorf("%s: err = %v, want ErrNotSent", name, err)
		}
	}
	// A label read that fails sends no issue.
	labels := pullClients(t, map[string]http.HandlerFunc{"GET /repos/o/r/labels": textReply(http.StatusBadGateway, `{}`)})[KindGitea]
	if _, err := labels.CreateIssue(context.Background(), testRepo, "t", "b", []string{"bug"}); err == nil || OutcomeUnknown(err) {
		t.Errorf("a failed label read: %v is unknown", err)
	}
}

func TestOpenPullByHead(t *testing.T) {
	const branch = "varroa/fix/4d2a6c8e0f17"
	item := func(number int, ref, repo string) string {
		return fmt.Sprintf(`{"number":%d,"html_url":"https://git.example.org/pulls/%d","head":{"ref":%q,"repo":{"full_name":%q}},"base":{"ref":"main","repo":{"full_name":"o/r"}}}`,
			number, number, ref, repo)
	}
	last := ""
	found := true
	clients := pullClients(t, map[string]http.HandlerFunc{
		"GET /repos/o/r/pulls": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			last = q.Get("head")
			if q.Get("state") != "open" {
				t.Errorf("state = %q, want open", q.Get("state"))
			}
			body := `[` + item(1, branch, "x/r") + `,` + item(2, branch+"-b", "o/r")
			switch page := q.Get("page"); {
			case page == "3":
				body = `[`
			case page != "1" && found:
				body += `,` + item(3, branch, "O/R")
			}
			jsonReply(body+`]`)(w, r)
		},
	})
	for kind, c := range clients {
		found = true
		number, link, ok, err := c.(PullFinder).OpenPullByHead(context.Background(), testRepo, branch)
		if err != nil || !ok || number != 3 || link != "https://git.example.org/pulls/3" {
			t.Errorf("%s: %d, %s, %t, %v; want pull request 3", kind, number, link, ok, err)
		}
		if kind == KindGitHub && last != "o:"+branch {
			t.Errorf("head filter = %q", last)
		}
		found = false
		if _, _, ok, err := c.(PullFinder).OpenPullByHead(context.Background(), testRepo, branch); ok || err != nil {
			t.Errorf("%s: found %t, %v; want no pull request of the repository", kind, ok, err)
		}
	}
}

func TestOpenDraftPullRequest(t *testing.T) {
	var got map[string]any
	clients := pullClients(t, map[string]http.HandlerFunc{
		"POST /repos/o/r/pulls": func(w http.ResponseWriter, r *http.Request) {
			got = nil
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode: %v", err)
			}
			jsonReply(`{"number":7,"html_url":"https://git.example.org/pulls/7"}`)(w, r)
		},
	})
	want := map[Kind]map[string]any{
		KindGitHub: {"title": "T", "body": "B", "head": "h", "base": "main", "draft": true},
		KindGitea:  {"title": "WIP: T", "body": "B", "head": "h", "base": "main"},
	}
	for kind, c := range clients {
		number, link, err := c.(DraftOpener).OpenDraftPullRequest(context.Background(), testRepo, "main", "h", "T", "B")
		if err != nil || number != 7 || link != "https://git.example.org/pulls/7" || !reflect.DeepEqual(got, want[kind]) {
			t.Errorf("%s: %d, %s, %v, body %v; want %v", kind, number, link, err, got, want[kind])
		}
	}
}
