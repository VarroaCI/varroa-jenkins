package tokenendpoint

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/actortoken"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const (
	runID      = "019a0000-0000-7000-8000-000000000001"
	actorToken = "actor-token-value"
	repository = "https://git.example.com/a/b"
	modelHost  = "models.example.com"
)

// The values that no log line and no refusal may hold.
var (
	sessionValue = "session-" + "value"
	forgeValue   = "forge-" + "value"
	modelValue   = "model-" + "value"
)

var errDown = errors.New("connection refused")

type fixture struct {
	tenants   *crdstore.Fake
	replies   map[string]tokenapi.Reply
	askErr    error
	actorErr  error
	forgeUser string
	forgeErr  error
	getErr    error

	labels      map[string]string
	annotations map[string]string
	data        map[string][]byte

	// The test replaces these parts of the handler.
	engine *Engine
	forge  Forge
	runs   Runs

	asked       tokenapi.Request
	secretReads []string
	log         bytes.Buffer
}

func (f *fixture) Verify(_ context.Context, raw string) (string, error) {
	if f.actorErr != nil {
		return "", f.actorErr
	}
	if raw != actorToken {
		return "", actortoken.ErrInvalid
	}
	return runID, nil
}

func (f *fixture) Ask(_ context.Context, req tokenapi.Request) (tokenapi.Reply, error) {
	f.asked = req
	if f.askErr != nil {
		return tokenapi.Reply{}, f.askErr
	}
	if reply, ok := f.replies[req.Audience]; ok {
		return reply, nil
	}
	return tokenapi.Reply{Code: tokenapi.CodeUnknownAudience}, nil
}

func (f *fixture) ReadOnlyToken(_ context.Context, tenant, repoURL string) (string, string, error) {
	f.secretReads = append(f.secretReads, "forge")
	if tenant != "tenant-a" || repoURL != repository {
		return "", "", errors.New("wrong arguments")
	}
	return f.forgeUser, forgeValue, f.forgeErr
}

func (f *fixture) GetSecretObject(_ context.Context, name, namespace string) (*corev1.Secret, error) {
	f.secretReads = append(f.secretReads, "get")
	if name != "model" || namespace != "agents-a" {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Labels: f.labels, Annotations: f.annotations}, Data: f.data}, nil
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	reach := func(host, secret string) tokenapi.Reply {
		return tokenapi.Reply{OK: true, Tenant: "tenant-a", TenantUID: "uid-a", AgentNamespace: "agents-a",
			Reach: &tokenapi.ReachRef{SecretName: secret, Key: "key", Host: host}}
	}
	tenants := crdstore.NewFake()
	crdstore.MustSeed(tenants, &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "uid-a"}})
	return &fixture{
		tenants: tenants,
		replies: map[string]tokenapi.Reply{
			"varroa":    {OK: true, Tenant: "tenant-a", TenantUID: "uid-a", SessionToken: sessionValue, ExpiresIn: 600},
			"workspace": {OK: true, Tenant: "tenant-a", TenantUID: "uid-a", Repository: repository},
			"reach/0":   reach(modelHost, "model"),
			"reach/1":   reach("other.example.com", "model"),
			"reach/2":   reach(modelHost, "absent"),
		},
		annotations: map[string]string{bundle.AllowedHostsAnnotation: modelHost},
		data:        map[string][]byte{"key": []byte(modelValue + "\n")},
	}
}

func form(audience string) url.Values {
	return url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {actorToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
		"audience":           {audience},
	}
}

func (f *fixture) post(t *testing.T, values url.Values) *httptest.ResponseRecorder {
	t.Helper()
	h := &Handler{
		Cluster: "core", Actors: f, Runs: f, Tenants: f.tenants, Forge: f, Secrets: f,
		Engine: f.engine,
		Logger: slog.New(slog.NewTextHandler(&f.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if f.forge != nil {
		h.Forge = f.forge
	}
	if f.runs != nil {
		h.Runs = f.runs
	}
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	for _, value := range []string{actorToken, sessionValue, forgeValue, modelValue} {
		if strings.Contains(f.log.String(), value) {
			t.Errorf("the log holds the value %s", value)
		}
	}
	return rec
}

func wantError(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != fmt.Sprintf(`{"error":%q}`, code) {
		t.Errorf("%s: answer = %d %s, want %d %s", name, rec.Code, rec.Body.String(), status, code)
	}
}

func TestAnswers(t *testing.T) {
	basic := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct {
		audience, user, want string
		expiresIn            int
	}{
		{"varroa", "", sessionValue, 600},
		{"workspace", "", basic("x-access-token:" + forgeValue), 300},
		{"workspace", "reader", basic("reader:" + forgeValue), 300},
		{"reach/0", "", modelValue, 300},
	} {
		f := newFixture(t)
		f.forgeUser = tc.user
		rec := f.post(t, form(tc.audience))
		var got answer
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %d %v", tc.audience, rec.Code, err)
		}
		want := answer{AccessToken: tc.want, IssuedTokenType: "urn:ietf:params:oauth:token-type:access_token", TokenType: "Bearer", ExpiresIn: tc.expiresIn}
		if rec.Code != http.StatusOK || got != want {
			t.Errorf("%s: answer = %d %+v", tc.audience, rec.Code, got)
		}
		if f.asked != (tokenapi.Request{Cluster: "core", RunID: runID, Audience: tc.audience}) {
			t.Errorf("%s: request = %+v", tc.audience, f.asked)
		}
		if tc.audience == "varroa" && len(f.secretReads) != 0 {
			t.Errorf("varroa: secret reads = %v", f.secretReads)
		}
		if !strings.Contains(f.log.String(), runID) || !strings.Contains(f.log.String(), tc.audience) {
			t.Errorf("%s: the log does not name the run and the audience: %s", tc.audience, f.log.String())
		}
	}
}

func TestInvalidRequests(t *testing.T) {
	for name, edit := range map[string]func(url.Values){
		"no grant type":       func(v url.Values) { v.Del("grant_type") },
		"other grant type":    func(v url.Values) { v.Set("grant_type", "client_credentials") },
		"no subject token":    func(v url.Values) { v.Del("subject_token") },
		"other token type":    func(v url.Values) { v.Set("subject_token_type", "urn:ietf:params:oauth:token-type:access_token") },
		"no audience":         func(v url.Values) { v.Del("audience") },
		"two audiences":       func(v url.Values) { v.Add("audience", "varroa") },
		"a body over the cap": func(v url.Values) { v.Set("pad", strings.Repeat("x", maxBodyBytes)) },
	} {
		f, values := newFixture(t), form("varroa")
		edit(values)
		wantError(t, name, f.post(t, values), http.StatusBadRequest, "invalid_request")
	}
}

// TestRefusals proves that a refusal is 403 and gives no credential.
func TestRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, audience string
		edit           func(f *fixture)
	}{
		{"an actor token that is not valid", "varroa", func(f *fixture) { f.actorErr = fmt.Errorf("%w: time", actortoken.ErrInvalid) }},
		{"an ended run", "varroa", func(f *fixture) { f.replies["varroa"] = tokenapi.Reply{Code: tokenapi.CodeNotRunning} }},
		{"an unknown audience", "https://api.example.com", func(*fixture) {}},
		{"a tenant with only a push credential", "workspace", func(f *fixture) { f.forgeErr = forgeops.ErrNoReadOnlyCredential }},
		{"a repository that is not valid", "workspace", func(f *fixture) { f.forgeErr = forgeops.ErrInvalidBase }},
		{"a Secret that does not allow the host", "reach/1", func(*fixture) {}},
		{"a Secret with no allowed hosts", "reach/0", func(f *fixture) { f.annotations = nil }},
		{"a Secret that is a tenant credential", "reach/0", func(f *fixture) { f.labels = map[string]string{v1alpha1.TenantCredentialLabel: "true"} }},
		{"a Secret that does not exist", "reach/2", func(*fixture) {}},
		{"a Secret with no key", "reach/0", func(f *fixture) { f.data = nil }},
		{"a reply with no reach entry", "reach/0", func(f *fixture) { f.replies["reach/0"] = f.replies["workspace"] }},
		{"a reply with no repository", "workspace", func(f *fixture) { f.replies["workspace"] = f.replies["reach/0"] }},
	} {
		f := newFixture(t)
		tc.edit(f)
		wantError(t, tc.name, f.post(t, form(tc.audience)), http.StatusForbidden, "access_denied")
	}
}

// TestErrorsAreNoRefusal proves that a failed read is 503 with no credential.
func TestErrorsAreNoRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, audience string
		edit           func(f *fixture)
	}{
		{"no key set", "varroa", func(f *fixture) { f.actorErr = fmt.Errorf("%w: %w", actortoken.ErrUnavailable, errDown) }},
		{"no agent runner", "varroa", func(f *fixture) { f.askErr = errDown }},
		{"an agent runner with no store", "varroa", func(f *fixture) { f.replies["varroa"] = tokenapi.Reply{Code: tokenapi.CodeUnavailable} }},
		{"the forge is down", "workspace", func(f *fixture) { f.forgeErr = errDown }},
		{"no Secret read", "reach/0", func(f *fixture) { f.getErr = errDown }},
	} {
		f := newFixture(t)
		tc.edit(f)
		wantError(t, tc.name, f.post(t, form(tc.audience)), http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

// TestReachReadsTheSecretOnce proves that the checks and the value come from one
// read of the Secret.
func TestReachReadsTheSecretOnce(t *testing.T) {
	f := newFixture(t)
	if rec := f.post(t, form("reach/0")); rec.Code != http.StatusOK || len(f.secretReads) != 1 {
		t.Errorf("answer = %d, secret reads = %v, want one", rec.Code, f.secretReads)
	}
}

// TestTenantObjectComesBeforeASecret proves that the endpoint reads no
// credential for a run of another Tenant object.
func TestTenantObjectComesBeforeASecret(t *testing.T) {
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	for _, audience := range []string{"varroa", "workspace", "reach/0"} {
		replaced, gone, noUID, down := newFixture(t), newFixture(t), newFixture(t), newFixture(t)
		for f, uid := range map[*fixture]types.UID{replaced: "uid-old", noUID: ""} {
			reply := f.replies[audience]
			reply.TenantUID = uid
			f.replies[audience] = reply
		}
		if err := gone.tenants.DeleteObject(context.Background(), gvr, "", "tenant-a"); err != nil {
			t.Fatal(err)
		}
		down.tenants.FailNext("get", gvr, errDown)
		wantError(t, audience+": replaced Tenant", replaced.post(t, form(audience)), http.StatusForbidden, "access_denied")
		wantError(t, audience+": deleted Tenant", gone.post(t, form(audience)), http.StatusForbidden, "access_denied")
		wantError(t, audience+": no Tenant UID", noUID.post(t, form(audience)), http.StatusForbidden, "access_denied")
		wantError(t, audience+": failed Tenant read", down.post(t, form(audience)), http.StatusServiceUnavailable, "temporarily_unavailable")
		for _, f := range []*fixture{replaced, gone, noUID, down} {
			if len(f.secretReads) != 0 {
				t.Errorf("%s: secret reads = %v", audience, f.secretReads)
			}
		}
	}
}
