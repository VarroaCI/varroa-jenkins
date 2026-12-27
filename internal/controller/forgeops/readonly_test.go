package forgeops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

func readOnlyClient() *fakeClient {
	return &fakeClient{
		info: forge.Info{DefaultBranch: "main"},
		revs: map[string]string{"main": testSHA, "v1": strings.Repeat("a", 40)},
	}
}

// TestReadOnly_SelectsTheCredentialWithNoPush checks the credential selection
// of both functions.
func TestReadOnly_SelectsTheCredentialWithNoPush(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "agents-payments")
	fx.secrets.addCred("sa", "a", "tok-push")
	fx.clients[forge.NewToken([]byte("tok-push"))] = pushable()

	if _, err := fx.ops.ResolveBase(ctx, "payments", testRepoURL, "main"); !errors.Is(err, ErrNoReadOnlyCredential) {
		t.Fatalf("ResolveBase with only a push credential = %v", err)
	}
	if _, tok, err := fx.ops.ReadOnlyToken(ctx, "payments", testRepoURL); !errors.Is(err, ErrNoReadOnlyCredential) || tok != "" {
		t.Fatalf("ReadOnlyToken with only a push credential = %v", err)
	}

	fx.secrets.addCred("sb", "b", "tok-read")
	fx.secrets.records[1]["username"] = []byte("reader")
	fx.clients[forge.NewToken([]byte("tok-read"))] = readOnlyClient()
	for ref, want := range map[string]string{"": testSHA, "main": testSHA, "v1": strings.Repeat("a", 40)} {
		if got, err := fx.ops.ResolveBase(ctx, "payments", testRepoURL, ref); err != nil || got != want {
			t.Errorf("ResolveBase(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	user, tok, err := fx.ops.ReadOnlyToken(ctx, "payments", testRepoURL)
	if err != nil || user != "reader" || tok != "tok-read" {
		t.Fatalf("ReadOnlyToken = %q, %v; want the read-only credential", user, err)
	}
	if strings.Contains(fx.logBuf.String(), "tok-") {
		t.Fatal("a log line holds a token")
	}
}

// TestReadOnly_NeedsAProofOfTheToken checks the first credential against a second one
// that is good. The first credential is of an account that may push, unless the case
// changes that.
func TestReadOnly_NeedsAProofOfTheToken(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeClient)
		want   string
	}{
		"a token that writes no file":       {func(c *fakeClient) { c.tokenRefused = true }, "tok-a"},
		"a token that may push":             {func(*fakeClient) {}, "tok-b"},
		"a refusal and an account that may": {func(c *fakeClient) { c.canPushErr = forge.ErrForbidden }, "tok-b"},
		"a refusal and a read-only account": {func(c *fakeClient) { c.info.Push, c.canPushErr = false, forge.ErrForbidden }, "tok-b"},
		"no route and a read-only account":  {func(c *fakeClient) { c.info.Push, c.canPushErr = false, forge.ErrNotFound }, "tok-b"},
		"a rate limit":                      {func(c *fakeClient) { c.canPushErr = rateLimitErr() }, "tok-b"},
		"a forge fault":                     {func(c *fakeClient) { c.canPushErr = &forge.StatusError{Status: 502} }, "tok-b"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "agents-payments")
			first := pushable()
			tc.change(first)
			twoCredentials(fx, first, readOnlyClient())
			_, tok, err := fx.ops.ReadOnlyToken(context.Background(), "payments", testRepoURL)
			if err != nil || tok != tc.want {
				t.Fatalf("ReadOnlyToken = %q, %v; want %q", tok, err, tc.want)
			}
		})
	}
}

// TestResolveBase_Errors checks which errors a retry can change.
func TestResolveBase_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		repo, ref string
		setup     func(*fixture)
		want      error
		code      string
	}{
		"no credential":         {testRepoURL, "main", func(*fixture) {}, ErrNoReadOnlyCredential, ""},
		"refused token":         {testRepoURL, "main", addClient(&fakeClient{repoErr: forge.ErrAuth}), ErrNoReadOnlyCredential, ""},
		"unseen repository":     {testRepoURL, "main", addClient(&fakeClient{repoErr: forge.ErrNotFound}), ErrNoReadOnlyCredential, ""},
		"no proof of the token": {testRepoURL, "main", addClient(&fakeClient{canPushErr: forge.ErrForbidden}), ErrNoReadOnlyCredential, ""},
		"push right not known": {testRepoURL, "main", addClient(&fakeClient{info: forge.Info{Push: true}, canPushErr: rateLimitErr()}), nil,
			forgeapi.CodeForgeUnreachable},
		"probe error": {testRepoURL, "main", addClient(&fakeClient{repoErr: errors.New("timeout")}), nil, forgeapi.CodeForgeUnreachable},
		"forge down":  {testRepoURL, "main", func(fx *fixture) { addClient(readOnlyClient())(fx); fx.detectE = errors.New("timeout") }, nil, forgeapi.CodeForgeUnreachable},
		"resolve error": {testRepoURL, "main", addClient(&fakeClient{resolveErr: errors.New("timeout")}), nil,
			forgeapi.CodeForgeUnreachable},
		"unknown forge":       {testRepoURL, "main", func(fx *fixture) { addClient(readOnlyClient())(fx); fx.detectE = forge.ErrUnsupported }, ErrInvalidBase, ""},
		"unknown ref":         {testRepoURL, "gone", addClient(readOnlyClient()), ErrInvalidBase, ""},
		"unknown GitHub ref":  {testRepoURL, "gone", addClient(&fakeClient{resolveErr: forge.ErrConflict}), ErrInvalidBase, ""},
		"ref with a bad form": {testRepoURL, "a..b", addClient(readOnlyClient()), ErrInvalidBase, ""},
		"repository URL":      {"http://git.example.org/a/b", "main", addClient(readOnlyClient()), ErrInvalidBase, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "agents-payments")
			tc.setup(fx)
			_, err := fx.ops.ResolveBase(context.Background(), "payments", tc.repo, tc.ref)
			if tc.want != nil {
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				return
			}
			if errors.Is(err, ErrNoReadOnlyCredential) || errors.Is(err, ErrInvalidBase) || codeOf(t, err) != tc.code {
				t.Fatalf("err = %v, want the code %s", err, tc.code)
			}
		})
	}
}

// addClient adds one credential that builds the client c.
func addClient(c forge.Client) func(*fixture) {
	return func(fx *fixture) {
		fx.secrets.addCred("sa", "a", "tok-a")
		fx.clients[forge.NewToken([]byte("tok-a"))] = c
	}
}

// TestResolveTrusted checks the answers and the errors. TestHoldsCommit of agenttasks
// reads the same refs from a repository.
func TestResolveTrusted(t *testing.T) {
	old, tag := strings.Repeat("b", 40), strings.Repeat("c", 40)
	secretURL := "https://bot:" + "tok-" + "z@git.example.com/a/b"
	for name, tc := range map[string]struct {
		ref, commit string
		heldErr     error
		noCred      bool
		noRunner    bool
		want        error
		retry       bool
	}{
		"the tip":                       {ref: "refs/heads/main", commit: testSHA},
		"an earlier commit":             {ref: "refs/heads/main", commit: old},
		"a tag":                         {ref: "refs/tags/v1", commit: tag},
		"a branch that lost the commit": {ref: "refs/heads/main", commit: tag, want: ErrInvalidBase},
		"an unknown ref":                {ref: "refs/heads/gone", commit: testSHA, want: ErrInvalidBase},
		"a ref that is a URL":           {ref: secretURL, commit: testSHA, want: ErrInvalidBase},
		"a commit that is a URL":        {ref: "refs/heads/main", commit: secretURL, want: ErrInvalidBase},
		"a short commit":                {ref: "refs/heads/main", commit: testSHA[:12], want: ErrInvalidBase},
		"a repository above the bounds": {ref: "refs/heads/main", commit: testSHA, want: ErrInvalidBase,
			heldErr: &agenttasks.Refusal{Code: forgeapi.CodeRepositoryTooLarge, Message: "too large"}},
		"a forge that does not answer": {ref: "refs/heads/main", commit: testSHA, heldErr: agenttasks.ErrForge, retry: true},
		"a ref that goes away before the fetch": {ref: "refs/heads/main", commit: testSHA, retry: true,
			heldErr: fmt.Errorf("fetch the ref: %w: git: exit status 128: fatal: couldn't find remote ref refs/heads/main", agenttasks.ErrForge)},
		"a git fault that names the ref": {ref: "refs/heads/main", commit: testSHA, retry: true,
			heldErr: errors.New("git: exit status 1: cannot lock refs/heads/main at " + testSHA)},
		"no credential": {ref: "refs/heads/main", commit: testSHA, noCred: true, want: ErrNoReadOnlyCredential},
		"no git runner": {ref: "refs/heads/main", commit: testSHA, noRunner: true, retry: true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "agents-payments")
			if !tc.noCred {
				addClient(readOnlyClient())(fx)
			}
			git := &fakeBundles{heldErr: tc.heldErr, held: map[string][]string{"refs/heads/main": {testSHA, old}, "refs/tags/v1": {tag}}}
			if !tc.noRunner {
				fx.ops.Bundles = git
			}
			got, err := fx.ops.ResolveTrusted(context.Background(), "payments", testRepoURL, tc.ref, tc.commit)
			switch {
			case tc.want != nil:
				if !errors.Is(err, tc.want) || got != "" || strings.Contains(err.Error(), tc.ref) || strings.Contains(err.Error(), tc.commit) {
					t.Fatalf("ResolveTrusted = %q, %v; want %v", got, err, tc.want)
				}
			case tc.retry:
				if err == nil || strings.Contains(err.Error(), tc.ref) || strings.Contains(err.Error(), tc.commit) || errors.Is(err, ErrInvalidBase) || errors.Is(err, ErrNoReadOnlyCredential) {
					t.Fatalf("err = %v, want an error that a retry can change", err)
				}
			case err != nil || got != tc.commit:
				t.Fatalf("ResolveTrusted = %q, %v; want the commit of the build", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "tok-") {
				t.Fatal("the error holds a token")
			}
			if len(git.holds) == 1 && git.holds[0].Auth.Token != "tok-a" {
				t.Fatal("the read did not use the read-only credential")
			}
		})
	}
}
