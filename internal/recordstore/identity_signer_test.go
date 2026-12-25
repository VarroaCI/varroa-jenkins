package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// identityNow is the clock of the signer tests.
var identityNow = time.Unix(1893456000, 0)

// countedFacts is a fact source with one answer. block holds each call.
type countedFacts struct {
	mu    sync.Mutex
	calls int
	err   error
	block chan struct{}
}

func (c *countedFacts) Facts(_ context.Context, cluster, _ string, req identity.Request) (identity.Facts, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	if c.block != nil {
		<-c.block
	}
	return identity.Facts{Cluster: cluster, Subject: req.Subject, UpstreamTenant: req.Subject.Tenant}, c.err
}

func (c *countedFacts) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func testSigner(t *testing.T, facts IdentityFactSource, log *bytes.Buffer) *IdentitySigner {
	t.Helper()
	files, err := identity.MintKeys(identityNow)
	if err != nil {
		t.Fatal(err)
	}
	return &IdentitySigner{
		Facts: facts, Keys: secretstest.KeySet(t, files), Issuer: secretstest.Issuer, Audience: secretstest.Audience,
		Logger: slog.New(slog.NewTextHandler(log, nil)), Now: func() time.Time { return identityNow },
	}
}

func askSigner(t *testing.T, s *IdentitySigner, kind string, request any) identity.Reply {
	t.Helper()
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	out := s.Answer(bus.LedgerIdentitySubject(testCluster, kind), data, identityNow)
	reply, err := identity.DecodeReply(out)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// openToken checks the signature with the current public key and returns the
// claims.
func openToken(t *testing.T, s *IdentitySigner, token identity.Token) map[string]any {
	t.Helper()
	signed, err := jose.ParseSigned(token.Raw(), []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		t.Fatal("the reply holds no signed token")
	}
	var set jose.JSONWebKeySet
	raw, err := identity.JWKS(s.Keys.PublicKeys())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	keys := set.Key(signed.Signatures[0].Header.KeyID)
	if len(keys) != 1 {
		t.Fatalf("%d keys with the id of the token", len(keys))
	}
	body, err := signed.Verify(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestPurposeOfSubject(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	// The reader refuses a wrong purpose before its first query, so it needs no
	// database.
	s := testSigner(t, NewIdentityFactReader(nil), &log)
	purposes := []identity.Purpose{
		identity.PurposeBuild, identity.PurposeReplay, identity.PurposeJob, identity.PurposeProject,
		identity.PurposeForge, identity.PurposeAgentTask, identity.PurposeAssistant, "", "admin",
	}
	for kind, own := range identityPurposes {
		for _, p := range purposes {
			req := identity.Request{Subject: identity.Subject{Purpose: p, Tenant: testTenant, Task: "fix", Fork: "false", ModelProvider: "local"}}
			reply := askSigner(t, s, kind, req)
			if !slices.Contains(own, p) || kind == bus.IdentityKindCell {
				// The cell request has no item, so its own purposes fail too.
				if reply.Reason != identity.ReasonRefused || reply.Token.Raw() != "" {
					t.Errorf("%s asks for %q: reason %q", kind, p, reply.Reason)
				}
				continue
			}
			if claims := openToken(t, s, reply.Token); claims["purpose"] != string(p) || claims["cluster"] != testCluster {
				t.Errorf("%s asks for %q: claims %v", kind, p, claims)
			}
		}
		reply := askSigner(t, s, kind, identity.Request{PublicKeys: true})
		if got := len(reply.Keys) > 0; got != (kind == bus.IdentityKindOperator) {
			t.Errorf("%s gets the public keys: %v", kind, got)
		}
	}
	for _, subject := range []string{"varroa.ledger.identity.core.admin", "varroa.ledger.claim"} {
		if s.Answer(subject, []byte(`{}`), identityNow) != nil {
			t.Errorf("the signer answers on %s", subject)
		}
	}
}

func TestAudienceIsOwn(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	s := testSigner(t, &countedFacts{}, &log)
	reply := askSigner(t, s, bus.IdentityKindOperator, map[string]any{
		"subject":  map[string]any{"purpose": "forge", "tenant": testTenant, "aud": "other", "audience": "other", "issuer": "https://other.example.test"},
		"audience": "other", "aud": "other", "issuer": "https://other.example.test", "cluster": "member-b",
	})
	claims := openToken(t, s, reply.Token)
	now := float64(identityNow.Unix())
	for name, want := range map[string]any{
		"iss": secretstest.Issuer, "aud": secretstest.Audience, "cluster": testCluster, "iat": now, "nbf": now, "exp": now + 300,
	} {
		if claims[name] != want {
			t.Errorf("%s is %v, want %v", name, claims[name], want)
		}
	}
	if !reply.Token.Expires().Equal(identityNow.Add(identity.Life)) {
		t.Errorf("the reply ends at %v", reply.Token.Expires())
	}
	again := openToken(t, s, askSigner(t, s, bus.IdentityKindOperator, identity.Request{Subject: identity.Subject{Purpose: identity.PurposeForge, Tenant: testTenant}}).Token)
	if id, _ := claims["jti"].(string); len(id) != 36 || id == again["jti"] {
		t.Errorf("jti %v is not new for each identity", claims["jti"])
	}
}

func TestIdentityDropsOldRequest(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	facts := &countedFacts{block: make(chan struct{})}
	s := testSigner(t, facts, &log)
	mp, reader := newTestMeterProvider(t)
	metrics, err := NewIdentityMetrics(mp.Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	s.Metrics = metrics

	// 16 requests hold each slot. The clock of the signer then moves by 4
	// seconds. The next request is too old when it gets a slot, and the time of
	// the 16 ended during their ledger check.
	var mu sync.Mutex
	offset := time.Duration(0)
	s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return time.Now().Add(offset) }
	conn := newTestActionConn(t)
	r, err := RegisterIdentityResponders(conn, s)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Unsubscribe() }()
	data, err := json.Marshal(identity.Request{Subject: identity.Subject{Purpose: identity.PurposeForge, Tenant: testTenant}})
	if err != nil {
		t.Fatal(err)
	}
	subject := bus.LedgerIdentitySubject(testCluster, bus.IdentityKindCell)
	const inbox = "_INBOX_gateway.test"
	answers, err := conn.NATSConn().SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	send := func() {
		if err := conn.NATSConn().PublishRequest(subject, inbox, data); err != nil {
			t.Fatal(err)
		}
	}
	for range 16 {
		send()
	}
	bustest.Eventually(t, "the 16 slots are not in use", func() bool { return facts.count() == 16 })
	send()
	if err := conn.NATSConn().FlushTimeout(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	offset = 4 * time.Second
	mu.Unlock()
	close(facts.block)
	bustest.Eventually(t, "an old request is not counted", func() bool {
		return sumCounterByAttr(t, reader, "recorder_identity_requests_total", "result", identityResultExpired) == 17
	})
	if n := sumCounterByAttr(t, reader, "recorder_identity_requests_total", "result", identityResultSigned); n != 0 {
		t.Errorf("%d tokens for requests that nobody waits for", n)
	}
	if err := conn.NATSConn().FlushTimeout(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if n, _, err := answers.Pending(); err != nil || n != 0 {
		t.Errorf("%d answers for old requests, %v", n, err)
	}
	if facts.count() != 16 {
		t.Errorf("%d ledger checks, want 16", facts.count())
	}

	// The limit itself, with no bus.
	fresh := &countedFacts{}
	s = testSigner(t, fresh, &log)
	if s.Answer(subject, data, identityNow.Add(-identity.RequestTimeout-time.Millisecond)) != nil || fresh.count() != 0 {
		t.Error("the signer works for a request that is too old")
	}
	if s.Answer(subject, data, identityNow.Add(-identity.RequestTimeout/2)) == nil || fresh.count() != 1 {
		t.Error("the signer drops a request inside its time")
	}
}

func TestAnswerIsNotLogged(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	facts := &countedFacts{}
	s := testSigner(t, facts, &log)
	mp, reader := newTestMeterProvider(t)
	metrics, err := NewIdentityMetrics(mp.Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	s.Metrics = metrics
	req := identityRequest(identityBranch, "main", [16]byte{1})

	token := askSigner(t, s, bus.IdentityKindCell, req).Token.Raw()
	if token == "" || log.Len() != 0 {
		t.Fatalf("the token is empty, or the log of a good request is %q", log.String())
	}
	facts.err = identityRefusal("the test refuses")
	if reply := askSigner(t, s, bus.IdentityKindCell, req); reply.Reason != identity.ReasonRefused {
		t.Errorf("reason %q", reply.Reason)
	}
	for _, want := range []string{"the test refuses", "cell=cell-a", "item_path=" + identityBranch, "level=WARN"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log of a refusal holds no %q: %s", want, log.String())
		}
	}
	facts.err = errors.New("the store is away")
	if reply := askSigner(t, s, bus.IdentityKindCell, req); reply.Reason != identity.ReasonUnavailable {
		t.Errorf("reason %q", reply.Reason)
	}
	bad := req
	bad.Cell = "cell\nforged"
	facts.err = nil
	bad.Subject.Purpose = "x"
	askSigner(t, s, bus.IdentityKindCell, bad)
	s.Answer(bus.LedgerIdentitySubject(testCluster, bus.IdentityKindCell), []byte("not JSON"), identityNow)

	var data metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}
	labels, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	// Each part of the token alone would also be a leak.
	for _, part := range append(strings.Split(token, "."), "forged") {
		if strings.Contains(log.String(), part) || bytes.Contains(labels, []byte(part)) {
			t.Error("the log or a metric holds a part of the token or of a bad text")
		}
	}
	for result, want := range map[string]int64{identityResultSigned: 1, identityResultRefused: 3, identityResultUnavailable: 1} {
		if got := sumCounterByAttr(t, reader, "recorder_identity_requests_total", "result", result); got != want {
			t.Errorf("%d requests with the result %s, want %d", got, result, want)
		}
	}
}

func TestSignerWithNoKey(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	facts := &countedFacts{}
	s := testSigner(t, facts, &log)
	keys, err := identity.LoadKeySet(t.TempDir())
	if err == nil {
		t.Fatal("an empty directory has keys")
	}
	s.Keys = keys
	for _, req := range []identity.Request{{PublicKeys: true}, {Subject: identity.Subject{Purpose: identity.PurposeForge, Tenant: testTenant}}} {
		if reply := askSigner(t, s, bus.IdentityKindOperator, req); reply.Reason != identity.ReasonUnavailable {
			t.Errorf("reason %q", reply.Reason)
		}
	}
	if facts.count() != 0 {
		t.Error("the signer reads the ledger with no key")
	}
}

// TestLiveHeaderEqualsIdentity compares the text that the live check looks for with
// the first part of a real identity. With a wrong text, the search of the live check
// finds nothing, and the check passes.
func TestLiveHeaderEqualsIdentity(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	s := testSigner(t, &countedFacts{}, &log)
	reply := askSigner(t, s, bus.IdentityKindOperator, identity.Request{Subject: identity.Subject{Purpose: identity.PurposeForge, Tenant: testTenant}})
	want, _, ok := strings.Cut(reply.Token.Raw(), ".")
	if !ok {
		t.Fatal("the reply holds no signed token")
	}
	out, err := exec.Command("bash", "../../hack/secrets-engine-live.sh", "header", s.Keys.PublicKeys()[0].KID).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("header prints %s, want %s", got, want)
	}
}
