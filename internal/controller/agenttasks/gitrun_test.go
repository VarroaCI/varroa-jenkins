package agenttasks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const gitTestToken = "token-value-of-the-test"

// TestRunBuildsTheWholeEnvironment replaces git with a script that prints its
// arguments and its environment.
func TestRunBuildsTheWholeEnvironment(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf 'arg:%s\\n' \"$@\"\n/usr/bin/env\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, name := range []string{"HTTPS_PROXY", "GIT_SSL_NO_VERIFY", "GIT_TRACE", "GIT_CONFIG_COUNT", "VARROA_SECRET"} {
		t.Setenv(name, "leak")
	}
	dir := t.TempDir()
	addr := netip.MustParseAddr("192.0.2.7")
	out, err := Git{}.Run(context.Background(), dir, &Auth{Token: gitTestToken}, "git.example.org", addr, "ls-remote")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var names []string
	for _, l := range lines {
		if arg, ok := strings.CutPrefix(l, "arg:"); ok {
			if strings.Contains(arg, gitTestToken) {
				t.Errorf("an argument holds the token: %s", arg)
			}
			continue
		}
		name, value, _ := strings.Cut(l, "=")
		// The shell of the script sets these.
		if name != "PWD" && name != "SHLVL" && name != "_" && name != "OLDPWD" {
			names = append(names, name)
		}
		if value == "leak" {
			t.Errorf("the environment holds %s of the operator", name)
		}
	}
	slices.Sort(names)
	want := []string{"GIT_ALLOC_LIMIT", "GIT_ALLOW_PROTOCOL", "GIT_ASKPASS", "GIT_ATTR_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM",
		"GIT_TERMINAL_PROMPT", "HOME", "LC_ALL", "PATH", "VARROA_GIT_TOKEN", "VARROA_GIT_USER"}
	if !slices.Equal(names, want) {
		t.Errorf("environment = %v, want %v", names, want)
	}
	for _, l := range []string{
		"arg:http.followRedirects=false", "arg:core.hooksPath=/dev/null", "arg:credential.helper=",
		"arg:http.curloptResolve=git.example.org:443:192.0.2.7", "arg:ls-remote",
		"GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"HOME=" + dir, "VARROA_GIT_USER=" + DefaultGitUser,
	} {
		if !slices.Contains(lines, l) {
			t.Errorf("no line %q in %v", l, lines)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "askpass"))
	if err != nil || strings.Contains(string(raw), gitTestToken) {
		t.Errorf("the askpass script holds the token, or cannot be read: %v", err)
	}

	// A local command gets no credential and no network transport.
	out, err = Git{}.Run(context.Background(), dir, &Auth{Token: gitTestToken}, "", netip.Addr{}, "bundle")
	if err != nil || strings.Contains(string(out), gitTestToken) || !strings.Contains(string(out), "GIT_ALLOW_PROTOCOL=file\n") ||
		strings.Contains(string(out), "curloptResolve") {
		t.Errorf("local command = %s, %v", out, err)
	}
	// A local command never fetches a missing object from the forge.
	if !strings.Contains(string(out), "GIT_NO_LAZY_FETCH=1\n") {
		t.Errorf("local command has no GIT_NO_LAZY_FETCH=1: %s", out)
	}
	// A command that reaches a host does not set it.
	for _, l := range lines {
		if strings.HasPrefix(l, "GIT_NO_LAZY_FETCH=") {
			t.Errorf("remote command holds %s", l)
		}
	}
}

func TestResolveEntry(t *testing.T) {
	for want, in := range map[string][2]string{
		"git.example.org:443:192.0.2.7":     {"git.example.org", "192.0.2.7"},
		"git.example.org:443:[2001:db8::7]": {"git.example.org", "2001:db8::7"},
		"[2001:db8::7]:443:[2001:db8::7]":   {"2001:db8::7", "2001:db8::7"},
	} {
		if got := resolveEntry(in[0], netip.MustParseAddr(in[1])); got != want {
			t.Errorf("entry = %s, want %s", got, want)
		}
	}
}

// TestRunErrorHoldsNoToken has a git that prints the token in its error output.
func TestRunErrorHoldsNoToken(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho \"fatal: $VARROA_GIT_TOKEN\" >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, err := Git{}.Run(context.Background(), t.TempDir(), &Auth{Token: gitTestToken}, "git.example.org", netip.MustParseAddr("192.0.2.7"), "push")
	if err == nil || strings.Contains(err.Error(), gitTestToken) || !strings.Contains(err.Error(), "fatal: ***") {
		t.Errorf("error = %v, want the text with no token", err)
	}
}

// TestRunFollowsNoRedirect also checks that the askpass script answers the user
// and the token, and that no error text holds the token.
func TestRunFollowsNoRedirect(t *testing.T) {
	var asked, followed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, ok := r.BasicAuth()
		switch {
		case strings.HasPrefix(r.URL.Path, "/target"):
			followed.Add(1)
			http.NotFound(w, r)
		case !ok:
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			if user == "ann" && token == gitTestToken {
				asked.Add(1)
			}
			http.Redirect(w, r, "/target"+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound)
		}
	}))
	defer srv.Close()
	g := Git{remoteProtocol: "http"}
	_, err := g.Run(context.Background(), t.TempDir(), &Auth{User: "ann", Token: gitTestToken}, "127.0.0.1",
		netip.MustParseAddr("127.0.0.1"), "ls-remote", srv.URL+"/a/b")
	if err == nil || strings.Contains(err.Error(), gitTestToken) {
		t.Errorf("err = %v, want one with no token", err)
	}
	if asked.Load() == 0 || followed.Load() != 0 {
		t.Errorf("%d requests with the credential and %d followed redirects, want some and none", asked.Load(), followed.Load())
	}
	// Plain http is not allowed outside a test.
	before := asked.Load()
	if _, err := (Git{}).Run(context.Background(), t.TempDir(), nil, "127.0.0.1", netip.MustParseAddr("127.0.0.1"), "ls-remote", srv.URL+"/a/b"); err == nil ||
		!strings.Contains(err.Error(), "not allowed") || asked.Load() != before {
		t.Errorf("err = %v, want a refused transport", err)
	}
}

// TestRunBoundsTheOutput uses a git that never ends its output.
func TestRunBoundsTheOutput(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec /usr/bin/yes\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if _, err := (Git{}).Run(context.Background(), t.TempDir(), nil, "", netip.Addr{}, "diff"); err != errGitOutput {
		t.Errorf("err = %v, want errGitOutput", err)
	}
}

// TestRunPinsTheAddress uses a name that no resolver answers. git reaches the
// pinned address, where nothing listens.
func TestRunPinsTheAddress(t *testing.T) {
	_, err := Git{}.Run(context.Background(), t.TempDir(), nil, "forge.invalid", netip.MustParseAddr("127.0.0.1"), "ls-remote", "https://forge.invalid/a/b")
	if err == nil || strings.Contains(err.Error(), "resolve host") || !strings.Contains(err.Error(), "forge.invalid") {
		t.Errorf("err = %v, want a failed connection with no name lookup", err)
	}
}

// TestLocalGitReachesNoHost makes a partial clone whose promisor remote is an
// HTTP server. A local command with a missing object must not ask the server.
// A control command without the local limits must ask it, so the rig is proven.
func TestLocalGitReachesNoHost(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer srv.Close()
	const absent = "0123456789abcdef0123456789abcdef01234567"

	repo := t.TempDir()
	gitRaw(t, repo, "init", "--quiet", "--bare")
	gitRaw(t, repo, "config", "extensions.partialClone", "origin")
	gitRaw(t, repo, "config", "remote.origin.url", srv.URL+"/a/b")
	gitRaw(t, repo, "config", "remote.origin.promisor", "true")
	gitRaw(t, repo, "config", "remote.origin.partialclonefilter", "blob:none")

	// Control: plain git, with no limit, asks the promisor remote.
	control := exec.Command("git", "--git-dir="+repo, "cat-file", "-p", absent)
	control.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=http:https:file", "GIT_TERMINAL_PROMPT=0")
	_ = control.Run()
	if requests.Load() == 0 {
		t.Fatal("the control command did not reach the promisor remote, so the rig proves nothing")
	}
	before := requests.Load()

	// The local command of the runner must fail without a request.
	if _, err := (Git{}).Run(context.Background(), t.TempDir(), nil, "", netip.Addr{}, "--git-dir="+repo, "cat-file", "-p", absent); err == nil {
		t.Fatal("cat-file of an absent object succeeded")
	}
	if n := requests.Load() - before; n != 0 {
		t.Fatalf("the local command made %d requests to the forge, want 0", n)
	}
}

// gitRaw runs git in dir with no limit and fails the test on an error.
func gitRaw(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}
