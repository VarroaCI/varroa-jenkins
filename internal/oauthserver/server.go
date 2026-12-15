package oauthserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
	"github.com/luikyv/go-oidc/pkg/provider"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/mcp"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/cimd"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// ownerGrantLimit is the most live grants of one owner.
const ownerGrantLimit = 50

// authorizeLimit is the most new authorize requests in one minute on one
// replica.
const authorizeLimit = 60

var (
	errNoDial = errors.New("oauthserver: outbound connections are off")
	errNoJTI  = errors.New("oauthserver: no route accepts a JWT ID")
)

// Server is the OAuth authorization server of the MCP endpoint. The BFF
// builds it only when OAuth is effective.
type Server struct {
	cfg       Config
	issuer    string
	canonical string
	st        *store.Store
	users     identity.UserReader
	ns        string
	mode      auth.AuthMode
	log       *slog.Logger
	allowed   []string
	lookup    *clientLookup
	// registrar serves the registration route. It stays nil while DCR is
	// off, and the route then answers 404.
	registrar       http.Handler
	op              *provider.Provider
	handler         http.Handler
	authorizeWindow *fixedWindow
	// client is the HTTP client of the library. Its dialer refuses each dial,
	// so the library makes no outbound call.
	client *http.Client
	// now is the clock of this replica. The refresh gate takes the time T of
	// a rotation from it and compares T with it. Tests set another clock for
	// each replica.
	now func() time.Time
	// commit writes a staged grant: store.Commit in production. Tests wrap it
	// to delay or to fail a commit.
	commit func(ctx context.Context, key string, oldRev uint64, old, staged *store.GrantRecord, deadline time.Duration) (store.Outcome, *store.GrantRecord, error)
	// loopback is true for an http issuer on a loopback host. The binding
	// cookie of such an issuer has no Secure attribute.
	loopback bool
	// userDeleteTimeout bounds one run of the User delete handler. Zero
	// means defaultUserDeleteTimeout. Only a test sets another value.
	userDeleteTimeout time.Duration
}

// NewServer builds the provider over the store. issuer is the effective
// issuer (Effective). users must read the API server, never an informer
// cache. A static client that fails the redirect rules stops the start with
// an error that names the client.
func NewServer(cfg Config, issuer string, st *store.Store, users identity.UserReader, ns string, mode auth.AuthMode, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:             cfg,
		issuer:          issuer,
		canonical:       issuer + "/api/v1/mcp",
		st:              st,
		users:           users,
		ns:              ns,
		mode:            mode,
		log:             logger,
		allowed:         mcp.AllowedOrigins(issuer, cfg.AllowedOrigins),
		authorizeWindow: newFixedWindow(time.Now),
		loopback:        loopbackOrigin.MatchString(issuer),
		now:             time.Now,
		commit:          st.Commit,
	}
	static, err := parseStatic(cfg.StaticClients, cfg.RedirectSchemes)
	if err != nil {
		return nil, err
	}
	s.lookup = &clientLookup{st: st, static: static}
	// The registrar and registration_endpoint switch together: the metadata
	// document names the route only while the registrar exists.
	if cfg.DCREnabled {
		if cfg.DCRRate < 1 {
			return nil, errors.New("dynamic client registration needs a rate of at least 1 a minute")
		}
		s.registrar = newRegistrar(st, cfg.RedirectSchemes, cfg.DCRRate, func() time.Time { return s.now() }, logger)
	}
	// The fetcher and client_id_metadata_document_supported switch together.
	// The fetcher has its own guarded client; s.client still refuses each
	// dial of the library.
	if cfg.CIMDEnabled {
		s.lookup.fetcher = cimd.New(cfg.CIMDAllowedHosts, cfg.CIMDDeniedCIDRs, cfg.RedirectSchemes)
	}
	m := &store.Managers{
		S:         st,
		Canonical: s.canonical,
		Lookup:    s.lookup.lookup,
		Owner: func(ctx context.Context, g *store.GrantRecord) error {
			_, err := ownerCheck(ctx, users, ns, g)
			return err
		},
		NewRefreshToken: newRefreshToken,
		MaxLifetime:     cfg.RefreshMaxTTL,
		IdleLifetime:    cfg.RefreshIdleTTL,
	}
	// The key signs nothing: no ID token and no JWT access token exist. The
	// library needs a key set to start.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	keyID := random16Hex()
	jwks := func(context.Context) (goidc.JSONWebKeySet, error) {
		return goidc.JSONWebKeySet{Keys: []goidc.JSONWebKey{{
			Key: key, KeyID: keyID, Algorithm: string(goidc.SigAlgES256), Use: "sig",
		}}}, nil
	}
	s.client = &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errNoDial
		},
	}}
	op, err := provider.New(provider.Config{
		Issuer:      issuer,
		Manager:     m,
		JWKS:        jwks,
		IDTokenAlgs: []goidc.SignatureAlgorithm{goidc.SigAlgES256},
	},
		provider.WithPathPrefix("/api/v1/oauth"),
		provider.WithScopes(goidc.NewScope("mcp:read"), goidc.NewScope("mcp:write"), goidc.ScopeOfflineAccess),
		provider.WithNoneAuthn(),
		provider.WithDefaultAuthn(goidc.AuthnMethodNone),
		provider.WithAuthCodeGrant(provider.AuthCodeGrantConfig{
			Manager:       m,
			ResponseTypes: []goidc.ResponseType{goidc.ResponseTypeCode},
		},
			provider.WithPKCE([]goidc.CodeChallengeMethod{goidc.CodeChallengeMethodSHA256}, provider.WithPKCERequired()),
			provider.WithIssuerResponseParameter(),
			provider.WithAuthCodeFunc(authCode),
			provider.WithAuthCodeLifetime(60),
			provider.WithAuthPolicies(NewPolicy(s.loopback, s.canonical)),
		),
		provider.WithAuthnSessionIDFunc(sessionID),
		provider.WithAuthSessionLifetime(600),
		provider.WithRefreshTokenGrant(m,
			provider.WithRefreshTokenRotation(),
			provider.WithRefreshTokenLifetime(int(cfg.RefreshIdleTTL.Seconds())),
			provider.WithRefreshTokenFunc(libraryRefreshToken),
		),
		provider.WithTokenOptions(s.tokenOptions, provider.WithOpaqueTokens(m), provider.WithOpaqueTokenFunc(accessToken)),
		provider.WithResourceIndicators([]goidc.ResourceIndicator{s.canonical}),
		provider.WithGrantHandler(s.handleGrant),
		provider.WithDCR(m),
		provider.WithTokenRevocation(func(context.Context, *goidc.Client) bool { return true },
			provider.WithTokenRevocationRevokeGrantOnAccessToken()),
		provider.WithGrantIDFunc(grantID),
		provider.WithErrorRenderer(renderError),
		provider.WithErrorHandler(func(_ context.Context, err error) {
			logger.Warn("oauth error", "error", err)
		}),
		provider.WithHTTPClientFunc(func(context.Context) *http.Client { return s.client }),
		// No route of this server reads a JWT ID: no client assertion, no
		// DPoP, no request object, and no CIBA. The consumer refuses each ID,
		// so a route that starts to read one fails closed.
		provider.WithJTIConsumer(func(context.Context, string) error { return errNoJTI }),
	)
	if err != nil {
		return nil, fmt.Errorf("oauth provider: %w", err)
	}
	s.op = op
	// Handler builds a new mux for each call, so the server builds it once.
	s.handler = op.Handler()
	return s, nil
}

func (s *Server) tokenOptions(context.Context, *goidc.Grant, *goidc.Client) goidc.TokenOptions {
	return goidc.NewOpaqueTokenOptions(int(s.cfg.AccessTTL.Seconds()))
}

// grantID gives the owner hash of the decider and 16 random hex characters,
// so a key filter lists the grants of one owner. It names the grant in the
// Tx.
func grantID(ctx context.Context) string {
	owner := ""
	tx, ok := store.TxFrom(ctx)
	if ok && tx.Decider != nil {
		owner = tx.Decider.Owner
	}
	id := store.Owner16(owner) + random16Hex()
	if ok {
		tx.GrantKey = "grant." + id[:16] + "." + id[16:]
	}
	return id
}

// authCode gives 32 random bytes in base64url.
func authCode(context.Context) string { return randomToken() }

// sessionID gives 26 lowercase base32 characters (128 random bits). The ID
// names the request and its binding cookie.
func sessionID(context.Context) string { return strings.ToLower(rand.Text()) }

// accessToken gives vma_<grant ID>_<43 base64url characters>.
func accessToken(_ context.Context, g *goidc.Grant) string {
	return "vma_" + g.ID + "_" + randomToken()
}

// newRefreshToken gives vmr_<grant ID>_<43 base64url characters>.
func newRefreshToken(_ context.Context, id string) string {
	return "vmr_" + id + "_" + randomToken()
}

// libraryRefreshToken makes the refresh token that the library asks for. At
// the callback the store drops it; at a rotation the refresh gate keeps it.
// The grant ID comes from the grant key of the Tx.
func libraryRefreshToken(ctx context.Context) string {
	id := ""
	if tx, ok := store.TxFrom(ctx); ok {
		id = strings.ReplaceAll(strings.TrimPrefix(tx.GrantKey, "grant."), ".", "")
	}
	return newRefreshToken(ctx, id)
}

// handleGrant runs when the library makes a grant. At the callback it holds
// the admission mutex of the grants bucket until the callback wrapper calls
// tx.Release, checks the owner limit, and moves a pending dynamic client. A
// refusal sets tx.Refusal and stops the grant before its save, so no grant
// and no code exist. On each other route it does nothing.
func (s *Server) handleGrant(ctx context.Context, _ goidc.GrantType, _ *goidc.Grant) error {
	tx, ok := store.TxFrom(ctx)
	if !ok || tx.Route != "callback" {
		return nil
	}
	if tx.Decider == nil || tx.Snapshot == nil {
		tx.Fault = true
		return errors.New("oauthserver: callback grant without a decider or a snapshot")
	}
	release, err := s.st.HoldGrants(ctx, tx)
	if err != nil {
		tx.Refusal = "temporarily_unavailable"
		return err
	}
	tx.Release = release
	d := tx.Decider
	n, err := s.st.OwnerCount(ctx, store.Owner16(d.Owner), d.UserUID, d.OwnerKind, time.Now())
	if err != nil {
		tx.Refusal = "temporarily_unavailable"
		return err
	}
	if n >= ownerGrantLimit {
		tx.Refusal = "grant_limit"
		return store.ErrGrantLimit
	}
	if tx.Snapshot.Kind != "dynamic" {
		return nil
	}
	rec, pending, err := s.st.Client(ctx, tx.Snapshot.ID)
	if errors.Is(err, store.ErrNotFound) {
		tx.Refusal = "invalid_client"
		return err
	}
	if err != nil {
		tx.Refusal = "temporarily_unavailable"
		return err
	}
	if !pending {
		return nil
	}
	if err := s.st.Move(ctx, tx, rec); err != nil {
		tx.Refusal = "temporarily_unavailable"
		if errors.Is(err, store.ErrNotFound) {
			tx.Refusal = "invalid_client"
		}
		return err
	}
	return nil
}

// random16Hex gives 8 random bytes as 16 lowercase hex characters.
func random16Hex() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
