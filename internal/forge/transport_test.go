package forge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDialControl_RefusesLocalAddresses(t *testing.T) {
	refused := []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:443", "[fe80::1]:443", "0.0.0.0:443", "[::]:443"}
	for _, a := range refused {
		if err := dialControl("tcp", a, nil); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: err %v, want refused", a, err)
		}
	}
	for _, a := range []string{"10.0.0.5:443", "93.184.216.34:443"} {
		if err := dialControl("tcp", a, nil); err != nil {
			t.Errorf("%s: refused: %v", a, err)
		}
	}
}

func TestNewHTTPClient_RefusesLoopbackServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := NewHTTPClient().Do(req)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("loopback dial: err %v, want refused", err)
	}
	// An operator needs the cause of a detect call that got no answer.
	_, err = Detect(t.Context(), NewHTTPClient(), srv.Listener.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "forge dial to 127.0.0.1 refused") {
		t.Fatalf("detect: err %v, want the dial error", err)
	}
}

func TestNewHTTPClient_RefusesRedirect(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c := NewHTTPClient()
	// The test server dials 127.0.0.1, which the dialer refuses. Use the test
	// server's transport so that only the redirect rule is under test.
	c.Transport = srv.Client().Transport
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := c.Do(req)
	if !errors.Is(err, ErrRedirect) {
		t.Fatalf("err %v, want ErrRedirect", err)
	}
}

// TestClientErrorHoldsNoForgeText runs a call against a forge that copies the
// credential into an answer that the HTTP client refuses.
func TestClientErrorHoldsNoForgeText(t *testing.T) {
	const canary = "canary-tok"
	location := func(address string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", address)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		want   string
		// redirect reports that the error matches ErrRedirect. The outcome of a write
		// is then known.
		redirect bool
	}{
		"redirect": {
			location("https://" + canary + ":" + canary + "@other.example.org:8443/" + canary + "?t=" + canary + "#" + canary),
			`forge: request failed: forge: redirect refused: the new address is on host "other.example.org:8443"`, true,
		},
		"redirect address that does not parse": {
			location("https://[bad/" + canary),
			"forge: request failed: the forge sent no usable answer", false,
		},
		"answer that is not HTTP": {
			func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = conn.Write([]byte(canary + "\r\n\r\n"))
				_ = conn.Close()
			},
			"forge: request failed: the forge sent no usable answer", false,
		},
	} {
		srv := httptest.NewTLSServer(tc.answer)
		t.Cleanup(srv.Close)
		h := NewHTTPClient()
		h.Transport = srv.Client().Transport
		_, err := newClient(KindGitea, srv.URL, NewToken([]byte(canary)), h).Repository(t.Context(), testRepo)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: err = %v, want %s", name, err, tc.want)
		}
		if errors.Is(err, ErrRedirect) != tc.redirect || OutcomeUnknown(err) == tc.redirect || errors.Is(err, ErrNotSent) {
			t.Errorf("%s: err = %v has the wrong class", name, err)
		}
		// The chain also holds no such text, so a caller cannot print it.
		var raw *url.Error
		if errors.As(err, &raw) {
			t.Errorf("%s: the error wraps the error of the HTTP client: %v", name, raw)
		}
		want := strings.Replace(tc.want, "request failed", "detect", 1)
		_, err = Detect(t.Context(), h, srv.Listener.Addr().String())
		if err == nil || err.Error() != want || errors.Is(err, ErrRedirect) != tc.redirect || errors.As(err, &raw) {
			t.Errorf("%s: detect err = %v, want %s", name, err, want)
		}
	}
}

// TestClientErrorKeepsTheDeadline stops the forge in the headers of its answer.
func TestClientErrorKeepsTheDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n"))
		time.Sleep(50 * time.Millisecond)
		cancel()
		_, _ = conn.Read(make([]byte, 1))
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	_, err := newClient(KindGitea, srv.URL, Token{}, srv.Client()).Repository(ctx, testRepo)
	if !errors.Is(err, context.Canceled) || !OutcomeUnknown(err) {
		t.Fatalf("err = %v, want context.Canceled with an unknown outcome", err)
	}
}

func TestNewHTTPClient_Timeout(t *testing.T) {
	if got := NewHTTPClient().Timeout; got != 15*time.Second {
		t.Fatalf("timeout %v", got)
	}
}

// TestCheckHost uses literal hosts, so it needs no resolver. One refused address
// refuses the host.
func TestCheckHost(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "169.254.169.254", "0.0.0.0", "::ffff:127.0.0.1", "fe80::1"} {
		if a, err := CheckHost(context.Background(), host); err == nil {
			t.Errorf("%s = %s, want a refusal", host, a)
		}
	}
	for _, host := range []string{"10.0.0.5", "93.184.216.34", "2001:db8::7"} {
		if a, err := CheckHost(context.Background(), host); err != nil || a.String() != host {
			t.Errorf("%s = %s, %v", host, a, err)
		}
	}
	public, local := netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")
	if a, err := checkAddrs([]netip.Addr{public, local}); err == nil {
		t.Errorf("a name with a public and a local address = %s, want a refusal", a)
	}
	if _, err := checkAddrs(nil); err == nil {
		t.Error("a name with no address passed")
	}
}
