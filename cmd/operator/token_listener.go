package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/actortoken"
	"github.com/varroaci/varroa-jenkins/internal/bootsecret"
	"github.com/varroaci/varroa-jenkins/internal/ca"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks/tokenendpoint"
)

const (
	tokenListenerAddr = ":8444"
	// actorTokenAudience is the audience that the egress rules of a sandbox give
	// to the actor token.
	actorTokenAudience = substrate.SubjectAudience

	envTokenService      = "VARROA_AGENT_TASKS_TOKEN_SERVICE"
	envManageTrustBundle = "VARROA_AGENT_TASKS_MANAGE_TRUST_BUNDLE"

	trustBundleInterval = 10 * time.Minute
)

// tokenListener serves the token endpoint of the egress gateway on each
// replica. No request needs the shard owner of a Tenant.
type tokenListener struct {
	addr    string
	cert    tls.Certificate
	handler http.Handler
	logger  *slog.Logger
}

// newTokenListener issues the server certificate for the Service name.
func newTokenListener(authority *ca.CA, service string, handler http.Handler, logger *slog.Logger) (*tokenListener, error) {
	if service == "" {
		return nil, errors.New(envTokenService + " is required")
	}
	cert, err := authority.IssueServerCert(service)
	if err != nil {
		return nil, fmt.Errorf("issue the certificate of the token endpoint: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST "+tokenendpoint.Path, handler)
	return &tokenListener{addr: tokenListenerAddr, cert: cert, handler: mux, logger: logger}, nil
}

// NeedLeaderElection reports that the listener runs on every replica.
func (l *tokenListener) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (l *tokenListener) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", l.addr)
	if err != nil {
		return fmt.Errorf("agent task token listener: %w", err)
	}
	return l.serve(ctx, ln)
}

func (l *tokenListener) serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           l.handler,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{l.cert}},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(l.logger.Handler(), slog.LevelDebug),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	l.logger.Info("agent task token endpoint started", "addr", ln.Addr().String())
	if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("agent task token listener: %w", err)
	}
	<-done
	return nil
}

// newActorVerifier checks the actor tokens of the Agent Substrate install in
// namespace ns. The client reads the trust bundle at each handshake, because
// the operator can start before Agent Substrate is installed.
func newActorVerifier(ns, atespace string) *actortoken.Verifier {
	host := fmt.Sprintf("idp.%s.svc", ns)
	return &actortoken.Verifier{
		JWKSURL:  "https://" + host + "/openid/v1/jwks",
		Issuer:   "https://" + host,
		Audience: actorTokenAudience,
		Atespace: atespace,
		HTTP: &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig:   substrate.TLSConfig(host, substrateMountPath+"/ca.pem"),
				DisableKeepAlives: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// loadAgentTasksCA loads or creates the CA of the token endpoint.
func loadAgentTasksCA(client kubernetes.Interface, namespace string, logger *slog.Logger) (*ca.CA, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startupSecretTimeout)
	defer cancel()
	authority, created, err := loadOrCreateCA(ctx, client, namespace, agentTasksCASecretName, bootsecret.Options{Poll: startupSecretPoll, Logger: logger})
	if err != nil {
		return nil, fmt.Errorf("startup secret %s: %w", agentTasksCASecretName, err)
	}
	logger.Info("agent task CA loaded", "namespace", namespace, "created", created)
	return authority, nil
}

// managesTrustBundle reports whether the chart lets the operator write the
// trust bundle.
func managesTrustBundle() bool { return os.Getenv(envManageTrustBundle) == "1" }
