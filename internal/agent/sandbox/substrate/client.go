// Package substrate implements the sandbox contract on Agent Substrate. It is
// the only package that imports the copied client in ateapi.
package substrate

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
)

// The bounds of one call. An earlier deadline of the caller wins. A resume
// includes the image pull of the worker.
const (
	defaultCallTimeout   = 30 * time.Second
	defaultResumeTimeout = 4 * time.Minute
)

// Config names the Agent Substrate API and the files that authenticate it.
type Config struct {
	// APIAddr is the host and port of the API.
	APIAddr string
	// ServerName is the DNS name that the server certificate must hold.
	ServerName string
	// RootsPath is the PEM file of the trust bundle that verifies the server.
	RootsPath string
	// TokenPath is the file of the projected ServiceAccount token.
	TokenPath string
}

// Client is a connection to the Agent Substrate API.
type Client struct {
	conn      *grpc.ClientConn
	api       ateapi.ControlClient
	host      string
	rootsPath string
	lookup    func(ctx context.Context, host string) ([]string, error)

	callTimeout   time.Duration
	resumeTimeout time.Duration
}

// Dial returns a client for the API. It opens no connection: the first call
// opens it, so an API that is down is no Dial error.
func Dial(cfg Config) (*Client, error) {
	if cfg.ServerName == "" || cfg.RootsPath == "" || cfg.TokenPath == "" {
		return nil, errors.New("substrate: server name, roots path, and token path are required")
	}
	host, _, err := net.SplitHostPort(cfg.APIAddr)
	if err != nil {
		return nil, fmt.Errorf("substrate: API address: %w", err)
	}
	c := &Client{
		host:          host,
		rootsPath:     cfg.RootsPath,
		lookup:        net.DefaultResolver.LookupHost,
		callTimeout:   defaultCallTimeout,
		resumeTimeout: defaultResumeTimeout,
	}
	c.conn, err = grpc.NewClient(cfg.APIAddr,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig(cfg.ServerName, cfg.RootsPath))),
		grpc.WithDefaultCallOptions(grpc.ForceCodecV2(protoCodec{})),
		grpc.WithPerRPCCredentials(tokenFile{path: cfg.TokenPath}),
		grpc.WithUnaryInterceptor(c.boundCall),
	)
	if err != nil {
		return nil, fmt.Errorf("substrate: create client: %w", err)
	}
	c.api = ateapi.NewControlClient(c.conn)
	return c, nil
}

// boundCall gives each call its own deadline, so an API that accepts a call and
// never answers does not hold the caller.
func (c *Client) boundCall(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	timeout := c.callTimeout
	if method == ateapi.Control_ResumeActor_FullMethodName {
		timeout = c.resumeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return invoke(ctx, method, req, reply, cc, opts...)
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// tlsConfig verifies the server with the roots that the file holds at the
// time of each handshake, because the kubelet replaces the file when the trust
// bundle changes. InsecureSkipVerify turns off only the check with fixed
// roots: VerifyConnection does the full check of the chain and the name.
func tlsConfig(serverName, rootsPath string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection verifies the chain and the name.
		VerifyConnection: func(cs tls.ConnectionState) error {
			pem, err := os.ReadFile(rootsPath)
			if err != nil {
				return fmt.Errorf("substrate: read trust bundle: %w", err)
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pem) {
				return fmt.Errorf("substrate: trust bundle %s holds no certificate", rootsPath)
			}
			if len(cs.PeerCertificates) == 0 {
				return errors.New("substrate: server sent no certificate")
			}
			intermediates := x509.NewCertPool()
			for _, cert := range cs.PeerCertificates[1:] {
				intermediates.AddCert(cert)
			}
			_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots:         roots,
				Intermediates: intermediates,
				DNSName:       serverName,
			})
			return err
		},
	}
}

// tokenFile sends the token of a file as the bearer token of each call. It
// reads the file on each call, because the kubelet rotates the token.
type tokenFile struct{ path string }

// GetRequestMetadata returns the authorization header.
func (t tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	data, err := os.ReadFile(t.path)
	if err != nil {
		return nil, fmt.Errorf("substrate: read token: %w", err)
	}
	token := bytes.TrimSpace(data)
	if len(token) == 0 {
		return nil, fmt.Errorf("substrate: token file %s is empty", t.path)
	}
	return map[string]string{"authorization": "Bearer " + string(token)}, nil
}

// RequireTransportSecurity refuses to send the token without TLS.
func (tokenFile) RequireTransportSecurity() bool { return true }
