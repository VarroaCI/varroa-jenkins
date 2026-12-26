package tokenendpoint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const enginePath = secretstest.MountV2 + "/tasks"

// engineFixture is the endpoint with an engine in memory.
type engineFixture struct {
	*fixture
	memory *secretstest.Memory
	// asked are the identities that the reads asked for.
	asked  []secrets.Subject
	events []string
}

// badStart and badEnd are the two parts of each value that a header cannot hold.
const badStart, badEnd = "stub-start", "stub-end"

// declaration names a field of the secret for the model host.
func declaration(id, field string) v1alpha1.EngineCredential {
	return v1alpha1.EngineCredential{
		ID: id, Kind: v1alpha1.EngineCredentialSecretText, Use: v1alpha1.EngineCredentialUseAgentTask, AllowedHosts: []string{"Models.example.com"},
		From: v1alpha1.EngineRef{Engine: "main", Role: "tasks", Path: enginePath, Fields: map[string]string{"secret": field}},
	}
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	f := &engineFixture{fixture: newFixture(t), memory: secretstest.NewMemory(time.Now)}
	f.memory.Write(enginePath, map[string]any{
		"value": modelValue + "\r\n", "encoded": base64.StdEncoding.EncodeToString([]byte(modelValue + "\n")), "empty": "\n", "token": modelValue,
		"lines": badStart + "\n" + badEnd, "return": badStart + "\r" + badEnd, "control": badStart + "\x00" + badEnd,
		"binary": base64.StdEncoding.EncodeToString([]byte(badStart + "\xff" + badEnd)),
	})
	f.memory.Allow(secretstest.Rule{Role: "tasks", Claims: map[string]string{"purpose": "agent_task", "task": "review"}, Paths: []string{enginePath}})
	f.memory.Allow(secretstest.Rule{Role: "forge", Claims: map[string]string{"purpose": "forge"}, Paths: []string{enginePath}})

	encoded, badText, build, file := declaration("encoded", "encoded"), declaration("bad-text", "value"), declaration("build", "value"), declaration("file", "value")
	encoded.Encoding, badText.Encoding = v1alpha1.EngineCredentialEncodingBase64, v1alpha1.EngineCredentialEncodingBase64
	build.Use, file.Kind = v1alpha1.EngineCredentialUsePipeline, v1alpha1.EngineCredentialSecretFile
	otherHost, noRole := declaration("other-host", "value"), declaration("no-role", "value")
	otherHost.AllowedHosts, noRole.From.Role = []string{"other.example.com"}, "absent"
	binary := declaration("binary", "binary")
	binary.Encoding = v1alpha1.EngineCredentialEncodingBase64
	forge := declaration("forge", "token")
	forge.Use, forge.AllowedHosts, forge.From.Role = v1alpha1.EngineCredentialUsePipeline, []string{"git.example.com"}, "forge"

	f.tenants = crdstore.NewFake()
	crdstore.MustSeed(f.tenants, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "uid-a"},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents-a", Secrets: &v1alpha1.TenantSecretsSpec{Credentials: []v1alpha1.EngineCredential{
			declaration("model", "value"), encoded, badText, build, file, otherHost, noRole, declaration("empty", "empty"), declaration("no-field", "absent"), forge,
			declaration("lines", "lines"), declaration("return", "return"), declaration("control", "control"), binary,
		}}}},
	})
	f.engine = f.engineWith(f.memory, f.sign)
	return f
}

// sign answers the identity that the recorder signs for a read of the operator.
func (f *engineFixture) sign(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
	f.asked = append(f.asked, by)
	claims := map[string]any{"purpose": string(by.Purpose), "tenant": by.Tenant, "job": nil, "ref": nil, "ref_type": nil, "fork": nil,
		"repository": nil, "script": nil, "run_id": nil, "upstream_tenant": nil}
	if by.Task != "" {
		claims["task"], claims["fork"] = by.Task, by.Fork
	}
	return f.memory.Sign(secretstest.KeyCurrent, secretstest.Claims(time.Now(), claims)), nil
}

func (f *engineFixture) engineWith(p secrets.Provider, tokens secretstest.TokenFunc) *Engine {
	return &Engine{
		Tenants: f.tenants, Reader: secrets.NewReaderWithLimits(map[string]secrets.Provider{"main": p}, tokens, EngineLimits),
		Events: func(tenant, task, credential string, err error) { f.note(tenant, task, credential, err) },
	}
}

func (f *engineFixture) note(tenant, task, credential string, err error) {
	reason, _ := secrets.ReasonOf(err)
	f.events = append(f.events, fmt.Sprintf("%s/%s/%s:%s", tenant, task, credential, reason))
}

// ask posts one request for a reach entry with a declaration.
func (f *engineFixture) ask(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	f.replies["reach/0"] = tokenapi.Reply{OK: true, Tenant: "tenant-a", TenantUID: "uid-a",
		Reach: &tokenapi.ReachRef{Host: modelHost, Declaration: id, Task: "review", Fork: true}}
	return f.post(t, form("reach/0"))
}

func accessToken(t *testing.T, rec *httptest.ResponseRecorder) answer {
	t.Helper()
	var got answer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("answer = %d, %v", rec.Code, err)
	}
	return got
}

func (f *engineFixture) wantEvents(t *testing.T, want ...string) {
	t.Helper()
	if strings.Join(f.events, " ") != strings.Join(want, " ") {
		t.Errorf("events = %v, want %v", f.events, want)
	}
}

// TestReachFromEngine proves that the answer is the value with no line end, and
// that the identity names the task and the fork.
func TestReachFromEngine(t *testing.T) {
	for _, id := range []string{"model", "encoded"} {
		f := newEngineFixture(t)
		if got := accessToken(t, f.ask(t, id)); got.AccessToken != modelValue || got.ExpiresIn != secretExpiresIn {
			t.Errorf("%s: a wrong value, which expires in %d", id, got.ExpiresIn)
		}
		if want := (secrets.Subject{Purpose: identity.PurposeAgentTask, Tenant: "tenant-a", Task: "review", Fork: "true"}); len(f.asked) != 1 || f.asked[0] != want {
			t.Errorf("%s: identities = %+v, want %+v", id, f.asked, want)
		}
		f.wantEvents(t, "tenant-a/review/"+id+":")
		if len(f.secretReads) != 0 {
			t.Errorf("%s: Secret reads = %v", id, f.secretReads)
		}
	}
}

// TestReachOfBuildCredential proves that each final refusal is 403 with its reason,
// and that a wrong declaration or host costs no identity.
func TestReachOfBuildCredential(t *testing.T) {
	for _, tc := range []struct {
		id, reason string
		identities int
	}{
		{"build", "InvalidReference", 0},
		{"file", "InvalidReference", 0},
		{"undeclared", "InvalidReference", 0},
		{"other-host", "HostRefused", 0},
		{"no-role", "LoginRefused", 1},
		{"no-field", "FieldMissing", 1},
		{"empty", "FieldMissing", 1},
		{"bad-text", "InvalidReference", 1},
		{"lines", "InvalidReference", 1},
		{"return", "InvalidReference", 1},
		{"control", "InvalidReference", 1},
		{"binary", "InvalidReference", 1},
	} {
		f := newEngineFixture(t)
		rec := f.ask(t, tc.id)
		wantError(t, tc.id, rec, http.StatusForbidden, "access_denied")
		f.wantEvents(t, "tenant-a/review/"+tc.id+":"+tc.reason)
		if text := rec.Body.String() + f.log.String(); strings.Contains(text, badStart) || strings.Contains(text, badEnd) {
			t.Errorf("%s: the answer or the log holds a part of the value", tc.id)
		}
		if len(f.asked) != tc.identities {
			t.Errorf("%s: %d identities, want %d", tc.id, len(f.asked), tc.identities)
		}
		if text := f.log.String(); !strings.Contains(text, tc.reason) || !strings.Contains(text, tc.id) {
			t.Errorf("%s: the log does not name the declaration and %s", tc.id, tc.reason)
		}
	}
}

// TestLockedEnginePermitsRetry proves that a locked engine is 503, and that the same
// request works after the unlock.
func TestLockedEnginePermitsRetry(t *testing.T) {
	f := newEngineFixture(t)
	f.memory.SetLocked(true)
	wantError(t, "locked", f.ask(t, "model"), http.StatusServiceUnavailable, "temporarily_unavailable")
	f.memory.SetLocked(false)
	if got := accessToken(t, f.ask(t, "model")); got.AccessToken != modelValue {
		t.Error("the unlocked engine gives a wrong value")
	}
	f.wantEvents(t, "tenant-a/review/model:EngineLocked", "tenant-a/review/model:")
}

// silentEngine accepts a login and never answers.
type silentEngine struct{ secrets.Provider }

func (silentEngine) Login(ctx context.Context, _ secrets.Token, _ string) (secrets.Session, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// slowRuns answers after a time.
type slowRuns struct {
	Runs
	after time.Duration
}

func (s slowRuns) Ask(ctx context.Context, req tokenapi.Request) (tokenapi.Reply, error) {
	select {
	case <-ctx.Done():
		return tokenapi.Reply{}, ctx.Err()
	case <-time.After(s.after):
		return s.Runs.Ask(ctx, req)
	}
}

// TestSilentEngineKeepsLimit measures each answer with the clock of the bubble, so a
// slow machine changes no time.
func TestSilentEngineKeepsLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		runner, identity time.Duration
		reason           string
		want             time.Duration
	}{
		"a silent engine":                        {0, 0, "EngineUnreachable", engineCallsTimeout},
		"a silent signer":                        {0, time.Hour, "IdentityUnavailable", engineIdentityTimeout},
		"a slow runner, signer, and no engine":   {2 * time.Second, 900 * time.Millisecond, "EngineUnreachable", requestTimeout},
		"a slow runner and a signer that is off": {2 * time.Second, time.Hour, "IdentityUnavailable", 3 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newEngineFixture(t)
				f.engine = f.engineWith(silentEngine{f.memory}, func(ctx context.Context, by secrets.Subject, engine string) (secrets.Token, error) {
					select {
					case <-ctx.Done():
						return secrets.Token{}, ctx.Err()
					case <-time.After(tc.identity):
						return f.sign(ctx, by, engine)
					}
				})
				f.runs = slowRuns{f.fixture, tc.runner}
				start := time.Now()
				wantError(t, name, f.ask(t, "model"), http.StatusServiceUnavailable, "temporarily_unavailable")
				if got := time.Since(start); got != tc.want {
					t.Errorf("the answer took %s, want %s", got, tc.want)
				}
				f.wantEvents(t, "tenant-a/review/model:"+tc.reason)
			})
		})
	}
}

// stubForge is a forge with one repository that the token reads and does not write.
type stubForge struct{ tokens map[string]bool }

func (s *stubForge) RoundTrip(r *http.Request) (*http.Response, error) {
	if _, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok {
		s.tokens[token] = true
	}
	status, body := http.StatusOK, map[string]string{
		"GET /api/v1/version":   `{"version":"15.0.0"}`,
		"GET /api/v1/repos/a/b": `{"default_branch":"main","permissions":{"push":false}}`,
	}[r.Method+" "+r.URL.Path]
	if body == "" {
		// The refusal of the write test for a token with no write scope.
		status, body = http.StatusForbidden, `{"message":"token does not have at least one of required scope(s): [write:repository]"}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// noSecrets is an agent namespace with no credential Secret.
type noSecrets struct{ forgeops.SecretReader }

func (noSecrets) ListSecrets(context.Context, string, string) ([]map[string][]byte, error) {
	return nil, nil
}

// TestWorkspaceFromEngine proves that the workspace gets a declared forge credential
// with the purpose forge, and that it has the two limits of the endpoint.
func TestWorkspaceFromEngine(t *testing.T) {
	for name, tc := range map[string]struct {
		silent, locked bool
		took           time.Duration
	}{
		"value": {}, "silent": {silent: true, took: engineCallsTimeout}, "locked": {locked: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newEngineFixture(t)
				f.memory.SetLocked(tc.locked)
				if tc.silent {
					f.engine = f.engineWith(silentEngine{f.memory}, f.sign)
				}
				forge := &stubForge{tokens: map[string]bool{}}
				ops := forgeops.New(f.tenants, noSecrets{}, &http.Client{Transport: forge}, slog.New(slog.NewTextHandler(&f.log, nil)))
				f.forge = ops.WithEngine(&forgeops.EngineCredentials{Reader: f.engine.Reader,
					Events: func(tenant, credential string, err error) { f.note(tenant, "", credential, err) }})
				if ops.Engine != nil {
					t.Error("the copy changed the credentials of the other forge calls")
				}
				start := time.Now()
				rec := f.post(t, form("workspace"))
				if got := time.Since(start); got != tc.took {
					t.Errorf("the answer took %s, want %s", got, tc.took)
				}
				if want := (secrets.Subject{Purpose: identity.PurposeForge, Tenant: "tenant-a"}); len(f.asked) != 1 || f.asked[0] != want {
					t.Errorf("identities = %+v, want %+v", f.asked, want)
				}
				if tc.silent || tc.locked {
					wantError(t, name, rec, http.StatusServiceUnavailable, "temporarily_unavailable")
					return
				}
				if got := accessToken(t, rec).AccessToken; got != base64.StdEncoding.EncodeToString([]byte("x-access-token:"+modelValue)) {
					t.Error("a wrong credential of the workspace")
				}
				if len(forge.tokens) != 1 {
					t.Errorf("the forge got %d tokens, want one", len(forge.tokens))
				}
				f.wantEvents(t, "tenant-a//forge:")
			})
		})
	}
}

// TestTokenEndpointWithFeatureOff proves that a declaration is refused with the text
// of InvalidReference, and that a Secret answers as before.
func TestTokenEndpointWithFeatureOff(t *testing.T) {
	f := newEngineFixture(t)
	f.engine = nil
	wantError(t, "feature off", f.ask(t, "model"), http.StatusForbidden, "access_denied")
	if text := secrets.NewError(secrets.ReasonInvalidReference).Text(); !strings.Contains(f.log.String(), text) {
		t.Errorf("the log does not hold %q", text)
	}
	f.wantEvents(t)
	f.replies = newFixture(t).replies
	if got := accessToken(t, f.post(t, form("reach/0"))); got.AccessToken != modelValue || len(f.secretReads) != 1 {
		t.Errorf("a Secret gives a wrong value after the reads %v", f.secretReads)
	}
}

// TestReachChecksTheTenantAgain proves that the read that gives the declaration also
// proves the Tenant object of the run.
func TestReachChecksTheTenantAgain(t *testing.T) {
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	ref := &tokenapi.ReachRef{Host: modelHost, Declaration: "model", Task: "review"}
	f := newEngineFixture(t)
	for _, reply := range []tokenapi.Reply{{Tenant: "tenant-a", TenantUID: "uid-old", Reach: ref}, {Tenant: "tenant-a", Reach: ref}, {Tenant: "absent", TenantUID: "uid-a", Reach: ref}} {
		if value, err := f.engine.Reach(t.Context(), reply); value != "" || !errors.Is(err, errDenied) {
			t.Errorf("%v: error = %v, want a refusal", reply, err)
		}
	}
	f.tenants.FailNext("get", gvr, errDown)
	if _, err := f.engine.Reach(t.Context(), tokenapi.Reply{Tenant: "tenant-a", TenantUID: "uid-a", Reach: ref}); !errors.Is(err, errDown) || errors.Is(err, errDenied) {
		t.Errorf("a failed read: error = %v", err)
	}
	if len(f.asked) != 0 {
		t.Errorf("identities = %+v, want none", f.asked)
	}
	f.wantEvents(t)
}
