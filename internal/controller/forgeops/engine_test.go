package forgeops

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// The values of the engine tests. They are generated stubs.
const (
	engineToken   = "stub-engine-token-91c2"
	engineRole    = "forge"
	enginePath    = secretstest.MountV2 + "/forge"
	refusedReason = "The engine refuses the role for this build."
)

// engineFixture is a fixture with an engine in memory. subjects holds the subject of
// each identity, and events holds each event.
type engineFixture struct {
	*fixture
	engine   *secretstest.Memory
	subjects []secrets.Subject
	events   []string
}

func newEngineFixture(t *testing.T, credentials ...v1alpha1.EngineCredential) *engineFixture {
	t.Helper()
	fx := &engineFixture{fixture: newFixture(t, "agents"), engine: secretstest.NewMemory(time.Now)}
	fx.engine.Write(enginePath, map[string]any{"token": engineToken, "user": "deploy", "empty": "",
		"coded": base64.StdEncoding.EncodeToString([]byte(engineToken)), "app": " 4711\n",
		"file": engineToken + "\r\n", "coded file": base64.StdEncoding.EncodeToString([]byte(engineToken + "\n"))})
	fx.engine.Allow(secretstest.Rule{Role: engineRole, Claims: map[string]string{"purpose": "forge", "tenant": "payments"}, Paths: []string{enginePath}})
	tokens := secretstest.TokenFunc(func(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
		fx.subjects = append(fx.subjects, by)
		return fx.engine.Sign(secretstest.KeyCurrent, secretstest.Claims(time.Now(), map[string]any{
			"purpose": string(by.Purpose), "tenant": by.Tenant, "job": nil, "ref": nil, "ref_type": nil, "run_id": nil})), nil
	})
	fx.ops.Engine = &EngineCredentials{
		Reader: secrets.NewReader(map[string]secrets.Provider{"main": fx.engine}, tokens),
		Events: func(tenant, credential string, err error) {
			reason, _ := secrets.ReasonOf(err)
			fx.events = append(fx.events, strings.TrimSpace(tenant+" "+credential+" "+string(reason)))
		},
	}
	fx.declare(t, credentials...)
	return fx
}

func (fx *fixture) declare(t *testing.T, credentials ...v1alpha1.EngineCredential) {
	t.Helper()
	tenant, err := crdstore.Get[v1alpha1.Tenant](t.Context(), fx.store, "payments", "")
	if err != nil {
		t.Fatal(err)
	}
	tenant.Spec.Pipelines.Secrets = &v1alpha1.TenantSecretsSpec{Credentials: credentials}
	crdstore.MustSeed(fx.store, tenant)
}

// declaration is a secretText declaration for the test host.
func declaration(id string, edits ...func(*v1alpha1.EngineCredential)) v1alpha1.EngineCredential {
	c := v1alpha1.EngineCredential{
		ID: id, Kind: v1alpha1.EngineCredentialSecretText, Use: v1alpha1.EngineCredentialUsePipeline, AllowedHosts: []string{testHost},
		From: v1alpha1.EngineRef{Engine: "main", Role: engineRole, Path: enginePath, Fields: map[string]string{"secret": "token"}},
	}
	for _, edit := range edits {
		edit(&c)
	}
	return c
}

// engineRepo is the repository of testRepoURL.
func engineRepo(t *testing.T) forge.Repo {
	t.Helper()
	u, err := forgeurl.NormalizeRepoURL(testRepoURL)
	if err != nil {
		t.Fatal(err)
	}
	return forge.Repo{Owner: u.Owner, Name: u.Name}
}

// withRefusedRole names a role that the engine refuses.
func withRefusedRole(c *v1alpha1.EngineCredential) { c.From.Role = "other" }

func (fx *fixture) serves(token string, c forge.Client) {
	fx.clients[forge.NewToken([]byte(token))] = c
}

// warnings returns the number of the warning lines of the log.
func (fx *fixture) warnings() int { return strings.Count(fx.logBuf.String(), `"level":"WARN"`) }

func statusReq() forgeapi.CommitStatusRequest {
	return forgeapi.CommitStatusRequest{Tenant: "payments", Repo: testRepoURL, SHA: testSHA, JobPath: "payments/app/main", BuildNumber: 7,
		JenkinsURL: "https://cell.example.org/", Reason: "cell-lost"}
}

// TestEngineServesStatusAndPull proves the three verbs with one declaration and no
// Secret. The engine in memory is another provider than the one of the product.
func TestEngineServesStatusAndPull(t *testing.T) {
	fx := newEngineFixture(t, declaration("forge"))
	client := pushable()
	client.statuses = []forge.CommitStatus{{Context: "ci", State: forge.StatePending, TargetURL: "https://cell.example.org/job/payments/job/app/job/main/7/"}}
	fx.serves(engineToken, client)

	if rep := fx.ops.Check(t.Context(), checkReq()); !rep.OK || rep.CredentialID != "forge" {
		t.Errorf("check = %+v", rep)
	}
	if rep := fx.ops.PullRequest(t.Context(), prReq()); !rep.OK {
		t.Errorf("pull request = %+v", rep)
	}
	if n, err := fx.ops.EndPendingStatus(t.Context(), statusReq()); err != nil || n != 1 || len(client.statusWrites) != 1 {
		t.Errorf("status: %d written, %v, %d writes", n, err, len(client.statusWrites))
	}
	want := secrets.Subject{Purpose: identity.PurposeForge, Tenant: "payments"}
	if len(fx.subjects) != 3 || slices.ContainsFunc(fx.subjects, func(s secrets.Subject) bool { return s != want }) {
		t.Errorf("subjects %+v, want three times %+v", fx.subjects, want)
	}
	if !slices.Equal(fx.events, []string{"payments forge", "payments forge", "payments forge"}) {
		t.Errorf("events %q", fx.events)
	}
	if secretstest.Holds(fx.logBuf.String(), secretstest.Forms(t, engineToken)) {
		t.Error("the log holds the value")
	}
}

func TestWalkGoesOnAfterRefusal(t *testing.T) {
	fx := newEngineFixture(t, declaration("a-forge", withRefusedRole))
	fx.secrets.addCred("cred-b", "b-forge", "tok-b")
	fx.serves("tok-b", pushable())

	if rep := fx.ops.Check(t.Context(), checkReq()); !rep.OK || rep.CredentialID != "b-forge" {
		t.Fatalf("check = %+v, want b-forge", rep)
	}
	log := fx.logBuf.String()
	if fx.warnings() != 1 {
		t.Errorf("the log has %d warnings, want one: %s", fx.warnings(), log)
	}
	for _, part := range []string{`"credential":"a-forge"`, `"host":"` + testHost + `"`, `"reason":"LoginRefused"`, `"claim":"role"`} {
		if !strings.Contains(log, part) {
			t.Errorf("the log has no %s: %s", part, log)
		}
	}
	if rep := fx.ops.PullRequest(t.Context(), prReq()); !rep.OK {
		t.Errorf("pull request = %+v", rep)
	}
}

func TestNoFallbackToSameID(t *testing.T) {
	fx := newEngineFixture(t, declaration("forge", withRefusedRole))
	fx.secrets.addCred("cred", "forge", "tok-secret")
	fx.serves("tok-secret", pushable())

	check := fx.ops.Check(t.Context(), checkReq())
	pull := fx.ops.PullRequest(t.Context(), prReq())
	_, statusErr := fx.ops.EndPendingStatus(t.Context(), statusReq())
	for name, st := range map[string]forgeapi.Status{"check": check.Status, "pull request": pull.Status, "status": asStatus(statusErr)} {
		if st.OK || st.Code != forgeapi.CodeForgeAuthFailed || !strings.Contains(st.Error, refusedReason) || !strings.Contains(st.Error, `"forge"`) {
			t.Errorf("%s = %+v, want the text of the reason", name, st)
		}
	}
	if len(fx.built) != 0 {
		t.Errorf("%d clients were made, want none", len(fx.built))
	}

	fx.engine.SetLocked(true)
	if rep := fx.ops.Check(t.Context(), checkReq()); rep.Code != forgeapi.CodeForgeUnreachable || !strings.Contains(rep.Error, "is locked") {
		t.Errorf("a locked engine gives %+v", rep)
	}
}

// TestForgeWithFeatureOff gives a tenant a declaration and an operator with no
// engine. Only the Secret counts.
func TestForgeWithFeatureOff(t *testing.T) {
	fx := newFixture(t, "agents")
	fx.declare(t, declaration("forge"), declaration("a-forge"))
	if rep := fx.ops.Check(t.Context(), checkReq()); rep.Code != forgeapi.CodeNoMatchingCredential || strings.Contains(rep.Error, "declaration") {
		t.Errorf("with no Secret: %+v", rep)
	}
	fx.secrets.addCred("cred", "forge", "tok-secret")
	fx.serves("tok-secret", pushable())
	if rep := fx.ops.Check(t.Context(), checkReq()); !rep.OK || rep.CredentialID != "forge" {
		t.Errorf("with a Secret: %+v", rep)
	}
	if fx.warnings() != 0 {
		t.Errorf("the log has a warning: %s", fx.logBuf.String())
	}
}

// TestDeclaredCandidates pins which declarations are candidates, their place, and
// the Secrets that they hide.
func TestDeclaredCandidates(t *testing.T) {
	kind := func(k string) func(*v1alpha1.EngineCredential) {
		return func(c *v1alpha1.EngineCredential) { c.Kind = k }
	}
	fx := newEngineFixture(t,
		declaration("c-text", func(c *v1alpha1.EngineCredential) { c.AllowedHosts = []string{"other.example.org", "GIT.example.org"} }),
		declaration("a-login", kind(v1alpha1.EngineCredentialUsernamePassword)),
		declaration("d-app", kind(v1alpha1.EngineCredentialGitHubApp)),
		declaration("no-use", func(c *v1alpha1.EngineCredential) { c.Use = "" }),
		declaration("x-key", kind(v1alpha1.EngineCredentialSSHPrivateKey)),
		declaration("x-file", kind(v1alpha1.EngineCredentialSecretFile)),
		declaration("x-task", func(c *v1alpha1.EngineCredential) { c.Use = v1alpha1.EngineCredentialUseAgentTask }),
		declaration("x-host", func(c *v1alpha1.EngineCredential) { c.AllowedHosts = []string{"other.example.org"} }),
		declaration("x-any", func(c *v1alpha1.EngineCredential) { c.AllowedHosts = nil }),
	)
	fx.secrets.addCred("s-b", "b-secret", "tok-b")
	fx.secrets.addCred("s-c", "c-text", "tok-c")
	fx.secrets.addCred("s-x", "x-task", "tok-x")
	creds, err := fx.ops.chooseCredential(t.Context(), "payments", testHost)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(creds))
	for _, c := range creds {
		id := c.ID
		if c.Declaration != nil {
			id += " engine " + c.Declaration.ID
		}
		got = append(got, id)
	}
	want := []string{"a-login engine a-login", "b-secret", "c-text engine c-text", "d-app engine d-app", "no-use engine no-use", "x-task"}
	if !slices.Equal(got, want) {
		t.Errorf("candidates %q, want %q", got, want)
	}
	if len(fx.subjects) != 0 {
		t.Error("the choice reads the engine")
	}
}

// TestDeclarationOpensAtItsTurn proves that a reader before a declaration saves the
// read, and that one request reads a declaration one time.
func TestDeclarationOpensAtItsTurn(t *testing.T) {
	fx := newEngineFixture(t, declaration("b-forge"))
	fx.secrets.addCred("cred", "a-forge", "tok-a")
	fx.serves("tok-a", pushable())
	if rep := fx.ops.Check(t.Context(), checkReq()); !rep.OK || len(fx.subjects) != 0 {
		t.Errorf("check = %+v with %d reads, want none", rep, len(fx.subjects))
	}

	twice := newEngineFixture(t, declaration("forge", withRefusedRole))
	creds, err := twice.ops.chooseCredential(t.Context(), "payments", testHost)
	if err != nil {
		t.Fatal(err)
	}
	repo := engineRepo(t)
	_, first := twice.ops.pickReader(t.Context(), testHost, repo, creds)
	_, second := twice.ops.candidates(t.Context(), testHost, repo, creds, false)
	if first == nil || second == nil || len(twice.subjects) != 1 || twice.warnings() != 1 {
		t.Errorf("%v and %v with %d reads and %d warnings, want one of each", first, second, len(twice.subjects), twice.warnings())
	}
}

func TestDeclarationValues(t *testing.T) {
	login := func(edit func(*v1alpha1.EngineCredential)) v1alpha1.EngineCredential {
		return declaration("forge", func(c *v1alpha1.EngineCredential) {
			c.Kind, c.From.Fields = v1alpha1.EngineCredentialUsernamePassword, map[string]string{"password": "token"}
			edit(c)
		})
	}
	for _, tc := range []struct {
		name string
		c    v1alpha1.EngineCredential
		user string
		want string // "" is the value of the engine
	}{
		{"a literal user", login(func(c *v1alpha1.EngineCredential) { c.Username = "bot" }), "bot", ""},
		{"a user of the engine", login(func(c *v1alpha1.EngineCredential) { c.From.Fields["username"] = "user" }), "deploy", ""},
		{"one field two times", login(func(c *v1alpha1.EngineCredential) { c.From.Fields["username"] = "token" }), engineToken, ""},
		{"a coded value", declaration("forge", func(c *v1alpha1.EngineCredential) {
			c.Encoding, c.From.Fields = v1alpha1.EngineCredentialEncodingBase64, map[string]string{"secret": "coded"}
		}), "", ""},
		{"a line end", declaration("forge", func(c *v1alpha1.EngineCredential) { c.From.Fields = map[string]string{"secret": "file"} }), "", ""},
		{"a line end in a coded value", declaration("forge", func(c *v1alpha1.EngineCredential) {
			c.Encoding, c.From.Fields = v1alpha1.EngineCredentialEncodingBase64, map[string]string{"secret": "coded file"}
		}), "", ""},
		{"no Base64 text", declaration("forge", func(c *v1alpha1.EngineCredential) { c.Encoding = v1alpha1.EngineCredentialEncodingBase64 }),
			"", `credential "forge": the encoding is base64, and the field secret is not Base64 text`},
		{"an empty value", declaration("forge", func(c *v1alpha1.EngineCredential) { c.From.Fields = map[string]string{"secret": "empty"} }),
			"", `credential "forge": The secret has no field empty.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newEngineFixture(t, tc.c)
			fx.serves(engineToken, pushable())
			creds, err := fx.ops.chooseCredential(t.Context(), "payments", testHost)
			if err != nil {
				t.Fatal(err)
			}
			w, err := fx.ops.pickWriter(t.Context(), testHost, engineRepo(t), creds)
			if tc.want != "" {
				if asStatus(err).Error != tc.want || len(fx.built) != 0 || fx.warnings() != 1 {
					t.Errorf("error %q with %d clients, want %q", asStatus(err).Error, len(fx.built), tc.want)
				}
				return
			}
			if err != nil || w.credential.User != tc.user || w.credential.Token != forge.NewToken([]byte(engineToken)) {
				t.Errorf("user %q and error %v, want the user %q and the value", w.credential.User, err, tc.user)
			}
		})
	}
}

// TestGitHubAppInTheWalk uses an App whose repository answer has no push right, as
// GitHub gives it.
func TestGitHubAppInTheWalk(t *testing.T) {
	const minted = "ghs_stub-minted-token-77aa"
	app := declaration("forge", func(c *v1alpha1.EngineCredential) {
		c.Kind = v1alpha1.EngineCredentialGitHubApp
		c.From.Fields = map[string]string{"appID": "app", "privateKey": "token"}
	})
	for _, tc := range []struct {
		name string
		kind forge.Kind
		err  error
		code string
		text string
	}{
		{"a token", forge.KindGitHub, nil, "", ""},
		{"another forge", forge.KindGitea, nil, forgeapi.CodeForgeAuthFailed, "a GitHub App works only with GitHub"},
		{"a bad key", forge.KindGitHub, forge.ErrAppKey, forgeapi.CodeForgeAuthFailed, "the App ID or the private key of the GitHub App is not valid"},
		{"no installation", forge.KindGitHub, forge.ErrNoInstallation, forgeapi.CodeForgeWriteDenied, "no credential may push"},
		{"a refused App", forge.KindGitHub, forge.ErrAuth, forgeapi.CodeForgeAuthFailed, "no credential authenticated"},
		{"a broken forge", forge.KindGitHub, &forge.StatusError{Status: 502}, forgeapi.CodeForgeUnreachable, "HTTP 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newEngineFixture(t, app)
			fx.kind = tc.kind
			client := pushable()
			fx.serves(minted, client)
			fx.ops.newClient = func(_ forge.Kind, _ string, tok forge.Token, _ *http.Client) forge.Client {
				fx.built = append(fx.built, tok)
				return noPushRight{fx.clients[tok]}
			}
			fx.ops.installationToken = func(_ context.Context, _ *http.Client, host string, key forge.AppKey, r forge.Repo, _ time.Time) (forge.Token, error) {
				if host != testHost || key.AppID != "4711" || key.PrivateKey != forge.NewToken([]byte(engineToken)) || r != engineRepo(t) {
					t.Errorf("the App has the host %q, the ID %q, and the repository %+v", host, key.AppID, r)
				}
				if tc.err != nil {
					return forge.Token{}, tc.err
				}
				return forge.NewToken([]byte(minted)), nil
			}
			check := fx.ops.Check(t.Context(), checkReq())
			pull := fx.ops.PullRequest(t.Context(), prReq())
			if tc.code == "" {
				if !check.OK || !pull.OK || client.pushTests != 1 {
					t.Errorf("check = %+v, pull request = %+v, %d push tests", check, pull, client.pushTests)
				}
				return
			}
			for _, st := range []forgeapi.Status{check.Status, pull.Status} {
				if st.Code != tc.code || !strings.Contains(st.Error, tc.text) {
					t.Errorf("status %+v, want %s with %q", st, tc.code, tc.text)
				}
			}
			if len(fx.built) != 0 || fx.warnings() != 2 {
				t.Errorf("%d clients and %d warnings, want none and one for each request", len(fx.built), fx.warnings())
			}
		})
	}
}

// noPushRight is a client whose repository answer has no push right.
type noPushRight struct{ forge.Client }

func (c noPushRight) Repository(ctx context.Context, r forge.Repo) (forge.Info, error) {
	info, err := c.Client.Repository(ctx, r)
	info.Push = false
	return info, err
}

// TestRepositoryGoneReadsDeclaration proves that a refused read confirms nothing and
// makes no client, and that a good read makes one with the value.
func TestRepositoryGoneReadsDeclaration(t *testing.T) {
	fx := newEngineFixture(t, declaration("a-forge", withRefusedRole), declaration("b-forge"))
	fx.serves(engineToken, &scopedClient{fakeClient: &fakeClient{repoErr: forge.ErrNotFound}, all: true})
	if !fx.ops.RepositoryGone(t.Context(), "payments", testRepoURL) {
		t.Error("the declaration does not confirm the missing repository")
	}
	if !slices.Equal(fx.built, []forge.Token{forge.NewToken([]byte(engineToken))}) {
		t.Errorf("%d clients were made, want one with the value", len(fx.built))
	}
}

// brokenReader answers an error with no reason, which no reader of the engine does.
type brokenReader struct{}

func (brokenReader) Read(context.Context, secrets.Subject, []secrets.Ref) ([]secrets.Secret, error) {
	return nil, errors.New("text of another package")
}

func TestUnknownReadErrorStaysInside(t *testing.T) {
	fx := newEngineFixture(t, declaration("forge"))
	fx.ops.Engine = &EngineCredentials{Reader: brokenReader{}}
	rep := fx.ops.Check(t.Context(), checkReq())
	if rep.Code != forgeapi.CodeForgeUnreachable || strings.Contains(rep.Error+fx.logBuf.String(), "another package") {
		t.Errorf("reply %+v, log %s", rep, fx.logBuf.String())
	}
}

// TestReadOnlyAfterRefusal proves that the read-only pick reports a retry only when a
// retry can change the result. Each case also holds a Secret whose token can push.
func TestReadOnlyAfterRefusal(t *testing.T) {
	app := declaration("a-app", func(c *v1alpha1.EngineCredential) {
		c.Kind = v1alpha1.EngineCredentialGitHubApp
		c.From.Fields = map[string]string{"appID": "app", "privateKey": "token"}
	})
	gone := declaration("a-forge", func(c *v1alpha1.EngineCredential) {
		c.From.Role, c.From.Path = "absent", secretstest.MountV2+"/none"
	})
	for name, tc := range map[string]struct {
		credentials []v1alpha1.EngineCredential
		kind        forge.Kind
		locked      bool
		repoErr     error
		code        string // "" means ErrNoReadOnlyCredential
		event       string // "" means no read of the engine
	}{
		"refused role":    {credentials: []v1alpha1.EngineCredential{declaration("a-forge", withRefusedRole)}, event: "payments a-forge LoginRefused"},
		"absent secret":   {credentials: []v1alpha1.EngineCredential{gone}, event: "payments a-forge NotFound"},
		"wrong App key":   {credentials: []v1alpha1.EngineCredential{app}, kind: forge.KindGitHub, event: "payments a-app"},
		"App on a Gitea":  {credentials: []v1alpha1.EngineCredential{app}},
		"locked engine":   {credentials: []v1alpha1.EngineCredential{declaration("a-forge")}, locked: true, code: forgeapi.CodeForgeUnreachable, event: "payments a-forge EngineLocked"},
		"rate limit last": {credentials: []v1alpha1.EngineCredential{declaration("a-forge", withRefusedRole)}, repoErr: &forge.RateLimitError{Status: 429}, code: forgeapi.CodeForgeUnreachable, event: "payments a-forge LoginRefused"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newEngineFixture(t, tc.credentials...)
			// This role can read the path, and the engine holds no secret there.
			fx.engine.Allow(secretstest.Rule{Role: gone.From.Role, Claims: map[string]string{"purpose": "forge", "tenant": "payments"}, Paths: []string{gone.From.Path}})
			if tc.kind != "" {
				fx.ops.detect = func(context.Context, *http.Client, string) (forge.Kind, error) { return tc.kind, nil }
			}
			if tc.locked {
				fx.engine.SetLocked(true)
			}
			fx.secrets.addCred("s", "z-push", "tok-push")
			client := pushable()
			client.repoErr = tc.repoErr
			fx.serves("tok-push", client)
			_, _, err := fx.ops.ReadOnlyToken(t.Context(), "payments", testRepoURL)
			if got := strings.Join(fx.events, ", "); got != tc.event {
				t.Errorf("events %q, want %q", got, tc.event)
			}
			if tc.code == "" {
				if !errors.Is(err, ErrNoReadOnlyCredential) {
					t.Errorf("error %v, want ErrNoReadOnlyCredential", err)
				}
				return
			}
			if errors.Is(err, ErrNoReadOnlyCredential) || asStatus(err).Code != tc.code {
				t.Errorf("error %v, want the code %s", err, tc.code)
			}
		})
	}
}
