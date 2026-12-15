package oauthserver

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/luikyv/go-oidc/pkg/goidc"
	"golang.org/x/time/rate"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/redirect"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

const (
	// maxRegistrationBody is the largest registration body, in bytes.
	maxRegistrationBody = 32 << 10
	// maxClientRecord is the largest JSON value of a pending client, in
	// bytes. The JSON encoder writes some characters of a redirect URI as six
	// bytes, so the registrar measures the value. The limit keeps the value
	// and the header block of its write below the 24 KiB value limit of the
	// pending bucket.
	maxClientRecord = 22 << 10
	// maxRedirectURIs is the most redirect URIs of one client.
	maxRedirectURIs = 10
	// maxClientName is the longest client name, in characters.
	maxClientName = 100
)

// The error codes of RFC 7591 section 3.2.2.
const (
	errInvalidClientMetadata = "invalid_client_metadata"
	errInvalidRedirectURI    = "invalid_redirect_uri"
)

// registrationRequest holds the RFC 7591 fields that the registrar reads. The
// registrar ignores each other field and stores none of them.
type registrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              *string  `json:"client_name"`
	TokenEndpointAuthMethod *string  `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// registrationResponse is the 201 answer. Each field is a field of the
// stored record or a constant, so the answer holds no value that the BFF
// does not store.
type registrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// registrationError is the error form of RFC 7591 section 3.2.2. The
// description is a fixed text, never a value of the request.
type registrationError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// registrar serves dynamic client registration. It never runs the library
// create path, and it issues no registration access token and no secret.
type registrar struct {
	st           *store.Store
	extraSchemes []string
	now          func() time.Time
	mu           sync.Mutex
	limit        *rate.Limiter
	log          *slog.Logger
}

// newRegistrar makes a registrar with a token bucket of perMinute
// registrations a minute and a burst of perMinute. perMinute is at least 1.
func newRegistrar(st *store.Store, extraSchemes []string, perMinute int, now func() time.Time, logger *slog.Logger) *registrar {
	return &registrar{
		st:           st,
		extraSchemes: slices.Clone(extraSchemes),
		now:          now,
		limit:        rate.NewLimiter(rate.Limit(perMinute)/60, perMinute),
		log:          logger,
	}
}

// ServeHTTP runs after the route wrapper, which applies the Origin rule, the
// preflight, and the exact method. The rate limit comes first, then the
// validation, then the pending create under its admission count.
func (g *registrar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	allowed := g.limit.AllowN(g.now(), 1)
	g.mu.Unlock()
	if !allowed {
		w.Header().Set("Retry-After", "2")
		writeRegistrationError(w, http.StatusTooManyRequests, "temporarily_unavailable", "registration rate limit")
		return
	}
	rec, code, desc := g.validate(r)
	if code != "" {
		writeRegistrationError(w, http.StatusBadRequest, code, desc)
		return
	}
	err := g.st.CreatePending(r.Context(), rec)
	if errors.Is(err, store.ErrFull) {
		writeRegistrationError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "registration capacity reached")
		return
	}
	if err != nil {
		g.log.Warn("oauth registration failed", "error", err)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	body, err := json.Marshal(registrationResponse{
		ClientID:                rec.ClientID,
		ClientIDIssuedAt:        rec.CreatedAt.Unix(),
		ClientName:              rec.ClientName,
		RedirectURIs:            rec.RedirectURIs,
		GrantTypes:              rec.GrantTypes,
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
	})
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeJSON(w, http.StatusCreated, string(body), true)
}

// validate reads and checks the body. It gives the record to store, or an
// error code and a fixed description. The checks run in the order of D13.
func (g *registrar) validate(r *http.Request) (*store.ClientRecord, string, string) {
	const notObject = "the body must be a JSON object of at most 32 KiB"
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRegistrationBody+1))
	if err != nil || len(body) > maxRegistrationBody {
		return nil, errInvalidClientMetadata, notObject
	}
	if t := bytes.TrimLeft(body, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, errInvalidClientMetadata, notObject
	}
	var req registrationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errInvalidClientMetadata, notObject
	}
	if m := req.TokenEndpointAuthMethod; m != nil && *m != "none" {
		return nil, errInvalidClientMetadata, "token_endpoint_auth_method must be none"
	}
	grantTypes, ok := declaredGrantTypes(req.GrantTypes)
	if !ok {
		return nil, errInvalidClientMetadata, "grant_types must hold authorization_code, and may hold refresh_token"
	}
	if req.ResponseTypes != nil && !slices.Equal(req.ResponseTypes, []string{"code"}) {
		return nil, errInvalidClientMetadata, `response_types must be ["code"]`
	}
	if n := len(req.RedirectURIs); n == 0 || n > maxRedirectURIs {
		return nil, errInvalidRedirectURI, "redirect_uris must hold 1 to 10 URIs"
	}
	for _, u := range req.RedirectURIs {
		if err := redirect.Check(u, g.extraSchemes); err != nil {
			return nil, errInvalidRedirectURI, "a redirect URI fails the redirect rule"
		}
	}
	if req.ClientName == nil || !validClientName(*req.ClientName) {
		return nil, errInvalidClientMetadata, "client_name must hold 1 to 100 characters and no control or format character"
	}
	rec := &store.ClientRecord{
		ClientID:     newDynamicClientID(),
		ClientName:   *req.ClientName,
		RedirectURIs: req.RedirectURIs,
		GrantTypes:   grantTypes,
		CreatedAt:    g.now().UTC(),
	}
	if v, err := json.Marshal(rec); err != nil || len(v) > maxClientRecord {
		return nil, errInvalidClientMetadata, "the client metadata is too large"
	}
	return rec, "", ""
}

// declaredGrantTypes checks the grant_types of a registration. An absent or
// empty list means authorization_code only (RFC 7591). A repeated value is
// kept once, in the order of the request.
func declaredGrantTypes(in []string) ([]string, bool) {
	if len(in) == 0 {
		return []string{string(goidc.GrantAuthorizationCode)}, true
	}
	out := make([]string, 0, len(in))
	for _, gt := range in {
		if !slices.Contains(knownGrantTypes, gt) {
			return nil, false
		}
		if !slices.Contains(out, gt) {
			out = append(out, gt)
		}
	}
	// Only a client with the code grant can sign in, so a list without it is refused.
	if !slices.Contains(out, string(goidc.GrantAuthorizationCode)) {
		return nil, false
	}
	return out, true
}

// validClientName reports whether name holds 1 to 100 characters, no
// control character, and no format character (Unicode category Cf). A format
// character, such as a bidi override, can change the order in which the
// consent page shows the name and the text around it.
func validClientName(name string) bool {
	n := utf8.RuneCountInString(name)
	return n >= 1 && n <= maxClientName && utf8.ValidString(name) && !strings.ContainsFunc(name, nameRuneRefused)
}

// nameRuneRefused reports whether a client name may not hold r.
func nameRuneRefused(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

// newDynamicClientID gives dcr_ and 26 lowercase base32 characters: 16
// bytes from crypto/rand, so 128 random bits.
func newDynamicClientID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "dcr_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// writeRegistrationError writes the error form with a description: the
// headers first, then the status, then the body.
func writeRegistrationError(w http.ResponseWriter, status int, code, desc string) {
	body, _ := json.Marshal(registrationError{Error: code, ErrorDescription: desc})
	writeJSON(w, status, string(body), true)
}
