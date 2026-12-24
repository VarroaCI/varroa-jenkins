package forgeops

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const testHost = "git.example.org"
const testRepoURL = "https://git.example.org/team/app"

// fakeSecrets serves tenant-credential records. A record is the Secret data
// with the synthetic _name key, and an annotation map per Secret name.
type fakeSecrets struct {
	records  []map[string][]byte
	ann      map[string]map[string]string
	selector string
}

func (f *fakeSecrets) ListSecrets(_ context.Context, _, labelSelector string) ([]map[string][]byte, error) {
	f.selector = labelSelector
	return f.records, nil
}

func (f *fakeSecrets) GetSecretAnnotations(_ context.Context, name, _ string) (map[string]string, error) {
	return f.ann[name], nil
}

// credSecret returns one usernamePassword credential that lists host.
func credSecret(name, id, token string) (map[string][]byte, map[string]string) {
	return map[string][]byte{"_name": []byte(name), "password": []byte(token)},
		map[string]string{
			v1alpha1.CredentialIDAnnotation:   id,
			v1alpha1.CredentialKindAnnotation: v1alpha1.CredentialKindUsernamePassword,
			"varroa.dev/allowed-hosts":        testHost,
		}
}

// addCred appends one credential Secret to the fake.
func (f *fakeSecrets) addCred(name, id, token string) {
	data, ann := credSecret(name, id, token)
	f.records = append(f.records, data)
	if f.ann == nil {
		f.ann = map[string]map[string]string{}
	}
	f.ann[name] = ann
}

// fakeClient is a forge.Client with canned answers. Read cuts a file at
// limit the way the real client does.
type fakeClient struct {
	info forge.Info
	// tokenRefused makes a token with no push right of an account that may push.
	// canPushErr is the error of CanPush, and pushTests counts its calls.
	tokenRefused bool
	canPushErr   error
	pushTests    int
	repoErr      error
	branches     map[string]string
	headErr      error
	resolveSHA   string
	resolveErr   error
	files        map[string]forge.Entry
	readErr      error
	// revs maps a revision name to its commit. When set, Resolve answers from
	// it and an unknown name is not found.
	revs map[string]string
	// issueErr is returned by CreateIssue. issueLabels records each call.
	issueErr    error
	issueLabels [][]string
	// Commit status fakes. statuses is the canned answer of CommitStatuses.
	// statusWrites records each SetCommitStatus call with its commit.
	statuses     []forge.CommitStatus
	statusErr    error
	setStatusErr error
	// setStatusErrAt limits setStatusErr to the write numbered setStatusErrAt
	// (1-based). Zero fails every write.
	setStatusErrAt  int
	statusReads     []string
	statusWrites    []forge.CommitStatus
	statusWriteSHAs []string
	// bySHA holds the files of each commit. When set, Read answers from the
	// commit named in the call instead of files.
	bySHA map[string]map[string]forge.Entry
	// Write fakes. calls records each write in order. putErr fails the
	// PutFile call numbered putErrAt (1-based; 0 fails none).
	calls     []string
	createErr error
	putErr    error
	putErrAt  int
	puts      int
	prErr     error
	deleteErr error
	pr        forge.PullRequest
	// prBodies and prTitles record the arguments of OpenPullRequest.
	prBodies []string
	putMsgs  []string
}

func (f *fakeClient) Repository(context.Context, forge.Repo) (forge.Info, error) {
	return f.info, f.repoErr
}

func (f *fakeClient) CanPush(context.Context, forge.Repo) (bool, error) {
	f.pushTests++
	return f.info.Push && !f.tokenRefused && f.canPushErr == nil, f.canPushErr
}

// TokenReadsOnly answers with the opposite of CanPush, and with the same error.
func (f *fakeClient) TokenReadsOnly(ctx context.Context, r forge.Repo, _ forge.Info) (bool, error) {
	push, err := f.CanPush(ctx, r)
	return err == nil && !push, err
}

func (f *fakeClient) BranchHead(_ context.Context, _ forge.Repo, b string) (string, bool, error) {
	if f.headErr != nil {
		return "", false, f.headErr
	}
	sha, ok := f.branches[b]
	return sha, ok, nil
}

func (f *fakeClient) Resolve(_ context.Context, _ forge.Repo, rev string) (string, error) {
	if f.revs != nil {
		sha, ok := f.revs[rev]
		if !ok {
			return "", forge.ErrNotFound
		}
		return sha, nil
	}
	return f.resolveSHA, f.resolveErr
}

func (f *fakeClient) Read(_ context.Context, _ forge.Repo, sha, p string, limit int) (forge.Entry, error) {
	if f.readErr != nil {
		return forge.Entry{}, f.readErr
	}
	files := f.files
	if f.bySHA != nil {
		files = f.bySHA[sha]
	}
	e, ok := files[p]
	if !ok {
		return forge.Entry{}, forge.ErrNotFound
	}
	if limit <= 0 || limit > forge.MaxRead {
		limit = forge.MaxRead
	}
	if !e.Dir && len(e.Content) > limit {
		e.Content = e.Content[:limit]
	}
	return e, nil
}

func (f *fakeClient) CreateBranch(_ context.Context, _ forge.Repo, branch, from string) error {
	f.calls = append(f.calls, "create:"+branch+"@"+from)
	return f.createErr
}

func (f *fakeClient) PutFile(_ context.Context, _ forge.Repo, _ string, path string, _ []byte, msg string) error {
	f.puts++
	f.calls = append(f.calls, "put:"+path)
	f.putMsgs = append(f.putMsgs, msg)
	if f.putErr != nil && f.puts == f.putErrAt {
		return f.putErr
	}
	return nil
}

func (f *fakeClient) OpenPullRequest(_ context.Context, _ forge.Repo, base, head, _, body string) (forge.PullRequest, error) {
	f.calls = append(f.calls, "pr:"+base+"<-"+head)
	f.prBodies = append(f.prBodies, body)
	if f.prErr != nil {
		return forge.PullRequest{}, f.prErr
	}
	return f.pr, nil
}

func (f *fakeClient) DeleteBranch(_ context.Context, _ forge.Repo, branch string) error {
	f.calls = append(f.calls, "delete:"+branch)
	return f.deleteErr
}

// CreateIssue answers the canned issue, or issueErr, and records the labels.
func (f *fakeClient) CreateIssue(_ context.Context, _ forge.Repo, _, _ string, labels []string) (forge.Issue, error) {
	f.issueLabels = append(f.issueLabels, labels)
	if f.issueErr != nil {
		return forge.Issue{}, f.issueErr
	}
	return forge.Issue{Number: 9, URL: "https://git.example.org/team/app/issues/9"}, nil
}

// CommitStatuses answers the canned statuses, or statusErr.
func (f *fakeClient) CommitStatuses(_ context.Context, _ forge.Repo, sha string) ([]forge.CommitStatus, error) {
	f.statusReads = append(f.statusReads, sha)
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return f.statuses, nil
}

// SetCommitStatus records the write, and fails with setStatusErr.
func (f *fakeClient) SetCommitStatus(_ context.Context, _ forge.Repo, sha string, s forge.CommitStatus) error {
	f.statusWrites = append(f.statusWrites, s)
	f.statusWriteSHAs = append(f.statusWriteSHAs, sha)
	if f.setStatusErrAt == 0 || len(f.statusWrites) == f.setStatusErrAt {
		return f.setStatusErr
	}
	return nil
}

// fixture wires an Ops over a Tenant and a fake forge. clients maps a token
// value to the client that the token builds.
type fixture struct {
	ops     *Ops
	store   *crdstore.Fake
	secrets *fakeSecrets
	kind    forge.Kind
	detectE error
	clients map[forge.Token]forge.Client
	built   []forge.Token
	logBuf  *strings.Builder
}

func newFixture(t *testing.T, tenantAgentNS string) *fixture {
	t.Helper()
	store := crdstore.NewFake()
	tenant := &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Namespaces: []string{"default"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{AgentNamespace: tenantAgentNS},
		},
	}
	if tenantAgentNS == "" {
		tenant.Spec.Pipelines = nil
	}
	crdstore.MustSeed(store, tenant)
	fx := &fixture{
		store:   store,
		secrets: &fakeSecrets{},
		kind:    forge.KindGitea,
		clients: map[forge.Token]forge.Client{},
		logBuf:  &strings.Builder{},
	}
	logger := slog.New(slog.NewJSONHandler(fx.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ops := New(store, fx.secrets, nil, logger)
	ops.detect = func(context.Context, *http.Client, string) (forge.Kind, error) {
		return fx.kind, fx.detectE
	}
	ops.newClient = func(_ forge.Kind, _ string, tok forge.Token, _ *http.Client) forge.Client {
		fx.built = append(fx.built, tok)
		if c, ok := fx.clients[tok]; ok {
			return c
		}
		return &fakeClient{repoErr: forge.ErrNotFound}
	}
	fx.ops = ops
	return fx
}

// pushable returns a client for a repository that the credential may push to.
func pushable() *fakeClient {
	return &fakeClient{
		info:       forge.Info{DefaultBranch: "main", Push: true},
		branches:   map[string]string{"main": testSHA},
		files:      map[string]forge.Entry{},
		resolveSHA: testSHA,
	}
}

const testSHA = "0123456789abcdef0123456789abcdef01234567"

// prReq returns a valid pull-request request for the tests.
func prReq() forgeapi.PullRequestRequest {
	return forgeapi.PullRequestRequest{
		Tenant:        "payments",
		Repo:          testRepoURL,
		Branch:        forgeapi.ProposalBranch,
		Title:         "Add a Jenkinsfile proposed by Varroa",
		Body:          "why",
		Files:         []forgeapi.File{{Path: "Jenkinsfile", Content: "pipeline {}"}},
		CommitMessage: "Add a Jenkinsfile proposed by Varroa",
	}
}

// checkReq and readReq build the requests of the tests.
func checkReq() forgeapi.CheckRequest {
	return forgeapi.CheckRequest{Tenant: "payments", Repo: testRepoURL}
}

func readReq(path string) forgeapi.ReadRequest {
	return forgeapi.ReadRequest{Tenant: "payments", Repo: testRepoURL, Path: path}
}
