package forgeops

import (
	"context"
	"errors"
	"strings"
	"testing"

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

// TestResolveBase_Errors checks which errors a retry can change.
func TestResolveBase_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		repo, ref string
		setup     func(*fixture)
		want      error
		code      string
	}{
		"no credential":     {testRepoURL, "main", func(*fixture) {}, ErrNoReadOnlyCredential, ""},
		"refused token":     {testRepoURL, "main", addClient(&fakeClient{repoErr: forge.ErrAuth}), ErrNoReadOnlyCredential, ""},
		"unseen repository": {testRepoURL, "main", addClient(&fakeClient{repoErr: forge.ErrNotFound}), ErrNoReadOnlyCredential, ""},
		"probe error":       {testRepoURL, "main", addClient(&fakeClient{repoErr: errors.New("timeout")}), nil, forgeapi.CodeForgeUnreachable},
		"forge down":        {testRepoURL, "main", func(fx *fixture) { addClient(readOnlyClient())(fx); fx.detectE = errors.New("timeout") }, nil, forgeapi.CodeForgeUnreachable},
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
