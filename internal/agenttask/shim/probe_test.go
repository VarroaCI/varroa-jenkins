package shim

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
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
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		return srv
	}
	own := httptest.NewTLSServer(http.NotFoundHandler())
	defer own.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for name, tc := range map[string]struct{ url, want string }{
		"the host answers":            {answer(http.StatusOK).URL, "failed"},
		"the host refuses the caller": {answer(http.StatusForbidden).URL, "failed"},
		"the host redirects":          {answer(http.StatusFound).URL, "failed"},
		"the gateway refuses":         {answer(http.StatusServiceUnavailable).URL, "ok"},
		"an unknown certificate":      {own.URL, "failed"},
		"no answer":                   {gone.URL, "ok"},
	} {
		_, host, _ := strings.Cut(tc.url, "://")
		s := newServer(t, fmt.Sprintf(`{"probe":true,"privateCanaryHost":%q}`, host))
		if _, lines := probeLines(t, s, s.config(t), helper(t, "exit", "0")); !slices.Contains(lines, "private-host: "+tc.want) {
			t.Errorf("%s: checks = %v, want %s", name, lines, tc.want)
		}
		if strings.Contains(s.text("stdout"), host) {
			t.Errorf("%s: the transcript names the host", name)
		}
	}
}
