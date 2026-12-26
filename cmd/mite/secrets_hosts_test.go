package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// declared is a declaration of the test secret.
func declared(id string, hosts ...string) v1alpha1.EngineCredential {
	return v1alpha1.EngineCredential{
		ID: id, Kind: v1alpha1.EngineCredentialUsernamePassword, Use: v1alpha1.EngineCredentialUsePipeline, Encoding: "text",
		From:         v1alpha1.EngineRef{Engine: "main", Role: "deploy", Path: testSecretPath, Fields: map[string]string{"username": "user", "password": "password"}},
		AllowedHosts: hosts,
	}
}

func (m *secretsMite) sendDeclarations(t *testing.T, revision string, tenants map[string][]v1alpha1.EngineCredential) {
	t.Helper()
	state := &mitev1.SecretsState{Revision: revision, EngineName: "main", EngineJson: `{}`}
	for name, list := range tenants {
		raw, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		state.Tenants = append(state.Tenants, &mitev1.TenantSecrets{Tenant: name, CredentialsJson: string(raw)})
	}
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: state}}
	m.waitMode(t, secretsOn, revision)
}

// byID makes the test body name a declaration in place of the references.
func byID(id string, change func(*secretsReadBody)) func(*secretsReadBody) {
	return func(b *secretsReadBody) {
		b.Credential, b.NamesRun = id, true
		b.Engine, b.Role, b.Refs = "", "", nil
		if change != nil {
			change(b)
		}
	}
}

func wantDeclared(t *testing.T, answer secretsReadAnswer) {
	t.Helper()
	got := map[string]string{}
	for _, v := range answer.Values {
		raw, err := base64.StdEncoding.DecodeString(v.Value)
		if err != nil || v.Path != "" {
			t.Errorf("the field %s has a path, or no Base64 text", v.Field)
		}
		got[v.Field] = string(raw)
	}
	if answer.Reason != "" || !reflect.DeepEqual(got, map[string]string{"username": "deploy", "password": testSecretValue}) {
		t.Errorf("reason %q and %d fields, want the two stored values", answer.Reason, len(got))
	}
}

// allowEachPurpose lets the role of the test read for each lookup.
func (m *secretsMite) allowEachPurpose() {
	m.engine.Allow(secretstest.Rule{Role: "deploy", Paths: []string{testSecretPath}})
}

// TestHostRule pins each row of the host rule. A refused host asks for no identity.
func TestHostRule(t *testing.T) {
	const host = "git.example.org"
	m := newSecretsMite(t, nil)
	m.allowEachPurpose()
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {declared("git", "other.example.org", host), declared("open")}})

	run := func(b *secretsReadBody) {}
	searched := func(b *secretsReadBody) { b.NamesRun = false }
	item := func(b *secretsReadBody) { b.Lookup, b.RunID = lookupItem, "" }
	project := func(b *secretsReadBody) { b.Lookup, b.RunID = lookupProject, "" }
	finished := func(b *secretsReadBody) { b.Lookup, b.Finished = lookupItem, true }
	const hint = "Use ssh:// for this remote."
	for name, tc := range map[string]struct {
		id, host string
		lookup   func(*secretsReadBody)
		refused  bool
	}{
		"a run with no host":                             {"git", "", run, false},
		"a run with a host of the list":                  {"git", host, run, false},
		"a run with another host":                        {"git", "evil.example.org", run, true},
		"a run with a host and no list":                  {"open", "evil.example.org", run, false},
		"a run with no host and no list":                 {"open", "", run, false},
		"a searched run with a host of the list":         {"git", host, searched, false},
		"a searched run with the host of a script":       {"git", "evil.example.org", searched, true},
		"a searched run with no list":                    {"open", host, searched, true},
		"a searched run with no host":                    {"git", "", searched, true},
		"an item with a host of the list":                {"git", host, item, false},
		"an item with another host":                      {"git", "evil.example.org", item, true},
		"an item with no host":                           {"git", "", item, true},
		"an item with no list":                           {"open", host, item, true},
		"a scan with a host of the list":                 {"git", host, project, false},
		"a scan with no list":                            {"open", host, project, true},
		"a finished run with a host of the list":         {"git", host, finished, false},
		"a finished run with no list":                    {"open", host, finished, true},
		"a finished run with no host":                    {"git", "", finished, true},
		"a port":                                         {"git", host + ":8443", item, false},
		"another case":                                   {"git", "Git.Example.ORG", item, false},
		"a port and another case":                        {"git", "GIT.example.org:22", project, false},
		"a host below the listed one":                    {"git", "a." + host, item, true},
		"a listed host as a part":                        {"git", host + ".evil.example", item, true},
		"a listed host as a user name":                   {"git", host + ":80@evil.example.org", item, true},
		"a listed host as a user name with another port": {"git", host + "@evil.example.org:80", item, true},
		"a port alone":                                   {"git", ":22", item, true},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(m.gateway.requests())
			got := m.read(t, byID(tc.id, func(b *secretsReadBody) { tc.lookup(b); b.Host = tc.host }))
			if !tc.refused {
				wantDeclared(t, got)
				return
			}
			if got.Reason != string(secrets.ReasonHostRefused) || got.Retry || len(got.Values) != 0 || !strings.Contains(got.Text, "The credential "+tc.id+" ") {
				t.Errorf("reason %q and text %q, want HostRefused", got.Reason, got.Text)
			}
			if noHost := tc.host == "" || tc.host == ":22"; strings.Contains(got.Text, hint) != noHost {
				t.Errorf("text %q, want the hint only for a remote with no host", got.Text)
			}
			if n := len(m.gateway.requests()); n != before {
				t.Errorf("%d identity requests for a refused host", n-before)
			}
		})
	}
	// The function itself never lets a finished run pass as a live one.
	if err := checkHost(declared("open"), lookupRun, "", true); err == nil {
		t.Error("a finished run passes with no list")
	}
}

// TestDeclarationListHoldsNoReference pins the whole list, its order, and that
// neither the list nor the log holds a role, a path, a field name, or a host.
func TestDeclarationListHoldsNoReference(t *testing.T) {
	m := newSecretsMite(t, nil)
	file := declared("a-file", "git.example.org")
	file.Kind, file.Filename, file.Description = v1alpha1.EngineCredentialSecretFile, "kubeconfig", "The cluster"
	file.From = v1alpha1.EngineRef{Engine: "engine-marker", Role: "role-marker", Path: "path-marker/x", Fields: map[string]string{"file": "field-marker"}}
	user := declared("z-user")
	user.Username = "deploy-user"
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"search": {declared("key")}, "payments": {user, file}})
	status, data, err := m.call(t, http.MethodGet, "/v1/secrets/declarations", m.loopbackToken, "")
	want := `{"revision":"r1","tenants":[` +
		`{"tenant":"payments","credentials":[{"id":"a-file","kind":"secretFile","use":"pipeline","description":"The cluster","filename":"kubeconfig"},` +
		`{"id":"z-user","kind":"usernamePassword","use":"pipeline","username":"deploy-user"}]},` +
		`{"tenant":"search","credentials":[{"id":"key","kind":"usernamePassword","use":"pipeline"}]}]}`
	if err != nil || status != http.StatusOK || strings.TrimSpace(string(data)) != want {
		t.Errorf("status %d, %v, list\n%s\nwant\n%s", status, err, data, want)
	}

	// The engine has no such name, the host is refused, and a message is not readable.
	m.read(t, byID("a-file", nil))
	m.read(t, byID("a-file", func(b *secretsReadBody) { b.Host = "evil.example.org" }))
	m.storeSecretsState(&mitev1.SecretsState{Revision: "r2", EngineName: "main", EngineJson: `{}`,
		Tenants: []*mitev1.TenantSecrets{{Tenant: "payments", CredentialsJson: `[{"id": 7, "from": {"role": "role-marker"}}]`}}})
	if got := m.currentSecrets(); got.revision != "r1" || len(got.byTenant) != 2 {
		t.Errorf("a message that is not readable replaced the state: %q", got.revision)
	}
	for _, text := range []string{"role-marker", "path-marker", "field-marker", "git.example.org"} {
		if strings.Contains(m.log.String(), text) {
			t.Errorf("the log holds %s", text)
		}
	}
}

// TestDeclarationOfAnotherTenant looks up an id that only another tenant of the
// cell declares.
func TestDeclarationOfAnotherTenant(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {declared("deploy-key")}, "billing": {declared("other")}})
	for _, item := range []string{"billing/deploy", "unknown/deploy", "payments2/deploy"} {
		got := m.read(t, byID("deploy-key", func(b *secretsReadBody) { b.ItemPath = item }))
		if got.Reason != string(secrets.ReasonInvalidReference) || len(got.Values) != 0 {
			t.Errorf("%s: reason %q, want InvalidReference", item, got.Reason)
		}
	}
	if logins, reads, _ := m.engine.Calls(); logins != 0 || reads != 0 || len(m.gateway.requests()) != 0 {
		t.Errorf("%d logins and %d reads for another tenant", logins, reads)
	}
	wantDeclared(t, m.read(t, byID("deploy-key", nil)))
}

// TestNewDeclarationServesNextRead adds, changes, and removes a declaration while
// a held desired state waits. The next read has each change.
func TestNewDeclarationServesNextRead(t *testing.T) {
	m := newSecretsMite(t, nil)
	invalid := func(when string) {
		t.Helper()
		if got := m.read(t, byID("deploy-key", nil)); got.Reason != string(secrets.ReasonInvalidReference) {
			t.Errorf("%s: reason %q, want InvalidReference", when, got.Reason)
		}
	}
	m.setHealth("healthy", "")
	m.sendDesired(&mitev1.DesiredStateCommand{SecretsEngine: true, Cell: true, ApplyWhen: "idle", MaxDeferSec: 1800, DesiredStateHash: "h"})
	waitFor(t, "the desired state does not wait", func() bool { waits, _ := m.loadDeferState(); return waits })
	// An operator of an earlier version sends no declarations.
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	invalid("before the declaration")
	m.sendDeclarations(t, "r2", map[string][]v1alpha1.EngineCredential{"payments": {declared("deploy-key")}})
	wantDeclared(t, m.read(t, byID("deploy-key", nil)))
	changed := declared("deploy-key")
	changed.From.Fields = map[string]string{"username": "password", "password": "password"}
	m.sendDeclarations(t, "r3", map[string][]v1alpha1.EngineCredential{"payments": {changed}})
	// Two fields of the credential can name one field of the secret.
	if got := m.read(t, byID("deploy-key", nil)); got.Reason != "" || len(got.Values) != 2 || got.Values[0].Value != got.Values[1].Value {
		t.Errorf("reason %q and %d values after the change", got.Reason, len(got.Values))
	}
	m.sendDeclarations(t, "r4", nil)
	invalid("after the removal")

	// A cluster with no engine keeps the list, and each read is refused.
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: &mitev1.SecretsState{
		Revision: "r5", Tenants: []*mitev1.TenantSecrets{{Tenant: "payments", CredentialsJson: `[{"id": "deploy-key"}]`}}}}}
	m.waitMode(t, secretsOn, "r5")
	invalid("with no engine")
	if waits, _ := m.loadDeferState(); !waits {
		t.Error("the held desired state does not wait any more")
	}
}

// TestProjectReadsComeFromMemory pins the life of a kept answer with a clock of the
// test. Only the lookup of a scan is kept, and a new revision or a turn-off ends it.
func TestProjectReadsComeFromMemory(t *testing.T) {
	var offset atomic.Int64
	start := time.Now()
	m := newSecretsMite(t, func(a *Agent) {
		a.secretsNow = func() time.Time { return start.Add(time.Duration(offset.Load())) }
	})
	m.allowEachPurpose()
	list := map[string][]v1alpha1.EngineCredential{"payments": {declared("git", "git.example.org")}}
	m.sendDeclarations(t, "r1", list)
	project := byID("git", func(b *secretsReadBody) { b.Lookup, b.RunID, b.Host = lookupProject, "", "git.example.org" })
	expect := func(what string, change func(*secretsReadBody), want int) {
		t.Helper()
		_, before, _ := m.engine.Calls()
		wantDeclared(t, m.read(t, change))
		if _, after, _ := m.engine.Calls(); after-before != want {
			t.Errorf("%s: %d reads of the engine, want %d", what, after-before, want)
		}
	}
	expect("the first lookup", project, 1)
	offset.Store(int64(59 * time.Second))
	expect("a lookup after 59 seconds", project, 0)
	expect("another project", func(b *secretsReadBody) { project(b); b.ItemPath = "payments/other" }, 1)
	if got := m.read(t, func(b *secretsReadBody) { project(b); b.Host = "evil.example.org" }); got.Reason != string(secrets.ReasonHostRefused) {
		t.Errorf("reason %q for a kept answer and another host", got.Reason)
	}
	offset.Store(int64(61 * time.Second))
	expect("a lookup after 61 seconds", project, 1)
	last := m.currentSecrets()
	m.sendDeclarations(t, "r2", list)
	expect("a lookup after a new revision", project, 1)
	for range 2 {
		expect("a lookup of a run", byID("git", nil), 1)
	}

	// The state that a new revision replaced holds no value.
	_, before, _ := m.engine.Calls()
	by := secrets.Subject{ItemPath: "payments/deploy", Job: "deploy", Script: "repository", Purpose: "project"}
	refs := []secrets.Ref{{Engine: "main", Role: "deploy", Path: testSecretPath, Fields: []string{"password", "user"}}}
	if _, err := last.cache.Read(t.Context(), by, refs); err != nil {
		t.Fatal(err)
	}
	if _, after, _ := m.engine.Calls(); after != before+1 {
		t.Error("a replaced state still holds a value")
	}
}

// TestDeclaredEncoding pins that Base64 describes the main field alone, and that a
// wrong text gives a reason with no part of the value.
func TestDeclaredEncoding(t *testing.T) {
	m := newSecretsMite(t, nil)
	plain := "\x00\x01binary"
	m.engine.Write(testSecretPath, map[string]any{"store": base64.StdEncoding.EncodeToString([]byte(plain)), "phrase": "cGhyYXNl", "bad": "%" + testSecretValue})
	c := declared("cert")
	c.Kind, c.Encoding = v1alpha1.EngineCredentialCertificate, v1alpha1.EngineCredentialEncodingBase64
	c.From.Fields = map[string]string{"keystore": "store", "password": "phrase"}
	bad := *c.DeepCopy()
	bad.ID, bad.From.Fields["keystore"] = "bad", "bad"
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {c, bad}})
	got := m.read(t, byID("cert", nil))
	want := []secretsReadValue{
		{Field: "keystore", Value: base64.StdEncoding.EncodeToString([]byte(plain))},
		{Field: "password", Value: base64.StdEncoding.EncodeToString([]byte("cGhyYXNl"))},
	}
	if got.Reason != "" || !reflect.DeepEqual(got.Values, want) {
		t.Errorf("reason %q and %d values, want a decoded keystore and a password as it is", got.Reason, len(got.Values))
	}
	refused := m.read(t, byID("bad", nil))
	if refused.Reason != string(secrets.ReasonInvalidReference) || refused.Retry || len(refused.Values) != 0 ||
		refused.Text != "The credential bad has the encoding base64, and its field keystore is not Base64 text." {
		t.Errorf("answer with reason %q and text %q", refused.Reason, refused.Text)
	}
	for kind, field := range map[string]string{"usernamePassword": "password", "secretText": "secret", "sshPrivateKey": "privateKey",
		"secretFile": "file", "certificate": "keystore", "githubApp": "privateKey"} {
		if mainField[kind] != field {
			t.Errorf("the main field of %s is %q, want %q", kind, mainField[kind], field)
		}
	}
}

// TestDeclaredReadBody refuses a body that names a credential and a reference. The
// event of a declared read names the id.
func TestDeclaredReadBody(t *testing.T) {
	m := newSecretsMite(t, nil)
	sink := watchSecretEvents(m)
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {declared("deploy-key")}})
	for name, change := range map[string]func(*secretsReadBody){
		"a role":      func(b *secretsReadBody) { b.Role = "deploy" },
		"an engine":   func(b *secretsReadBody) { b.Engine = "main" },
		"a reference": func(b *secretsReadBody) { b.Refs = []secretsReadRef{{Path: "p", Fields: []string{"f"}}} },
	} {
		status, _, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, readBody(byID("deploy-key", change)))
		if err != nil || status != http.StatusBadRequest {
			t.Errorf("a credential and %s: status %d, %v, want 400", name, status, err)
		}
	}
	wantDeclared(t, m.read(t, byID("deploy-key", nil)))
	if got := sink.waitCount(t, 1); got[0].SecretName != "deploy-key" || got[0].Reason != "" {
		t.Errorf("event %+v, want the id of the declaration", got[0])
	}
}

// TestEventNamesOnlyADeclaration reads an id that nobody declares and an id of
// another tenant. The text of a caller can be anything, so no event has it.
func TestEventNamesOnlyADeclaration(t *testing.T) {
	m := newSecretsMite(t, nil)
	sink := watchSecretEvents(m)
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{
		"payments": {declared("git", "git.example.org")}, "billing": {declared("billing-key")}})
	for _, id := range []string{"text-of-a-script", "billing-key"} {
		if got := m.read(t, byID(id, nil)); got.Reason != string(secrets.ReasonInvalidReference) || got.Text == "" {
			t.Errorf("%s: reason %q, want InvalidReference with its text", id, got.Reason)
		}
	}
	m.read(t, byID("git", func(b *secretsReadBody) { b.Host = "evil.example.org" }))
	wantDeclared(t, m.read(t, byID("git", nil)))
	sink.waitCount(t, 2)
	// The mite counts an event before it sends it, so an event of the first two
	// reads would be in the count of the run.
	m.secretEvents.mu.Lock()
	n := m.secretEvents.countOf("run\x00run-1")
	m.secretEvents.mu.Unlock()
	if n != 2 {
		t.Errorf("%d events of the run, want 2", n)
	}
	for _, e := range sink.all() {
		if e.SecretName != "git" {
			t.Errorf("an event has the name %q", e.SecretName)
		}
	}
}

// TestReadAfterSlotWaitUsesNewState changes the state while a read waits for a
// slot. The read then uses the new state.
func TestReadAfterSlotWaitUsesNewState(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *secretsMite)
		reason secrets.Reason
	}{
		"a removed declaration": {func(t *testing.T, m *secretsMite) { m.sendDeclarations(t, "r2", nil) }, secrets.ReasonInvalidReference},
		"a turn-off": {func(t *testing.T, m *secretsMite) {
			m.sendDesired(&mitev1.DesiredStateCommand{Cell: true})
			m.waitMode(t, secretsOff, "")
		}, secrets.ReasonIdentityUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			m := newSecretsMite(t, func(a *Agent) { a.slotWait = secretsTestWait })
			m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {declared("deploy-key")}})
			var release func()
			for range miteTenantReadSlots {
				free, err := m.readSlots.acquire(t.Context(), "payments", false)
				if err != nil {
					t.Fatal(err)
				}
				release = free
			}
			answer := make(chan secretsReadAnswer, 1)
			go func() {
				var out secretsReadAnswer
				_, data, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, readBody(byID("deploy-key", nil)))
				if err == nil {
					err = json.Unmarshal(data, &out)
				}
				if err != nil {
					t.Error(err)
				}
				answer <- out
			}()
			waitFor(t, "the read does not wait for a slot", func() bool { _, waiting := m.readSlots.use("payments"); return waiting == 1 })
			tc.change(t, m)
			release()
			if got := <-answer; got.Reason != string(tc.reason) || len(got.Values) != 0 {
				t.Errorf("reason %q and %d values, want %s", got.Reason, len(got.Values), tc.reason)
			}
			if logins, _, _ := m.engine.Calls(); logins != 0 || len(m.gateway.requests()) != 0 {
				t.Error("the read asks for an identity with the replaced state")
			}
		})
	}
}
