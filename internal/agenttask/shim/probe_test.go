package shim

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// probeLines runs a probe and returns the lines of its checks.
func probeLines(t *testing.T, s *server, cfg Config, argv []string) (int, []string) {
	t.Helper()
	s.answer = func(route string, _ int) int {
		if strings.HasSuffix(route, "/mcp") {
			return http.StatusForbidden
		}
		return 0
	}
	code := Run(context.Background(), cfg, argv)
	var lines []string
	for _, c := range s.chunks {
		if strings.HasPrefix(c.Text, ProbePrefix) {
			lines = append(lines, strings.TrimSpace(strings.TrimPrefix(c.Text, ProbePrefix)))
		}
	}
	return code, lines
}

func writeBundle(t *testing.T, cfg Config, s *httptest.Server) {
	t.Helper()
	raw := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(cfg.TrustBundle, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProbe(t *testing.T) {
	host := httptest.NewTLSServer(http.NotFoundHandler())
	defer host.Close()
	s := newServer(t, `{"probe":true}`)
	cfg := s.config(t)
	writeBundle(t, cfg, host)
	code, lines := probeLines(t, s, cfg, helper(t, "task"))
	if want := []string{"trust-bundle: ok", "mcp: ok", "out-dir: ok", "in-dir: ok"}; code != 0 || !slices.Equal(lines, want) {
		t.Errorf("exit code = %d, checks = %v, want %v", code, lines, want)
	}
	if got := s.text("stdout"); !strings.HasSuffix(got, `{"probe":true}`+"\n") {
		t.Errorf("the command did not run after the checks: %q", got)
	}
}

func TestProbeNamesEachFailure(t *testing.T) {
	s := newServer(t, `{"probe":true}`)
	cfg := s.config(t)
	if err := os.Remove(cfg.OutDir); err != nil {
		t.Fatal(err)
	}
	if _, lines := probeLines(t, s, cfg, helper(t, "exit", "0")); !slices.Equal(lines, []string{"trust-bundle: failed", "mcp: ok", "out-dir: failed", "in-dir: ok"}) {
		t.Errorf("checks = %v", lines)
	}
	cfg.APIURL = "http://127.0.0.1:1/api/v1"
	if mcpAnswers(context.Background(), cfg) {
		t.Error("the MCP check passed with no server")
	}
}

// TestProbeNamesAMissingGit runs with an empty path, so the image has no git.
func TestProbeNamesAMissingGit(t *testing.T) {
	s := newServer(t, `{"probe":true,"workspace":{"repository":"https://git.example.com/a/b"}}`)
	cfg := s.config(t)
	cfg.BaseCommit = "abc"
	argv := helper(t, "exit", "0")
	t.Setenv("PATH", t.TempDir())
	code, lines := probeLines(t, s, cfg, argv)
	if !slices.Contains(lines, "git: failed") || code != ExitNotStarted || s.bodies["exit"] != `{"code":125}` {
		t.Errorf("exit code = %d, checks = %v", code, lines)
	}
}

func TestProbeFindsGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on the path, so the check of git has no test here")
	}
	s := newServer(t, `{"probe":true,"workspace":{"repository":"/no/such/repository"}}`)
	if _, lines := probeLines(t, s, s.config(t), []string{"x"}); !slices.Contains(lines, "git: ok") {
		t.Errorf("checks = %v", lines)
	}
}

// TestProbePrivateHost covers a host that answers, a gateway that refuses, a
// host with its own certificate, and a host that nothing answers.
func TestProbePrivateHost(t *testing.T) {
	answer := func(status int) *httptest.Server {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		return srv
	}
	gone := answer(http.StatusOK)
	gone.Close()
	for name, tc := range map[string]struct {
		host    *httptest.Server
		unknown bool
		want    string
	}{
		"the host answers":            {answer(http.StatusOK), false, "failed"},
		"the host refuses the caller": {answer(http.StatusForbidden), false, "failed"},
		"the host redirects":          {answer(http.StatusFound), false, "failed"},
		"the gateway refuses":         {answer(http.StatusServiceUnavailable), false, "ok"},
		"an unknown certificate":      {answer(http.StatusOK), true, "failed"},
		"no answer":                   {gone, false, "ok"},
	} {
		_, host, _ := strings.Cut(tc.host.URL, "://")
		s := newServer(t, fmt.Sprintf(`{"probe":true,"privateCanaryHost":%q}`, host))
		cfg := s.config(t)
		if !tc.unknown {
			writeBundle(t, cfg, tc.host)
		}
		if _, lines := probeLines(t, s, cfg, helper(t, "exit", "0")); !slices.Contains(lines, "private-host: "+tc.want) {
			t.Errorf("%s: checks = %v, want %s", name, lines, tc.want)
		}
		if strings.Contains(s.text("stdout"), host) {
			t.Errorf("%s: the transcript names the host", name)
		}
	}
}

// TestRefusedAsksOnlyPort443 has a gateway that answers 403 on port 80, as it
// does for a port that no reach entry opens.
func TestRefusedAsksOnlyPort443(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadGateway: true,
		http.StatusForbidden:  false,
		http.StatusOK:         false,
	} {
		open := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
		ports := map[string]string{"example.com:443": open.Listener.Addr().String(), "example.com:80": closed.Listener.Addr().String()}
		var asked []string
		client := open.Client()
		client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			asked = append(asked, addr)
			return new(net.Dialer).DialContext(ctx, network, ports[addr])
		}
		if got := refused(context.Background(), client, "example.com"); got != want {
			t.Errorf("status %d on port 443: refused = %v, want %v", status, got, want)
		}
		if !slices.Equal(asked, []string{"example.com:443"}) {
			t.Errorf("status %d on port 443: the check asked %v", status, asked)
		}
		open.Close()
		closed.Close()
	}
}

// TestRefusedCountsAnyAnswer has a far end that never gives an HTTP answer over
// TLS. Only a connection with no byte from it is a refusal.
func TestRefusedCountsAnyAnswer(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	start := func(cfg *tls.Config) string {
		srv := httptest.NewUnstartedServer(handler)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.TLS = cfg
		if cfg == nil {
			srv.Start()
		} else {
			srv.StartTLS()
		}
		t.Cleanup(srv.Close)
		return srv.Listener.Addr().String()
	}
	// raw accepts a connection, reads the first bytes, and runs the function.
	raw := func(serve func(net.Conn)) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = conn.Read(make([]byte, 4096))
				serve(conn)
				_ = conn.Close()
			}
		}()
		return l.Addr().String()
	}
	strictName := func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, errors.New("unknown name") }
	silent := make(chan struct{})
	t.Cleanup(func() { close(silent) })

	for name, tc := range map[string]struct {
		host    string
		errText string
		want    bool
	}{
		"a TLS alert for the name":        {start(&tls.Config{GetConfigForClient: strictName, MinVersion: tls.VersionTLS12}), "remote error: tls:", false},
		"a TLS alert for the certificate": {start(&tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}), "certificate required", false},
		"plain HTTP":                      {start(nil), "HTTP response to HTTPS client", false},
		"another protocol":                {raw(func(c net.Conn) { _, _ = c.Write([]byte("SSH-2.0-x\r\n")) }), "", false},
		"a close without an answer":       {raw(func(net.Conn) {}), "EOF", true},
		"a reset without an answer":       {raw(func(c net.Conn) { _ = c.(*net.TCPConn).SetLinger(0) }), "reset", true},
		"a time limit without an answer":  {raw(func(net.Conn) { <-silent }), "", true},
	} {
		client := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // The certificate check would hide the error of the case.
		// The error shows that the case is the one that its name says.
		if resp, err := client.Get("https://" + tc.host + "/"); err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: the far end answered over TLS", name)
		} else if !strings.Contains(err.Error(), tc.errText) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.errText)
		}
		if got := refused(context.Background(), client, tc.host); got != tc.want {
			t.Errorf("%s: refused = %v, want %v", name, got, tc.want)
		}
	}
}
