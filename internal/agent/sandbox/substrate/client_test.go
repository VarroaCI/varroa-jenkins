package substrate

import (
	"context"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
)

func getAtespace(c *Client) error {
	_, err := c.api.GetAtespace(context.Background(), &ateapi.GetAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: testAtespace}})
	return err
}

func serveFake(t *testing.T, ca *testCA) (*fakeAPI, Config) {
	t.Helper()
	fake := newFakeAPI("token-1")
	return fake, serve(t, ca, fake.token, func(s *grpc.Server) { ateapi.RegisterControlServer(s, fake) },
		grpc.UnaryInterceptor(fake.intercept))
}

// TestDialVerifiesTheServer checks that a handshake fails for an unknown CA,
// for another server name, and for a trust bundle that is absent or empty.
func TestDialVerifiesTheServer(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	_, good := serveFake(t, ca)
	if err := getAtespace(dial(t, good)); err != nil {
		t.Fatalf("call with the right trust bundle: %v", err)
	}

	cases := map[string]func(*Config){
		"unknown CA":    func(c *Config) { c.RootsPath = writeFile(t, "ca.pem", newTestCA(t).pem) },
		"other name":    func(c *Config) { c.ServerName = "other.substrate.test" },
		"absent bundle": func(c *Config) { c.RootsPath += ".absent" },
		"empty bundle":  func(c *Config) { c.RootsPath = writeFile(t, "ca.pem", nil) },
	}
	for name, change := range cases {
		cfg := good
		change(&cfg)
		if err := getAtespace(dial(t, cfg)); status.Code(err) != codes.Unavailable {
			t.Errorf("%s: call = %v, want Unavailable", name, err)
		}
	}
}

// TestDialReadsTheTrustBundleOnEachHandshake checks that a client accepts the
// server after the trust bundle file changes.
func TestDialReadsTheTrustBundleOnEachHandshake(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t)
	_, cfg := serveFake(t, ca)
	cfg.RootsPath = writeFile(t, "ca.pem", newTestCA(t).pem)
	c := dial(t, cfg)
	if err := getAtespace(c); err == nil {
		t.Fatal("call with an unknown CA succeeded")
	}
	if err := os.WriteFile(cfg.RootsPath, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	c.conn.ResetConnectBackoff()
	_, err := c.api.GetAtespace(context.Background(),
		&ateapi.GetAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: testAtespace}}, grpc.WaitForReady(true))
	if err != nil {
		t.Fatalf("call after the trust bundle changed: %v", err)
	}
}

// TestDialReadsTheTokenOnEachCall checks that a client sends a rotated token,
// and that an absent or empty token file fails the call.
func TestDialReadsTheTokenOnEachCall(t *testing.T) {
	t.Parallel()

	fake, cfg := serveFake(t, newTestCA(t))
	c := dial(t, cfg)
	if err := getAtespace(c); err != nil {
		t.Fatalf("first call: %v", err)
	}
	fake.mu.Lock()
	fake.token = "token-2"
	fake.mu.Unlock()
	if err := getAtespace(c); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("call with the old token = %v, want Unauthenticated", err)
	}
	if err := os.WriteFile(cfg.TokenPath, []byte("token-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := getAtespace(c); err != nil {
		t.Fatalf("call with the new token: %v", err)
	}
	if err := os.WriteFile(cfg.TokenPath, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := getAtespace(c); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("call with an empty token file = %v, want an error", err)
	}
	if err := os.Remove(cfg.TokenPath); err != nil {
		t.Fatal(err)
	}
	if err := getAtespace(c); err == nil {
		t.Fatal("call with no token file succeeded")
	}
}

// TestDialRefusesAnIncompleteConfig checks the required fields.
func TestDialRefusesAnIncompleteConfig(t *testing.T) {
	t.Parallel()

	full := Config{APIAddr: "api.substrate.test:443", ServerName: testServerName, RootsPath: "ca", TokenPath: "token"}
	for name, change := range map[string]func(*Config){
		"no port":        func(c *Config) { c.APIAddr = "api.substrate.test" },
		"no server name": func(c *Config) { c.ServerName = "" },
		"no roots path":  func(c *Config) { c.RootsPath = "" },
		"no token path":  func(c *Config) { c.TokenPath = "" },
	} {
		cfg := full
		change(&cfg)
		if _, err := Dial(cfg); err == nil {
			t.Errorf("%s: Dial succeeded", name)
		}
	}
}
