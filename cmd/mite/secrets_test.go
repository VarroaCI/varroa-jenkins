package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// secretsTestWait bounds the wait for an event that must come.
const secretsTestWait = 15 * time.Second

// falseGateway is a command stream. It answers each identity request with the
// function answer. A nil answer sends nothing.
type falseGateway struct {
	*concurrentSendStream
	toMite chan *mitev1.OperatorMessage
	answer func(*mitev1.IdentityRequest) *mitev1.IdentityReply

	mu    sync.Mutex
	asked []*mitev1.IdentityRequest
	// sent holds each message of the mite.
	sent []*mitev1.MiteMessage
}

func (g *falseGateway) requests() []*mitev1.IdentityRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]*mitev1.IdentityRequest(nil), g.asked...)
}

// secretsMite is an agent with a loopback listener, a false gateway, and an
// engine in memory.
type secretsMite struct {
	*Agent
	port    int
	gateway *falseGateway
	engine  *secretstest.Memory
	log     *syncBuffer
}

// syncBuffer is a log of many goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

const (
	testSecretPath  = secretstest.MountV2 + "/app"
	testSecretValue = "value-8c2e61f0"
)

// signFor answers a token that the engine in memory accepts.
func signFor(m *secretstest.Memory, req *mitev1.IdentityRequest) *mitev1.IdentityReply {
	now := time.Now()
	token := m.Sign(secretstest.KeyCurrent, map[string]any{
		"iss": secretstest.Issuer, "aud": secretstest.Audience, "nbf": now.Unix(), "exp": now.Add(identity.Life).Unix(),
		"purpose": req.Purpose, "tenant": "payments",
	})
	return &mitev1.IdentityReply{RequestId: req.RequestId, Token: token.Raw(), ExpiresAtUnix: token.Expires().Unix()}
}

func newSecretsMite(t *testing.T, change func(*Agent)) *secretsMite {
	t.Helper()
	m := &secretsMite{Agent: mustNewAgent(t, Config{}), engine: secretstest.NewMemory(time.Now), log: &syncBuffer{}}
	m.Logger = slog.New(slog.NewJSONHandler(m.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m.miteDir = t.TempDir()
	m.loopbackTokenDir = t.TempDir()
	m.loopbackPort = 0
	m.openEngine = func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return m.engine, nil }
	if change != nil {
		change(m.Agent)
	}
	m.engine.Write(testSecretPath, map[string]any{"password": testSecretValue, "user": "deploy"})
	m.engine.Allow(secretstest.Rule{Role: "deploy", Paths: []string{testSecretPath}, Claims: map[string]string{"purpose": "build"}})

	ctx, cancel := context.WithCancel(context.Background())
	g := &falseGateway{toMite: make(chan *mitev1.OperatorMessage, 64)}
	g.answer = func(req *mitev1.IdentityRequest) *mitev1.IdentityReply { return signFor(m.engine, req) }
	g.concurrentSendStream = &concurrentSendStream{
		sendFn: func(msg *mitev1.MiteMessage) error {
			g.mu.Lock()
			g.sent = append(g.sent, msg)
			g.mu.Unlock()
			req := msg.GetIdentityRequest()
			if req == nil {
				return nil
			}
			g.mu.Lock()
			g.asked = append(g.asked, req)
			answer := g.answer
			g.mu.Unlock()
			if reply := answer(req); reply != nil {
				g.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_IdentityReply{IdentityReply: reply}}
			}
			return nil
		},
		recvFn: func() (*mitev1.OperatorMessage, error) {
			select {
			case msg, ok := <-g.toMite:
				if !ok {
					return nil, io.EOF
				}
				return msg, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	m.gateway = g
	setTestStream(m.Agent, g)
	if err := m.startLoopback(ctx); err != nil {
		t.Fatal(err)
	}
	m.port = tcpPort(t, m.loopbackListener)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.processCommands(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return m
}

func (m *secretsMite) sendState(revision string) {
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{
		SecretsState: &mitev1.SecretsState{Revision: revision, EngineName: "main", EngineJson: `{"openbao":{"address":"https://engine.example.test"}}`}}}
}

func (m *secretsMite) sendDesired(cmd *mitev1.DesiredStateCommand) {
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{DesiredState: cmd}}
}

// waitMode waits until the mite has the mode and the revision.
func (m *secretsMite) waitMode(t *testing.T, mode secretsMode, revision string) {
	t.Helper()
	deadline := time.Now().Add(secretsTestWait)
	for {
		state := m.currentSecrets()
		if state.mode == mode && state.revision == revision {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("mode %v and revision %q, want %v and %q", state.mode, state.revision, mode, revision)
		}
		time.Sleep(time.Millisecond)
	}
}

// call sends one request with the loopback token.
func (m *secretsMite) call(t *testing.T, method, route, token, body string) (int, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", m.port, route), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func readBody(change func(*secretsReadBody)) string {
	body := secretsReadBody{
		ItemPath: "payments/deploy", RunID: "run-1", BuildNumber: 7, Lookup: lookupRun, Job: "deploy", Script: "repository",
		Engine: "main", Role: "deploy", Refs: []secretsReadRef{{Path: testSecretPath, Fields: []string{"user", "password"}}},
	}
	if change != nil {
		change(&body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func (m *secretsMite) read(t *testing.T, change func(*secretsReadBody)) secretsReadAnswer {
	t.Helper()
	status, data, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, readBody(change))
	if err != nil || status != http.StatusOK {
		t.Fatalf("read: status %d, %v", status, err)
	}
	var out secretsReadAnswer
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantValue(t *testing.T, answer secretsReadAnswer) {
	t.Helper()
	if answer.Reason != "" || len(answer.Values) != 2 {
		t.Fatalf("reason %q and %d values, want two values", answer.Reason, len(answer.Values))
	}
	for i, want := range []string{"deploy", testSecretValue} {
		raw, err := base64.StdEncoding.DecodeString(answer.Values[i].Value)
		if err != nil || string(raw) != want || answer.Values[i].Path != testSecretPath {
			t.Errorf("value %d is not the stored one", i)
		}
	}
}

// TestReadBeforeFirstState reads and lists before the first word of the operator.
// No desired state comes at all, as behind a manual gate. The same read works after
// a SecretsState.
func TestReadBeforeFirstState(t *testing.T) {
	m := newSecretsMite(t, nil)
	got := m.read(t, nil)
	if got.Reason != identity.ReasonUnavailable || !got.Retry || len(got.Values) != 0 || got.Text == "" {
		t.Fatalf("answer with reason %q and retry %v, want one that can be repeated", got.Reason, got.Retry)
	}
	if status, _, err := m.call(t, http.MethodGet, "/v1/secrets/declarations", m.loopbackToken, ""); err != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("list: status %d, %v, want 503", status, err)
	}
	if n := len(m.gateway.requests()); n != 0 {
		t.Fatalf("%d identity requests before the first state", n)
	}
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	wantValue(t, m.read(t, nil))
	status, data, err := m.call(t, http.MethodGet, "/v1/secrets/declarations", m.loopbackToken, "")
	if err != nil || status != http.StatusOK || strings.TrimSpace(string(data)) != `{"revision":"r1","tenants":[]}` {
		t.Fatalf("list: status %d, body %s, %v", status, data, err)
	}
}

// TestSecretsRoutesNeedToken pins that a caller with no token gets nothing, in
// each mode, and that the mite asks for no identity.
func TestSecretsRoutesNeedToken(t *testing.T) {
	m := newSecretsMite(t, nil)
	check := func(mode string) {
		t.Helper()
		for _, token := range []string{"", "wrong"} {
			for route, method := range map[string]string{"/v1/secrets/read": http.MethodPost, "/v1/secrets/declarations": http.MethodGet} {
				if status, _, err := m.call(t, method, route, token, readBody(nil)); err != nil || status != http.StatusUnauthorized {
					t.Errorf("%s with the token %q in the mode %s: status %d, %v", route, token, mode, status, err)
				}
			}
		}
	}
	check("unknown")
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	check("on")
	m.sendDesired(&mitev1.DesiredStateCommand{})
	m.waitMode(t, secretsOff, "")
	check("off")
	if n := len(m.gateway.requests()); n != 0 {
		t.Errorf("%d identity requests for callers with no token", n)
	}
}

// TestSecretsRoutesOff pins the answers of the two routes with the feature off,
// and the refusals of a request that is not valid.
func TestSecretsRoutesOff(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendDesired(&mitev1.DesiredStateCommand{Cell: true})
	m.waitMode(t, secretsOff, "")
	for route, method := range map[string]string{"/v1/secrets/read": http.MethodPost, "/v1/secrets/declarations": http.MethodGet} {
		if status, _, err := m.call(t, method, route, m.loopbackToken, readBody(nil)); err != nil || status != http.StatusNotFound {
			t.Errorf("%s: status %d, %v, want 404", route, status, err)
		}
		if status, _, err := m.call(t, http.MethodDelete, route, m.loopbackToken, ""); err != nil || status != http.StatusMethodNotAllowed {
			t.Errorf("%s with DELETE: status %d, %v, want 405", route, status, err)
		}
	}

	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"no JSON":                   {"{", http.StatusBadRequest},
		"no item":                   {readBody(func(b *secretsReadBody) { b.ItemPath = "" }), http.StatusBadRequest},
		"no lookup":                 {readBody(func(b *secretsReadBody) { b.Lookup = "" }), http.StatusBadRequest},
		"no run":                    {readBody(func(b *secretsReadBody) { b.RunID = "" }), http.StatusBadRequest},
		"another lookup":            {readBody(func(b *secretsReadBody) { b.Lookup = "finished" }), http.StatusBadRequest},
		"a finished run as run":     {readBody(func(b *secretsReadBody) { b.Finished = true }), http.StatusBadRequest},
		"a finished run as project": {readBody(func(b *secretsReadBody) { b.Lookup, b.Finished = lookupProject, true }), http.StatusBadRequest},
		"a finished run with no id": {readBody(func(b *secretsReadBody) { b.Lookup, b.Finished, b.RunID = lookupItem, true, "" }), http.StatusBadRequest},
		"no reference":              {readBody(func(b *secretsReadBody) { b.Refs = nil }), http.StatusBadRequest},
		"a large body":              {readBody(func(b *secretsReadBody) { b.Ref = strings.Repeat("x", loopbackMaxBodyBytes) }), http.StatusRequestEntityTooLarge},
		"an other name":             {readBody(func(b *secretsReadBody) { b.Engine = "other" }), http.StatusOK},
	} {
		status, data, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, tc.body)
		if err != nil || status != tc.want {
			t.Errorf("%s: status %d, %v, want %d", name, status, err, tc.want)
		}
		if tc.want == http.StatusOK && !strings.Contains(string(data), string(secrets.ReasonInvalidReference)) {
			t.Errorf("%s: %s, want InvalidReference", name, data)
		}
	}
	if n := len(m.gateway.requests()); n != 0 {
		t.Errorf("%d identity requests, want none", n)
	}
}

// TestSecretsRoutesHaveOwnDeadline gives the listener a short write deadline. A
// slow answer of another route is lost, and a read that started before it and
// ends after it arrives.
func TestSecretsRoutesHaveOwnDeadline(t *testing.T) {
	if loopbackWriteTimeout != 10*time.Second || secretsWriteTimeout != 17*time.Second {
		t.Errorf("deadlines %v and %v, want 10 and 17 seconds", loopbackWriteTimeout, secretsWriteTimeout)
	}
	m := newSecretsMite(t, func(a *Agent) {
		a.loopbackWrite = 100 * time.Millisecond
		a.claimTimeout = 500 * time.Millisecond
	})
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	asked := make(chan *mitev1.IdentityRequest, 1)
	m.gateway.mu.Lock()
	m.gateway.answer = func(req *mitev1.IdentityRequest) *mitev1.IdentityReply {
		asked <- req
		return nil
	}
	m.gateway.mu.Unlock()

	type result struct {
		status int
		data   []byte
		err    error
	}
	read := make(chan result, 1)
	go func() {
		status, data, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, readBody(nil))
		read <- result{status, data, err}
	}()
	var req *mitev1.IdentityRequest
	select {
	case req = <-asked:
	case <-time.After(secretsTestWait):
		t.Fatal("no identity request")
	}
	// The gateway gives no answer to this call, so it ends after the deadline.
	if status, _, err := m.call(t, http.MethodPost, "/v1/claim", m.loopbackToken, claimRequestBody()); err == nil {
		t.Fatalf("a slow answer of another route arrives with the status %d", status)
	}
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_IdentityReply{IdentityReply: signFor(m.engine, req)}}
	got := <-read
	if got.err != nil || got.status != http.StatusOK || !strings.Contains(string(got.data), "values") {
		t.Fatalf("the read: status %d, %v", got.status, got.err)
	}
}

// TestIdentityTokenIsNotLogged captures the log of the mite at the level debug
// during good and refused reads. It holds no token, no value, and no body.
func TestIdentityTokenIsNotLogged(t *testing.T) {
	before := slog.Default()
	m := newSecretsMite(t, nil)
	slog.SetDefault(m.Logger)
	t.Cleanup(func() { slog.SetDefault(before) })
	var tokens []string
	m.gateway.mu.Lock()
	m.gateway.answer = func(req *mitev1.IdentityRequest) *mitev1.IdentityReply {
		reply := signFor(m.engine, req)
		tokens = append(tokens, reply.Token)
		return reply
	}
	m.gateway.mu.Unlock()
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	const marker = "body-marker-51aa"
	wantValue(t, m.read(t, func(b *secretsReadBody) { b.Repository = marker }))
	if got := m.read(t, func(b *secretsReadBody) { b.Repository = marker; b.Lookup = lookupItem }); got.Reason != string(secrets.ReasonLoginRefused) || got.Claim != "purpose" {
		t.Errorf("reason %q and claim %q, want a refused purpose", got.Reason, got.Claim)
	}
	m.engine.SetLocked(true)
	if got := m.read(t, func(b *secretsReadBody) { b.Repository = marker }); got.Reason != string(secrets.ReasonEngineLocked) || !got.Retry {
		t.Errorf("reason %q, want EngineLocked", got.Reason)
	}
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()
	if len(tokens) != 3 {
		t.Fatalf("%d tokens, want 3", len(tokens))
	}
	log := m.log.String()
	if !strings.Contains(log, `"level":"DEBUG"`) {
		t.Fatal("the log has no debug line")
	}
	for what, text := range map[string]string{
		"a token": tokens[0], "another token": tokens[1], "the value": testSecretValue,
		"the Base64 value": base64.StdEncoding.EncodeToString([]byte(testSecretValue)),
		"the body":         marker, "the path": testSecretPath, "the loopback token": m.loopbackToken,
	} {
		if strings.Contains(log, text) {
			t.Errorf("the log holds %s", what)
		}
	}
}

// TestReadThroughStream reads a value of an engine that is not the product of the
// provider block. The request on the stream has each fact of the body and no
// tenant.
func TestReadThroughStream(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	wantValue(t, m.read(t, func(b *secretsReadBody) {
		b.RefType, b.Ref, b.Fork, b.Repository = "branch", "main", "false", "https://git.example.test/app.git"
	}))
	got := m.gateway.requests()
	if len(got) != 1 {
		t.Fatalf("%d identity requests, want 1", len(got))
	}
	want := mitev1.IdentityRequest{RequestId: got[0].RequestId, Purpose: "build", Engine: "main", ItemPath: "payments/deploy", RunId: "run-1",
		Job: "deploy", RefType: "branch", Ref: "main", Fork: "false", Repository: "https://git.example.test/app.git", Script: "repository"}
	if fmt.Sprintf("%+v", *got[0]) != fmt.Sprintf("%+v", want) {
		t.Errorf("request %+v, want %+v", got[0], &want)
	}

	// The purpose follows the lookup. A finished run keeps its id.
	for _, tc := range []struct {
		change  func(*secretsReadBody)
		purpose string
		run     string
	}{
		{func(b *secretsReadBody) { b.Lookup, b.Finished = lookupItem, true }, "job", "run-1"},
		{func(b *secretsReadBody) { b.Lookup, b.RunID = lookupItem, "" }, "job", ""},
		{func(b *secretsReadBody) { b.Lookup, b.RunID = lookupProject, "" }, "project", ""},
	} {
		m.read(t, tc.change)
		got := m.gateway.requests()
		if last := got[len(got)-1]; last.Purpose != tc.purpose || last.RunId != tc.run {
			t.Errorf("purpose %q and run %q, want %q and %q", last.Purpose, last.RunId, tc.purpose, tc.run)
		}
	}
}

// TestReadAsksAgainAfterStreamEnd ends the stream while an identity request waits.
// The read repeats the request one time on the next stream.
func TestReadAsksAgainAfterStreamEnd(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	var asked atomic.Int64
	m.gateway.mu.Lock()
	m.gateway.answer = func(req *mitev1.IdentityRequest) *mitev1.IdentityReply {
		if asked.Add(1) > 1 {
			return signFor(m.engine, req)
		}
		// The end of the stream releases the waiters in processCommands.
		go m.identityWaiters.releaseAll()
		return nil
	}
	m.gateway.mu.Unlock()
	wantValue(t, m.read(t, nil))
	if asked.Load() != 2 {
		t.Errorf("%d identity requests, want 2", asked.Load())
	}

	// With no stream, the read ends with a reason that permits a new try.
	setTestStream(m.Agent, nil)
	if got := m.read(t, nil); got.Reason != identity.ReasonUnavailable || !got.Retry {
		t.Errorf("reason %q with no stream", got.Reason)
	}
}

// TestIdentityWaitEndsDuringStalledSend holds sendMu, as a send that flow control
// stalls does. The request ends with its context, and it sends nothing later.
func TestIdentityWaitEndsDuringStalledSend(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendMu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := streamTokens{m.Agent}.Token(ctx, secrets.Subject{}, "main")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, identity.ErrUnavailable) || errors.Is(err, identity.ErrNoAnswer) {
			t.Errorf("err = %v, want ErrUnavailable alone", err)
		}
	case <-time.After(secretsTestWait):
		t.Fatal("the request waits for sendMu")
	}
	m.sendMu.Unlock()
	if err := m.send(&mitev1.MiteMessage{}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.gateway.requests()); n != 0 {
		t.Errorf("%d requests after the end of the read", n)
	}
	if n := len(m.identityWaiters.waiters); n != 0 {
		t.Errorf("%d waiters stay", n)
	}
}

// TestFullSlotsAnswer takes all slots of a tenant. The next read gets a reason
// that permits a new try, the engine gets no call, and one line in a minute names
// the tenant.
func TestFullSlotsAnswer(t *testing.T) {
	m := newSecretsMite(t, func(a *Agent) { a.slotWait = time.Millisecond })
	homes := []*mitev1.TenantHomes{{Tenant: "payments"}}
	m.tenantHomes.Store(&homes)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	for range miteTenantReadSlots {
		if _, err := m.readSlots.acquire(t.Context(), "payments", false); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if got := m.read(t, nil); got.Reason != identity.ReasonUnavailable || !got.Retry {
			t.Fatalf("reason %q, want IdentityUnavailable", got.Reason)
		}
	}
	if n := strings.Count(m.log.String(), "found no free slot"); n != 1 || !strings.Contains(m.log.String(), `"tenant":"payments"`) {
		t.Errorf("%d lines about full slots, want 1 with the tenant", n)
	}
	m.noteFullSlots("payments", time.Now().Add(2*slotLogEvery))
	if n := strings.Count(m.log.String(), "found no free slot"); n != 2 {
		t.Errorf("%d lines after a minute, want 2", n)
	}
	// The path is a text of the caller. Only the name of a tenant of the cell is in the log.
	const other = "not-a-tenant-51aa"
	m.noteFullSlots(other, time.Now().Add(4*slotLogEvery))
	if strings.Contains(m.log.String(), other) || !strings.Contains(m.log.String(), `"tenant":"unknown"`) {
		t.Error("the log holds a text of the caller")
	}
	if logins, _, _ := m.engine.Calls(); logins != 0 || len(m.gateway.requests()) != 0 {
		t.Error("a read with no slot calls the gateway or the engine")
	}
}

// TestRepeatedFieldsAreRefused asks for the same field many times. The answer would
// need 20 GB, and the read ends with a reason before it copies a value.
func TestRepeatedFieldsAreRefused(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.engine.Write(testSecretPath, map[string]any{"password": strings.Repeat("v", secrets.MaxFieldBytes)})
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	for name, tc := range map[string]struct {
		times int
		want  secrets.Reason
	}{
		"the largest body": {loopbackMaxBodyBytes/len(`"password",`) - 100, secrets.ReasonInvalidReference},
		"five times":       {5, secrets.ReasonTooLarge},
		"four times":       {4, ""},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got := m.read(t, func(b *secretsReadBody) { b.Refs[0].Fields = slices.Repeat([]string{"password"}, tc.times) })
		runtime.ReadMemStats(&after)
		if got.Reason != string(tc.want) || tc.want == "" && len(got.Values) != tc.times {
			t.Errorf("%s: reason %q and %d values, want %q", name, got.Reason, len(got.Values), tc.want)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 64<<20 {
			t.Errorf("%s: the read allocated %d MiB", name, used>>20)
		}
	}
}

// TestSecretsHandlerNeedsNoDeadline calls the handler with a writer that has no
// deadline.
func TestSecretsHandlerNeedsNoDeadline(t *testing.T) {
	agent := mustNewAgent(t, Config{})
	agent.loopbackToken = "tok"
	req := httptest.NewRequest(http.MethodGet, "/v1/secrets/declarations", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	agent.handleSecretsDeclarations(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
}
