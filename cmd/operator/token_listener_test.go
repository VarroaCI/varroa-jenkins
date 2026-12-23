package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/ca"
)

func TestNewTokenListenerNeedsTheServiceName(t *testing.T) {
	authority, err := ca.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	if l, err := newTokenListener(authority, "", http.NotFoundHandler(), slog.Default()); err == nil || l != nil {
		t.Error("an empty service name gave a listener")
	}
}

// TestTokenListenerServesTheEndpoint proves that a client with the CA of the
// trust bundle reaches the endpoint by its Service name.
func TestTokenListenerServesTheEndpoint(t *testing.T) {
	const service = "rel-operator-tasks.varroa-ns.svc"
	authority, err := ca.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	l, err := newTokenListener(authority, service, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if l.NeedLeaderElection() || l.addr != ":8444" {
		t.Errorf("leader election %v, address %s", l.NeedLeaderElection(), l.addr)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- l.serve(ctx, ln) }()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(authority.CAPEM())
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		},
	}}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/v1/token", http.StatusAccepted},
		{http.MethodGet, "/v1/token", http.StatusMethodNotAllowed},
		{http.MethodPost, "/", http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "https://"+service+":8444"+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	client.CloseIdleConnections()
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("stop: %v", err)
	}
}
