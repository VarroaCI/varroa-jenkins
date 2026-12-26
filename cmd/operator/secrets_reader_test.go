package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const engineReaderPath = secretstest.MountV2 + "/forge"

// engineObject is a SecretsEngine object. address selects the engine of the test.
func engineObject(name, uid, address string, generation int64, age time.Duration) *v1alpha1.SecretsEngine {
	return &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Generation: generation,
			CreationTimestamp: metav1.NewTime(time.Unix(1_750_000_000, 0).Add(-age))},
		Spec: v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{Address: address}},
	}
}

func signedBy(m *secretstest.Memory) secretstest.TokenFunc {
	return func(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
		return m.Sign(secretstest.KeyCurrent, forgeClaims(by)), nil
	}
}

// forgeClaims are the claims that the recorder gives for a read of the operator.
func forgeClaims(by secrets.Subject) map[string]any {
	return secretstest.Claims(time.Now(), map[string]any{"purpose": string(by.Purpose), "tenant": by.Tenant,
		"sub": "cluster:core:tenant:" + by.Tenant + ":purpose:" + string(by.Purpose), "job": nil, "ref": nil, "ref_type": nil,
		"fork": nil, "repository": nil, "script": nil, "run_id": nil, "upstream_tenant": nil})
}

func newMemory(value string) *secretstest.Memory {
	m := secretstest.NewMemory(time.Now)
	m.Write(engineReaderPath, map[string]any{"token": value})
	m.Allow(secretstest.Rule{Role: "forge", Claims: map[string]string{"purpose": "forge"}, Paths: []string{engineReaderPath}})
	return m
}

func TestReaderFollowsTheEngine(t *testing.T) {
	engines := map[string]*secretstest.Memory{"one": newMemory("stub-value-one"), "two": newMemory("stub-value-two")}
	opened := 0
	store := crdstore.NewFake()
	var log bytes.Buffer
	r := newEngineReader(store, signedBy(engines["one"]), secrets.DefaultLimits, slog.New(slog.NewTextHandler(&log, nil)))
	r.open = func(spec v1alpha1.SecretsEngineSpec) (secrets.Provider, error) {
		opened++
		if m := engines[spec.OpenBao.Address]; m != nil {
			return m, nil
		}
		return nil, errors.New("the address is not valid")
	}
	read := func(engine string) string {
		t.Helper()
		found, err := r.Read(t.Context(), secrets.Subject{Purpose: identity.PurposeForge, Tenant: "payments"},
			[]secrets.Ref{{Engine: engine, Role: "forge", Path: engineReaderPath, Fields: []string{"token"}}})
		if err != nil {
			reason, _ := secrets.ReasonOf(err)
			return string(reason)
		}
		return string(found[0].Fields["token"].Reveal())
	}
	step := func(name, engine, want string, wantOpened int) {
		t.Helper()
		if got := read(engine); got != want || opened != wantOpened {
			t.Errorf("%s: %q after %d providers, want %q after %d", name, got, opened, want, wantOpened)
		}
	}

	step("no object", "main", "InvalidReference", 0)
	crdstore.MustSeed(store, engineObject("main", "u1", "one", 1, 0))
	step("the first read", "main", "stub-value-one", 1)
	step("the same object", "main", "stub-value-one", 1)
	step("another name", "other", "InvalidReference", 1)
	crdstore.MustSeed(store, engineObject("main", "u1", "two", 2, 0))
	step("a new generation", "main", "stub-value-two", 2)
	crdstore.MustSeed(store, engineObject("main", "u1", "bad", 3, 0))
	step("a wrong address", "main", "InvalidReference", 3)
	crdstore.MustSeed(store, engineObject("main", "u2", "one", 2, 0))
	step("a new object of the same name", "main", "stub-value-one", 4)
	crdstore.MustSeed(store, engineObject("older", "u3", "two", 1, time.Hour))
	step("an older object counts", "older", "stub-value-two", 5)
	step("the younger object does not count", "main", "InvalidReference", 5)

	gvr, err := crdstore.GVRFor[v1alpha1.SecretsEngine]()
	if err != nil {
		t.Fatal(err)
	}
	store.FailAlways("list", gvr, errors.New("the API server is away"))
	step("no answer of the API server", "older", "IdentityUnavailable", 5)
	if !strings.Contains(log.String(), "the API server is away") {
		t.Error("the log does not name the failed read of the object")
	}
}

func TestForgeEvents(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	var got []activity.Event
	events := &secretEvents{cluster: "core", publish: func(e activity.Event) { got = append(got, e) }, now: func() time.Time { return now }}
	refused := secrets.NewError(secrets.ReasonLoginRefused)
	refused.Claim = "tenant"

	events.note("payments", "forge", nil)
	events.note("payments", "forge", nil)
	events.note("payments", "forge", refused)
	events.note("payments", "forge", fmt.Errorf("with a second text: %w", refused))
	events.note("payments", "forge", secrets.NewError(secrets.ReasonEngineLocked))
	events.note("payments", "other", nil)
	events.note("search", "forge", nil)
	now = now.Add(time.Hour)
	events.note("payments", "forge", nil)

	type row struct{ tenant, kind, name, severity, reason, message string }
	want := []row{
		{"payments", activity.SecretReadType, "forge", "info", "", "The secrets engine gave forge."},
		{"payments", activity.SecretRefusedType, "forge", "warning", "LoginRefused", "The read of forge failed: LoginRefused (tenant)."},
		{"payments", activity.SecretRefusedType, "forge", "warning", "EngineLocked", "The read of forge failed: EngineLocked."},
		{"payments", activity.SecretReadType, "other", "info", "", "The secrets engine gave other."},
		{"search", activity.SecretReadType, "forge", "info", "", "The secrets engine gave forge."},
		{"payments", activity.SecretReadType, "forge", "info", "", "The secrets engine gave forge."},
	}
	rows := make([]row, 0, len(got))
	for _, e := range got {
		rows = append(rows, row{e.ItemPath, e.Type, e.SecretName, e.Severity, e.Reason, e.Message})
		if e.Tenant != activity.PipelinesTenant(e.ItemPath) || e.Cluster != "core" || e.Source != "operator" {
			t.Errorf("event %+v does not name its tenant, cluster, and source", e)
		}
	}
	if !slices.Equal(rows, want) {
		t.Errorf("events\n%q\nwant\n%q", rows, want)
	}
	if len(events.sent) != 1 {
		t.Errorf("the list holds %d keys after one hour, want one", len(events.sent))
	}
}

// TestForgeEngineOff passes no store and no connection: a use of one is a panic.
func TestForgeEngineOff(t *testing.T) {
	if forgeEngine(false, nil, nil, "core", nil, nil) != nil {
		t.Error("the forge calls read the engine with the feature off")
	}
}

// The stubs of the search. No forge gives a token of this form.
const (
	searchedToken        = "stub-forge-token <&> 7d20c9"
	searchedInstallation = "ghs_stub-installation-token-c31f"
	searchedSHA          = "0123456789abcdef0123456789abcdef01234567"
	searchedBuildURL     = "https://cell.example.org/job/payments/job/app/7/"
)

// stubForges is the API of a GitHub host and of a Gitea host. It notes the token
// and the path of each request.
type stubForges struct {
	server *httptest.Server
	mu     sync.Mutex
	tokens map[string]bool
	calls  []string
	// refuse answers 401 with the text of the header to each request with a token.
	refuse bool
}

func newStubForges(t *testing.T) *stubForges {
	t.Helper()
	f := &stubForges{tokens: map[string]bool{}}
	f.server = httptest.NewTLSServer(f)
	t.Cleanup(f.server.Close)
	return f
}

// RoundTrip sends the request of each host to the stub, so no test reaches a forge.
func (f *stubForges) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.URL.Host, out.Host = strings.TrimPrefix(f.server.URL, "https://"), r.URL.Host
	return f.server.Client().Transport.RoundTrip(out)
}

func (f *stubForges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	_, token, _ := strings.Cut(header, " ")
	f.mu.Lock()
	call := r.Method + " " + r.Host + r.URL.Path
	f.calls = append(f.calls, call)
	if token != "" {
		f.tokens[token] = true
	}
	refuse := f.refuse
	f.mu.Unlock()
	if refuse && token != "" {
		http.Error(w, header, http.StatusUnauthorized)
		return
	}
	repo := "/repos/acme/app"
	status := `{"state":"pending","total_count":1,"statuses":[{"context":"ci","state":"pending","status":"pending","target_url":"` + searchedBuildURL + `"}]}`
	answer, ok := map[string]string{
		"GET git.example.org/api/v1/version":                                        `{"version":"15.0.0"}`,
		"GET git.example.org/api/v1" + repo:                                         `{"default_branch":"main","permissions":{"push":true}}`,
		"GET git.example.org/api/v1" + repo + "/branches/main":                      `{"commit":{"id":"` + searchedSHA + `"}}`,
		"POST git.example.org/api/v1" + repo + "/branches":                          `{}`,
		"GET git.example.org/api/v1" + repo + "/contents":                           `[]`,
		"POST git.example.org/api/v1" + repo + "/contents/Jenkinsfile":              `{}`,
		"POST git.example.org/api/v1" + repo + "/pulls":                             `{"html_url":"https://git.example.org/acme/app/pulls/3","number":3}`,
		"GET git.example.org/api/v1" + repo + "/commits/" + searchedSHA + "/status": status,
		"POST git.example.org/api/v1" + repo + "/statuses/" + searchedSHA:           `{}`,

		"GET api.github.com" + repo + "/installation":                       `{"id":77}`,
		"POST api.github.com/app/installations/77/access_tokens":            `{"token":"` + searchedInstallation + `"}`,
		"GET api.github.com" + repo:                                         `{"default_branch":"main","permissions":{"push":false}}`,
		"GET api.github.com" + repo + "/git/ref/heads/main":                 `{"object":{"sha":"` + searchedSHA + `"}}`,
		"POST api.github.com" + repo + "/git/refs":                          `{}`,
		"GET api.github.com" + repo + "/contents":                           `[]`,
		"PUT api.github.com" + repo + "/contents/Jenkinsfile":               `{}`,
		"POST api.github.com" + repo + "/pulls":                             `{"html_url":"https://github.com/acme/app/pull/4","number":4}`,
		"GET api.github.com" + repo + "/commits/" + searchedSHA + "/status": status,
		"POST api.github.com" + repo + "/statuses/" + searchedSHA:           `{}`,
	}[call]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(answer))
}

// signedIn returns the tokens that the stub got.
func (f *stubForges) signedIn() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.tokens))
}

func (f *stubForges) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// noForgeSecrets is an agent namespace with no credential Secret.
type noForgeSecrets struct{}

func (noForgeSecrets) ListSecrets(context.Context, string, string) ([]map[string][]byte, error) {
	return nil, nil
}

func (noForgeSecrets) GetSecretAnnotations(context.Context, string, string) (map[string]string, error) {
	return nil, errors.New("not expected")
}

// busTap keeps each message of the bus. The answer to an identity request holds the
// identity by design, so the tap keeps it apart.
type busTap struct {
	mu         sync.Mutex
	inboxes    map[string]bool
	messages   strings.Builder
	identities strings.Builder
	subjects   map[string]int
}

func (b *busTap) take(m *nats.Msg) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m.Subject == bus.LedgerIdentitySubject("core", bus.IdentityKindOperator) {
		b.inboxes[m.Reply] = true
	}
	if b.inboxes[m.Subject] {
		b.identities.Write(m.Data)
		return
	}
	b.subjects[m.Subject]++
	fmt.Fprintf(&b.messages, "%s %s\n", m.Subject, m.Data)
}

// lockedBuffer is a log that two goroutines can write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestNoSecretValueFromForge sets a commit status and opens a pull request, one time
// with a token and one time with a GitHub App. Then the forge refuses each token, and
// the engine is locked. No log line, no reply, no event, and no message on the bus
// but the answer to the identity request has a hidden text.
func TestNoSecretValueFromForge(t *testing.T) {
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	appKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(private)}))

	engine := secretstest.NewMemory(time.Now)
	engine.Write(engineReaderPath, map[string]any{"token": searchedToken, "key": appKey, "app": "4711"})
	engine.Allow(secretstest.Rule{Role: "forge", Claims: map[string]string{"purpose": "forge", "tenant": "payments"}, Paths: []string{engineReaderPath}})
	store := crdstore.NewFake()
	declare := func(id, kind, host string, fields map[string]string) v1alpha1.EngineCredential {
		return v1alpha1.EngineCredential{ID: id, Kind: kind, AllowedHosts: []string{host},
			From: v1alpha1.EngineRef{Engine: "main", Role: "forge", Path: engineReaderPath, Fields: fields}}
	}
	crdstore.MustSeed(store, engineObject("main", "u1", "memory", 1, 0), &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents",
			Secrets: &v1alpha1.TenantSecretsSpec{Credentials: []v1alpha1.EngineCredential{
				declare("a-token", v1alpha1.EngineCredentialSecretText, "git.example.org", map[string]string{"secret": "token"}),
				declare("an-app", v1alpha1.EngineCredentialGitHubApp, "github.com", map[string]string{"appID": "app", "privateKey": "key"}),
			}}}},
	})

	// The bus: the tap, the stub of the recorder, and the operator.
	server := startLedgerActionNATS(t)
	connect := func() *bus.Conn {
		conn, err := bus.Connect(server.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	tap := &busTap{inboxes: map[string]bool{}, subjects: map[string]int{}}
	tapConn, recorder, operator := connect(), connect(), connect()
	if _, err := tapConn.NATSConn().Subscribe(">", tap.take); err != nil {
		t.Fatal(err)
	}
	if err := tapConn.NATSConn().Flush(); err != nil {
		t.Fatal(err)
	}
	var signedMu sync.Mutex
	var identities []string
	var asked []identity.Subject
	if _, err := recorder.NATSConn().Subscribe(bus.LedgerIdentitySubject("core", bus.IdentityKindOperator), func(m *nats.Msg) {
		var req identity.Request
		if err := json.Unmarshal(m.Data, &req); err != nil {
			t.Error("the identity request is not JSON")
		}
		token := engine.Sign(secretstest.KeyCurrent, forgeClaims(req.Subject))
		signedMu.Lock()
		identities, asked = append(identities, token.Raw()), append(asked, req.Subject)
		signedMu.Unlock()
		reply, err := identity.EncodeReply(identity.Reply{Token: token})
		if err != nil {
			t.Error("the reply has no encoded form")
		}
		_ = m.Respond(reply)
	}); err != nil {
		t.Fatal(err)
	}
	if err := recorder.NATSConn().Flush(); err != nil {
		t.Fatal(err)
	}

	log := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var events []activity.Event
	publisher := activity.NewPublisher("core", operator)
	credentials := forgeEngine(true, store, operator, "core", func(e activity.Event) {
		events = append(events, e)
		publisher.Publish(e)
	}, logger)
	credentials.Reader.(*engineReader).open = func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return engine, nil }
	forges := newStubForges(t)
	ops := forgeops.New(store, noForgeSecrets{}, &http.Client{Transport: forges}, logger)
	ops.Engine = credentials

	var replies strings.Builder
	calls := func(host string) (ended int, pull forgeapi.PullRequestReply, statusErr error) {
		repo := "https://" + host + "/acme/app"
		ended, statusErr = ops.EndPendingStatus(t.Context(), forgeapi.CommitStatusRequest{Tenant: "payments", Repo: repo, SHA: searchedSHA,
			JobPath: "payments/app", BuildNumber: 7, Reason: "cell-lost", JenkinsURL: "https://cell.example.org/"})
		pull = ops.PullRequest(t.Context(), forgeapi.PullRequestRequest{Tenant: "payments", Repo: repo, Branch: forgeapi.ProposalBranch,
			Title: "Add a Jenkinsfile", CommitMessage: "Add a Jenkinsfile", Files: []forgeapi.File{{Path: "Jenkinsfile", Content: "pipeline {}"}}})
		fmt.Fprintf(&replies, "%v %+v\n", statusErr, pull)
		return ended, pull, statusErr
	}
	hosts := []string{"git.example.org", "github.com"}
	for _, host := range hosts {
		if ended, pull, err := calls(host); err != nil || ended != 1 || !pull.OK {
			t.Fatalf("%s: %d statuses, %v, %+v", host, ended, err, pull)
		}
	}
	for _, call := range []string{"POST git.example.org/api/v1/repos/acme/app/statuses/" + searchedSHA, "POST api.github.com/repos/acme/app/statuses/" + searchedSHA,
		"POST git.example.org/api/v1/repos/acme/app/pulls", "POST api.github.com/repos/acme/app/pulls"} {
		if n := forges.count(call); n != 1 {
			t.Errorf("%d calls of %s, want one", n, call)
		}
	}
	forges.mu.Lock()
	forges.refuse = true
	forges.mu.Unlock()
	for _, host := range hosts {
		if _, pull, err := calls(host); err == nil || pull.OK {
			t.Errorf("%s: a refused token gives %v and %+v", host, err, pull)
		}
	}
	engine.SetLocked(true)
	for _, host := range hosts {
		if _, pull, err := calls(host); err == nil || pull.Code != forgeapi.CodeForgeUnreachable {
			t.Errorf("%s: a locked engine gives %v and %+v", host, err, pull)
		}
	}
	if len(events) != 4 {
		t.Errorf("%d events, want one read and one refusal for each declaration", len(events))
	}
	want := identity.Subject{Purpose: identity.PurposeForge, Tenant: "payments"}
	signedMu.Lock()
	if len(asked) != 12 || slices.ContainsFunc(asked, func(s identity.Subject) bool { return s != want }) {
		t.Errorf("the identity requests are %+v, want twelve times %+v", asked, want)
	}
	hidden := slices.Concat([]string{searchedToken, searchedInstallation, appKey}, identities, forges.signedIn())
	signedMu.Unlock()
	if apps := len(forges.signedIn()) - 2; apps < 1 {
		t.Error("the stub got no App token")
	}

	// A message after the others proves that the tap has them all.
	const last = "test.last"
	if err := operator.NATSConn().Flush(); err != nil {
		t.Fatal(err)
	}
	if err := operator.NATSConn().Publish(last, []byte("end")); err != nil {
		t.Fatal(err)
	}
	waitTap := func(subject string) {
		t.Helper()
		for range 500 {
			tap.mu.Lock()
			seen := tap.subjects[subject]
			tap.mu.Unlock()
			if seen > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the tap has no message on %s", subject)
	}
	waitTap(last)

	forms := secretstest.Forms(t, hidden...)
	places := func() map[string]string {
		eventText, err := json.Marshal(events)
		if err != nil {
			t.Fatal(err)
		}
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return map[string]string{"the log": log.String(), "an event": string(eventText), "a reply": replies.String(), "the bus": tap.messages.String()}
	}
	for place, text := range places() {
		if text == "" {
			t.Errorf("the search does not see %s", place)
		}
		if secretstest.Holds(text, forms) {
			t.Errorf("a hidden text is in %s", place)
		}
	}
	if tap.subjects[bus.ActivityGlobal("core")] != 4 {
		t.Errorf("the bus has the subjects %v, want four events", tap.subjects)
	}
	if !secretstest.Holds(tap.identities.String(), forms) {
		t.Error("the search does not find the identity in the answer to its request")
	}

	// Each place gives a planted text to the search.
	logger.Info("planted", "text", searchedToken)
	events = append(events, activity.Event{Message: searchedToken})
	replies.WriteString(appKey)
	if err := operator.NATSConn().Publish("test.planted", []byte(identities[0])); err != nil {
		t.Fatal(err)
	}
	waitTap("test.planted")
	for place, text := range places() {
		if !secretstest.Holds(text, forms) {
			t.Errorf("the search does not find a planted text in %s", place)
		}
	}
}
