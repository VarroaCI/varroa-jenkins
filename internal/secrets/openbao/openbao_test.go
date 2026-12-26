package openbao

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const (
	stubJWT   = "stub-jwt-5b1e"
	stubToken = "stub-engine-token-90ac"
	stubValue = "stub-value-c41d"
)

// stub is a false engine. Each request goes to answers by method and path, and
// then to the good answer.
type stub struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	answers  map[string]http.HandlerFunc
}

func newStub(t *testing.T) *stub {
	t.Helper()
	s := &stub{answers: map[string]http.HandlerFunc{
		"POST /v1/auth/jwt/login":         reply(200, `{"auth":{"client_token":"`+stubToken+`"}}`),
		"GET /v1/kv1/payments/db":         reply(200, `{"lease_id":"","lease_duration":2764800,"data":{"password":"`+stubValue+`"}}`),
		"GET /v1/kv2/data/payments/db":    reply(200, `{"lease_id":"","data":{"data":{"password":"`+stubValue+`"},"metadata":{"version":3}}}`),
		"POST /v1/auth/token/revoke-self": reply(204, ""),
		"GET /v1/sys/health":              reply(200, `{"initialized":true,"sealed":false}`),
	}}
	s.Server = httptest.NewServer(s.handler())
	t.Cleanup(s.Close)
	return s
}

func (s *stub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.Clone(context.Background()))
		answer := s.answers[r.Method+" "+r.URL.Path]
		s.mu.Unlock()
		if answer == nil {
			answer = reply(404, `{"errors":[]}`)
		}
		answer(w, r)
	})
}

func (s *stub) answer(call string, h http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[call] = h
}

func (s *stub) seen() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.requests...)
}

func (s *stub) calls() []string {
	seen := s.seen()
	out := make([]string, 0, len(seen))
	for _, r := range seen {
		out = append(out, r.Method+" "+r.URL.Path)
	}
	return out
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func stubSpec(address string) v1alpha1.OpenBaoSpec {
	return v1alpha1.OpenBaoSpec{Address: address, KVMounts: []v1alpha1.KVMount{{Path: "kv1", Version: 1}, {Path: "kv2", Version: 2}}}
}

func open(t *testing.T, spec v1alpha1.OpenBaoSpec) *Provider {
	t.Helper()
	p, err := New(spec)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func readWith(p secrets.Provider, limits secrets.Limits, path string, fields ...string) ([]secrets.Secret, error) {
	r := secrets.NewReaderWithLimits(map[string]secrets.Provider{"main": p}, secretstest.TokenFunc(
		func(context.Context, secrets.Subject, string) (secrets.Token, error) {
			return identity.NewToken(stubJWT, time.Now().Add(identity.Life)), nil
		}), limits)
	return r.Read(context.Background(), secrets.Subject{Tenant: "payments"},
		[]secrets.Ref{{Engine: "main", Role: "deploy", Path: path, Fields: fields}})
}

func read(p secrets.Provider, path string, fields ...string) ([]secrets.Secret, error) {
	return readWith(p, secrets.DefaultLimits, path, fields...)
}

// wantReason also searches each printed form of the error for a hidden text.
func wantReason(t *testing.T, err error, want secrets.Reason) *secrets.Error {
	t.Helper()
	var e *secrets.Error
	if !errors.As(err, &e) || e.Reason != want {
		t.Fatalf("got %v, want %s", err, want)
	}
	secretstest.FindHidden(t, fmt.Sprintf("%v %+v %#v", err, err, err), []string{stubJWT, stubToken, stubValue})
	return e
}

func TestPathHasNoVersion(t *testing.T) {
	s := newStub(t)
	p := open(t, stubSpec(s.URL))
	for _, path := range []string{"kv1/payments/db", "kv2/payments/db"} {
		out, err := read(p, path, "password")
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got := string(out[0].Fields["password"].Reveal()); got != stubValue {
			t.Errorf("%s: got %q", path, got)
		}
	}
}

func TestLongestMountWins(t *testing.T) {
	s := newStub(t)
	s.answer("GET /v1/apps/pay/data/a b/db", reply(200, `{"data":{"data":{"f":"long"}}}`))
	p := open(t, v1alpha1.OpenBaoSpec{Address: s.URL + "/", KVMounts: []v1alpha1.KVMount{{Path: "apps", Version: 1}, {Path: "apps/pay", Version: 2}}})
	out, err := read(p, "apps/pay/a b/db", "f")
	if err != nil || string(out[0].Fields["f"].Reveal()) != "long" {
		t.Fatalf("%v %v", err, s.calls())
	}
}

func TestPathOutsideMounts(t *testing.T) {
	s := newStub(t)
	empty := stubSpec(s.URL)
	empty.KVMounts = nil
	for name, c := range map[string]struct {
		spec v1alpha1.OpenBaoSpec
		path string
	}{
		"another path":    {stubSpec(s.URL), "sys/seal-status"},
		"a longer name":   {stubSpec(s.URL), "kv1x/payments/db"},
		"the mount alone": {stubSpec(s.URL), "kv1"},
		"no mount":        {empty, "kv1/payments/db"},
	} {
		_, err := read(open(t, c.spec), c.path, "password")
		if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonInvalidReference {
			t.Errorf("%s: %v", name, err)
		}
	}
	if calls := s.calls(); len(calls) != 0 {
		t.Errorf("the engine gets %v", calls)
	}
}

func TestNamespaceHeader(t *testing.T) {
	s := newStub(t)
	spec := stubSpec(s.URL)
	spec.Namespace = "platform"
	p := open(t, spec)
	session, err := p.Login(t.Context(), identity.NewToken(stubJWT, time.Time{}), "deploy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Read(t.Context(), "kv2/payments/db", []string{"password"}); err != nil {
		t.Fatal(err)
	}
	session.Close()
	if err := p.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"POST /v1/auth/jwt/login": "platform", "GET /v1/kv2/data/payments/db": "platform",
		"POST /v1/auth/token/revoke-self": "platform", "GET /v1/sys/health": "",
	}
	seen := s.seen()
	if len(seen) != len(want) {
		t.Errorf("got %v", s.calls())
	}
	for _, r := range seen {
		call := r.Method + " " + r.URL.Path
		if got := r.Header.Get("X-Vault-Namespace"); got != want[call] {
			t.Errorf("%s carries the namespace %q", call, got)
		}
		if call == "GET /v1/sys/health" && (r.Header.Get(tokenHeader) != "" || r.URL.RawQuery != "standbyok=true&perfstandbyok=true") {
			t.Errorf("the health check has the query %q, or a token", r.URL.RawQuery)
		}
	}
}

func TestRedirectGetsNoIdentity(t *testing.T) {
	other := newStub(t)
	s := newStub(t)
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}
	s.answer("POST /v1/auth/jwt/login", redirect)
	_, err := read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password")
	wantReason(t, err, secrets.ReasonEngineUnreachable)
	s.answer("POST /v1/auth/jwt/login", reply(200, `{"auth":{"client_token":"`+stubToken+`"}}`))
	s.answer("GET /v1/kv2/data/payments/db", redirect)
	_, err = read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password")
	wantReason(t, err, secrets.ReasonEngineUnreachable)
	if calls := other.calls(); len(calls) != 0 {
		t.Errorf("the other host gets %v", calls)
	}
}

// TestNetworkFaults holds the case C10.
func TestNetworkFaults(t *testing.T) {
	t.Run("closed port", func(t *testing.T) {
		s := newStub(t)
		s.Close()
		p := open(t, stubSpec(s.URL))
		_, err := p.Login(t.Context(), identity.NewToken(stubJWT, time.Time{}), "deploy")
		wantReason(t, err, secrets.ReasonEngineUnreachable)
		if !errors.Is(err, secrets.ErrNoAnswer) {
			t.Error("a closed port permits no second try")
		}
		wantCheck(t, p, secrets.ReasonEngineUnreachable, false, "The connection failed.")
	})
	t.Run("silent server", func(t *testing.T) {
		s := newStub(t)
		stop := make(chan struct{})
		s.answer("POST /v1/auth/jwt/login", func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		})
		t.Cleanup(func() { close(stop) })
		limits := secrets.DefaultLimits
		limits.EngineCall = 50 * time.Millisecond
		_, err := readWith(open(t, stubSpec(s.URL)), limits, "kv2/payments/db", "password")
		wantReason(t, err, secrets.ReasonEngineUnreachable)
		if calls := s.calls(); len(calls) != 1 {
			t.Errorf("the engine gets %v", calls)
		}
	})
	t.Run("wrong CA", func(t *testing.T) {
		s := &stub{answers: map[string]http.HandlerFunc{"GET /v1/sys/health": reply(200, `{"initialized":true,"sealed":false}`)}}
		s.Server = httptest.NewTLSServer(s.handler())
		t.Cleanup(s.Close)
		_, err := read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password")
		wantReason(t, err, secrets.ReasonEngineUnreachable)
		wantCheck(t, open(t, stubSpec(s.URL)), secrets.ReasonEngineUnreachable, true, "No trusted authority signs the certificate of the engine.")
		if calls := s.calls(); len(calls) != 0 {
			t.Errorf("an engine with a wrong certificate gets %v", calls)
		}
		spec := stubSpec(s.URL)
		spec.CABundle = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
		if err := open(t, spec).Check(t.Context()); err != nil {
			t.Errorf("with the CA: %v", err)
		}
		spec.Address = strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
		wantCheck(t, open(t, spec), secrets.ReasonEngineUnreachable, true, "The certificate of the engine is not for the host of the address.")
	})
	t.Run("no TLS at the port", func(t *testing.T) {
		s := newStub(t)
		wantCheck(t, open(t, stubSpec(strings.Replace(s.URL, "http://", "https://", 1))),
			secrets.ReasonEngineUnreachable, true, "The port of the address does not use TLS.")
	})
	t.Run("no proxy", func(t *testing.T) {
		s, proxy := newStub(t), newStub(t)
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			t.Setenv(name, proxy.URL)
		}
		// net/http never uses a proxy for a loopback host, so the test dials the
		// stub under another name.
		p := open(t, stubSpec("http://engine.example.test"))
		var dialed []string
		p.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
		}
		if err := p.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(dialed) != 1 || dialed[0] != "engine.example.test:80" || len(proxy.calls()) != 0 {
			t.Errorf("the client dials %v", dialed)
		}
	})
}

// lockedBuffer is a log output that two goroutines can use.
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

// TestExtraBytesReachNoLog sends a part of an answer after its Content-Length.
// net/http logs such bytes when it keeps the connection.
func TestExtraBytesReachNoLog(t *testing.T) {
	s := newStub(t)
	closed := make(chan struct{})
	s.answer("GET /v1/kv2/data/payments/db", func(w http.ResponseWriter, _ *http.Request) {
		defer close(closed)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		body := `{"data":{"data":{"password":"` + stubValue + `"}}}`
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s%s", len(body), body, stubValue)
		// The client logs before it closes the connection, so the log is complete
		// when this read ends.
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("the client keeps the connection: %v", err)
		}
	})
	var logged lockedBuffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)
	if _, err := read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password"); err != nil {
		t.Fatal(err)
	}
	<-closed
	if out := logged.String(); out != "" {
		t.Errorf("the client writes to the log: %s", out)
	}
}

func wantCheck(t *testing.T, p *Provider, reason secrets.Reason, tls bool, cause string) {
	t.Helper()
	var e *secrets.CheckError
	if err := p.Check(t.Context()); !errors.As(err, &e) || e.Err.Reason != reason || e.TLS != tls || e.Cause != cause {
		t.Errorf("the check gives %v, want %s and %q", err, reason, cause)
	}
}

func TestCheckStates(t *testing.T) {
	const notEngine = "The answer of the address is not the answer of an engine."
	s := newStub(t)
	p := open(t, stubSpec(s.URL))
	for _, c := range []struct {
		status int
		body   string
		reason secrets.Reason
		cause  string
	}{
		{503, `{"initialized":true,"sealed":true}`, secrets.ReasonEngineLocked, "The health check says that the engine is sealed."},
		{501, `{"initialized":false,"sealed":true}`, secrets.ReasonEngineUnreachable, "The engine is not initialized."},
		{200, `<html>`, secrets.ReasonEngineUnreachable, notEngine},
		{200, `{"initialized":false,"sealed":false}`, secrets.ReasonEngineUnreachable, "The engine is not initialized."},
		{200, `{"sealed":false}`, secrets.ReasonEngineUnreachable, notEngine},
		{200, `{"initialized":true}`, secrets.ReasonEngineUnreachable, notEngine},
		// The decoder keeps sealed and then fails at initialized.
		{200, `{"sealed":false,"initialized":"yes"}`, secrets.ReasonEngineUnreachable, notEngine},
		{200, `{"initialized":true,"sealed":false}<html>`, secrets.ReasonEngineUnreachable, notEngine},
		// The part up to the limit is a good answer.
		{200, `{"initialized":true,"sealed":false}` + strings.Repeat(" ", secrets.MaxEngineBody), secrets.ReasonEngineUnreachable, notEngine},
		{503, `{"sealed":true,"initialized":"yes"}`, secrets.ReasonEngineUnreachable, "The health check answers with the status 503."},
		{503, ``, secrets.ReasonEngineUnreachable, "The health check answers with the status 503."},
		{302, ``, secrets.ReasonEngineUnreachable, "The health check answers with the status 302."},
	} {
		s.answer("GET /v1/sys/health", reply(c.status, c.body))
		wantCheck(t, p, c.reason, false, c.cause)
	}
}

func TestUnknownTextKeepsReason(t *testing.T) {
	s := newStub(t)
	p := open(t, stubSpec(s.URL))
	for _, c := range []struct {
		name   string
		status int
		text   string
		claim  string
	}{
		{"known claim", 400, `error validating claims: claim "fork" does not match any associated bound claim values`, "fork"},
		{"unknown text", 400, "zzz unknown-text-of-the-engine zzz", ""},
		{"unknown claim", 400, `claim "favourite_colour" does not match`, ""},
		{"missing mount", 403, `claim "fork" does not match`, ""},
		{"missing path", 404, "", ""},
	} {
		body, err := json.Marshal(map[string][]string{"errors": {c.text}})
		if err != nil {
			t.Fatal(err)
		}
		s.answer("POST /v1/auth/jwt/login", reply(c.status, string(body)))
		_, err = read(p, "kv2/payments/db", "password")
		e := wantReason(t, err, secrets.ReasonLoginRefused)
		if e.Claim != c.claim {
			t.Errorf("%s: the claim is %q", c.name, e.Claim)
		}
		if c.claim == "" && !strings.HasSuffix(e.Text(), "The audit log of the engine gives the cause.") {
			t.Errorf("%s: %s", c.name, e.Text())
		}
		printed := fmt.Sprintf("%v %+v %#v", err, err, err)
		if strings.Contains(printed, "favourite_colour") || strings.Contains(printed, "unknown-text") {
			t.Errorf("%s: the error shows a text of the engine", c.name)
		}
	}
}

func TestTooManyRequestsHasRetry(t *testing.T) {
	for _, call := range []string{"POST /v1/auth/jwt/login", "GET /v1/kv2/data/payments/db"} {
		for _, status := range []int{429, 500, 502, 503} {
			s := newStub(t)
			s.answer(call, reply(status, `{"errors":["busy"]}`))
			_, err := read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password")
			if e := wantReason(t, err, secrets.ReasonEngineUnreachable); !e.Retry {
				t.Errorf("%s with %d has no Retry", call, status)
			}
			n := 0
			for _, c := range s.calls() {
				if c == call {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%s with %d: the engine gets it %d times", call, status, n)
			}
		}
	}
}

func TestLeaseIsRefused(t *testing.T) {
	s := newStub(t)
	s.answer("GET /v1/kv1/payments/db", reply(200, `{"lease_id":"database/creds/x/1","data":{"password":"`+stubValue+`"}}`))
	out, err := read(open(t, stubSpec(s.URL)), "kv1/payments/db", "password")
	wantReason(t, err, secrets.ReasonLeaseUnsupported)
	if out != nil {
		t.Error("the read gives a value")
	}
}

func TestReadAnswers(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		reason     secrets.Reason
	}{
		{"other 4xx", `{"errors":["` + stubValue + `"]}`, 400, secrets.ReasonReadRefused},
		{"not found", ``, 404, secrets.ReasonNotFound},
		{"null data", `{"data":{"data":null}}`, 200, secrets.ReasonNotFound},
		{"null field", `{"data":{"data":{"password":null}}}`, 200, secrets.ReasonFieldMissing},
		{"no JSON", stubValue, 200, secrets.ReasonEngineUnreachable},
		{"large body", `{"data":{"data":{"password":"x","y":"` + strings.Repeat("y", secrets.MaxEngineBody) + `"}}}`, 200, secrets.ReasonTooLarge},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStub(t)
			s.answer("GET /v1/kv2/data/payments/db", reply(c.status, c.body))
			_, err := read(open(t, stubSpec(s.URL)), "kv2/payments/db", "password")
			wantReason(t, err, c.reason)
		})
	}
}

func TestUnusableAddress(t *testing.T) {
	for address, cause := range map[string]string{
		"https://[:]":                       "host",
		"https://bao.example.org:99999":     "99999",
		"https://bao.example.org:0":         "port 0",
		"https://a..b":                      "host",
		"https://u:p@bao.example.org":       "user part",
		"https://bao.example.org/v1":        "after the port",
		"https://bao.example.org?x=1":       "after the port",
		"ftp://bao.example.org":             "scheme",
		"https://bao.example.org\nx":        "not a URL",
		"http://a.b.svc@evil.example.org/x": "user part",
	} {
		_, err := New(stubSpec(address))
		if err == nil || !strings.Contains(err.Error(), cause) {
			t.Errorf("%q: %v", address, err)
		}
	}
	for name, change := range map[string]func(*v1alpha1.OpenBaoSpec){
		"caBundle":  func(s *v1alpha1.OpenBaoSpec) { s.CABundle = "no certificate" },
		"version 3": func(s *v1alpha1.OpenBaoSpec) { s.KVMounts[0].Version = 3 },
		"no path":   func(s *v1alpha1.OpenBaoSpec) { s.KVMounts[0].Path = "/" },
	} {
		spec := stubSpec("https://bao.example.org")
		change(&spec)
		if _, err := New(spec); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, address := range []string{"https://[2001:db8::1]:8200", "http://openbao.vault.svc.cluster.local:8200/", "https://192.0.2.4"} {
		if _, err := New(stubSpec(address)); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// TestCertificatesOnly puts a block with a private key into the bundle, and a block
// that is cut. New refuses both, and the error holds no byte of the block.
func TestCertificatesOnly(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	good := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	const hidden = "hidden-bytes-of-a-key-7c1e"
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte(hidden)}))
	got, err := Certificates("# a comment " + hidden + "\n" + good)
	if err != nil || got != good {
		t.Errorf("a comment stays, or the certificate changes: %v", err)
	}
	for name, tc := range map[string]struct{ bundle, cause string }{
		"a key after the certificate":  {good + key, "PEM block PRIVATE KEY"},
		"a key before the certificate": {key + good, "PEM block PRIVATE KEY"},
		"a type with other text":       {good + strings.ReplaceAll(key, "PRIVATE KEY", hidden), "of an unknown type"},
		"a key that is cut":            {good + key[:len(key)-8], "not complete"},
		"no certificate":               {"-", "no PEM certificate"},
		"bytes that are none":          {strings.ReplaceAll(key, "PRIVATE KEY", "CERTIFICATE"), "no PEM certificate"},
	} {
		spec := stubSpec("https://bao.example.org")
		spec.CABundle = tc.bundle
		_, err := New(spec)
		if err == nil || !strings.Contains(err.Error(), "caBundle") || !strings.Contains(err.Error(), tc.cause) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), hidden) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte(hidden))) {
			t.Errorf("%s: the error holds a part of the block", name)
		}
	}
}

// TestNoValueInStubOutput holds the case C14 for a session and a provider.
func TestNoValueInStubOutput(t *testing.T) {
	p := open(t, stubSpec(newStub(t).URL))
	token := identity.NewToken(stubJWT, time.Time{})
	session, err := p.Login(t.Context(), token, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := session.Read(t.Context(), "kv2/payments/db", []string{"password"})
	if err != nil {
		t.Fatal(err)
	}
	var printed strings.Builder
	for _, v := range []any{p, session, secret, token} {
		fmt.Fprintf(&printed, "%v %+v %#v %s %q %x\n", v, v, v, v, v, v)
	}
	secretstest.FindHidden(t, printed.String(), []string{stubJWT, stubToken, stubValue})
}

// TestDeclaredPathSyntax compares the rule of the Tenant schema with validPath, for
// each text of at most five of these characters. The schema does not know the
// mounts, so a read can still refuse a path that a person can save.
func TestDeclaredPathSyntax(t *testing.T) {
	raw, err := os.ReadFile("../../../charts/varroa/crds/varroa.dev_tenants.yaml")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`rule: self\.matches\(r'(.+)'\)\n`).FindAllSubmatch(raw, -1)
	if len(found) != 1 {
		t.Fatalf("%d rules with a pattern in the Tenant schema, want the one of the path", len(found))
	}
	// The schema and Go use the same syntax of a pattern.
	rule := regexp.MustCompile(string(found[0][1]))
	chars := []string{"a", ".", "/", "?", "#", "%", "\n", "\u0085", "é", " "}
	texts := []string{""}
	for range 5 {
		next := make([]string, 0, len(chars)*len(texts))
		for _, text := range texts {
			for _, c := range chars {
				path := text + c
				if got, want := rule.MatchString(path), validPath(path); got != want {
					t.Fatalf("the path %q: the schema says %v, and the provider says %v", path, got, want)
				}
				next = append(next, path)
			}
		}
		texts = next
	}
}
