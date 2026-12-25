// Package openbao reads secrets from OpenBao and from HashiCorp Vault. Both
// products serve the same HTTP calls.
package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

const (
	defaultAuthMount = "jwt"
	namespaceHeader  = "X-Vault-Namespace"
	tokenHeader      = "X-Vault-Token"
	// closeTimeout is the time for the end of one session.
	closeTimeout = 3 * time.Second
	// maxRoleBytes is the longest name of a role.
	maxRoleBytes = 512
)

type mount struct {
	path    string
	version int32
}

// Provider is the client of one engine. It is safe for parallel use.
type Provider struct {
	base      string
	namespace string
	authMount string
	mounts    []mount
	client    *http.Client
}

var _ secrets.Provider = (*Provider)(nil)

// New returns a Provider. The error names the setting that no connection can
// use, and it makes no network call.
func New(spec v1alpha1.OpenBaoSpec) (*Provider, error) {
	base, err := baseURL(spec.Address)
	if err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if spec.CABundle != "" {
		certificates, err := Certificates(spec.CABundle)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		tlsConfig.RootCAs.AppendCertsFromPEM([]byte(certificates))
	}
	p := &Provider{
		base:      base,
		namespace: strings.Trim(spec.Namespace, "/"),
		authMount: strings.Trim(spec.AuthMount, "/"),
		client: &http.Client{
			// A redirect could send the identity to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				// Proxy stays nil: the variables of the process do not apply.
				Proxy:               nil,
				DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
				TLSClientConfig:     tlsConfig,
				TLSHandshakeTimeout: 3 * time.Second,
				// net/http logs bytes that arrive after an answer on a connection
				// that it keeps. These bytes can be a part of a value, so each call
				// has its own connection.
				DisableKeepAlives: true,
			},
		},
	}
	if p.authMount == "" {
		p.authMount = defaultAuthMount
	}
	for _, m := range spec.KVMounts {
		path := strings.Trim(m.Path, "/")
		if path == "" {
			return nil, errors.New("a mount of kvMounts has no path")
		}
		if m.Version != 1 && m.Version != 2 {
			return nil, fmt.Errorf("the mount %s has the version %d, and only 1 and 2 exist", path, m.Version)
		}
		p.mounts = append(p.mounts, mount{path: path, version: m.Version})
	}
	return p, nil
}

// blockType is a PEM type that an error can show.
var blockType = regexp.MustCompile(`^[A-Z0-9 ]{1,40}$`)

// Certificates returns the certificates of a caBundle and no other byte of it. A
// block of another type is an error, because it can be a private key. The error
// names the type and holds no byte of the block.
func Certificates(bundle string) (string, error) {
	var out bytes.Buffer
	blocks := 0
	for rest := []byte(bundle); ; blocks++ {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			name := "of an unknown type"
			if blockType.MatchString(block.Type) {
				name = block.Type
			}
			return "", fmt.Errorf("caBundle holds a PEM block %s, and only CERTIFICATE is allowed", name)
		}
		// The pool of crypto/x509 also leaves out a certificate that it cannot read.
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			continue
		}
		if err := pem.Encode(&out, &pem.Block{Type: block.Type, Bytes: block.Bytes}); err != nil {
			return "", errors.New("caBundle is not readable")
		}
	}
	if strings.Count(bundle, "-----BEGIN") != blocks {
		return "", errors.New("caBundle holds a PEM block that is not complete")
	}
	if out.Len() == 0 {
		return "", errors.New("caBundle holds no PEM certificate")
	}
	return out.String(), nil
}

// baseURL tests the parts of the address that the rule of the CRD does not
// test: the form of the host and the number of the port.
func baseURL(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", errors.New("the address is not a URL with a valid host")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("the address needs the scheme https or http")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("the address has a part after the port, or a user part")
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && len(validation.IsDNS1123Subdomain(strings.ToLower(host))) > 0 {
		return "", fmt.Errorf("the address has the host %q, which is no host name and no IP address", host)
	}
	if raw := u.Port(); raw != "" {
		if n, err := strconv.Atoi(raw); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("the address has the port %s, which is not from 1 to 65535", raw)
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

// Validate refuses a role or a path that no request can hold, and a path
// outside each mount. It makes no network call.
func (p *Provider) Validate(role, path string) error {
	if !validRole(role) || !validPath(path) {
		return secrets.NewError(secrets.ReasonInvalidReference)
	}
	if _, _, ok := p.mountOf(path); !ok {
		return secrets.NewError(secrets.ReasonInvalidReference)
	}
	return nil
}

func validRole(role string) bool {
	return role != "" && len(role) <= maxRoleBytes && utf8.ValidString(role) && !strings.ContainsFunc(role, unicode.IsControl)
}

func validPath(path string) bool {
	if !utf8.ValidString(path) || strings.ContainsAny(path, "?#%") || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// mountOf returns the longest mount that path starts with, and the rest of path.
func (p *Provider) mountOf(path string) (m mount, rest string, ok bool) {
	for _, candidate := range p.mounts {
		r, found := strings.CutPrefix(path, candidate.path+"/")
		if found && r != "" && len(candidate.path) > len(m.path) {
			m, rest, ok = candidate, r, true
		}
	}
	return m, rest, ok
}

// answer is one HTTP answer of the engine. Its body can hold a value.
type answer struct {
	status int
	body   []byte
}

// call sends one request. The error is one of the transport.
func (p *Provider) call(ctx context.Context, method, path string, header http.Header, body any) (answer, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, reader)
	if err != nil {
		return answer{}, err
	}
	if header != nil {
		req.Header = header
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	out := answer{status: resp.StatusCode}
	out.body, err = io.ReadAll(io.LimitReader(resp.Body, secrets.MaxEngineBody+1))
	if err != nil {
		return answer{}, errAnswerCut
	}
	return out, nil
}

// errAnswerCut is an answer that ended before its last byte. The engine got the
// request, so nobody repeats it.
var errAnswerCut = errors.New("the answer ended early")

// header returns the headers of a call for a secret.
func (p *Provider) header(token string) http.Header {
	h := http.Header{}
	if p.namespace != "" {
		h.Set(namespaceHeader, p.namespace)
	}
	if token != "" {
		h.Set(tokenHeader, token)
	}
	return h
}

// health is the part of the health body that Varroa reads.
type health struct {
	Initialized *bool `json:"initialized"`
	Sealed      *bool `json:"sealed"`
}

func (p *Provider) health(ctx context.Context) (answer, health, error) {
	a, err := p.call(ctx, http.MethodGet, "/v1/sys/health?standbyok=true&perfstandbyok=true", nil, nil)
	if err != nil {
		return a, health{}, err
	}
	return a, healthOf(a.body), nil
}

// healthOf returns an empty health for a body that is not the JSON of an engine
// or that is too large. The decoder keeps the fields before a wrong one, so a
// failed decode must not give its result.
func healthOf(body []byte) health {
	var h health
	if len(body) > secrets.MaxEngineBody || json.Unmarshal(body, &h) != nil {
		return health{}
	}
	return h
}

// Check asks for the health of the engine with no identity.
func (p *Provider) Check(ctx context.Context) error {
	a, h, err := p.health(ctx)
	switch {
	case err != nil:
		return checkFailure(err)
	case h.Initialized != nil && !*h.Initialized:
		return &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable), Cause: "The engine is not initialized."}
	case h.Sealed != nil && *h.Sealed:
		return &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineLocked), Cause: "The health check says that the engine is sealed."}
	case a.status == http.StatusOK && h.Initialized != nil && h.Sealed != nil:
		return nil
	case a.status == http.StatusOK:
		return &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable), Cause: "The answer of the address is not the answer of an engine."}
	default:
		return &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable), Cause: fmt.Sprintf("The health check answers with the status %d.", a.status)}
	}
}

// Login gets one session for a role.
func (p *Provider) Login(ctx context.Context, t secrets.Token, role string) (secrets.Session, error) {
	a, err := p.call(ctx, http.MethodPost, "/v1/auth/"+escape(p.authMount)+"/login", p.header(""),
		map[string]string{"role": role, "jwt": t.Raw()})
	if err != nil {
		return nil, transportError(err)
	}
	if a.status != http.StatusOK {
		return nil, p.refusal(ctx, a, loginRefusal)
	}
	var body struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(a.body, &body); err != nil || body.Auth.ClientToken == "" {
		return nil, secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	return &session{provider: p, token: secrets.NewValue([]byte(body.Auth.ClientToken))}, nil
}

// session holds the token of the engine as a Value, so no printed form shows it.
type session struct {
	provider *Provider
	token    secrets.Value
}

// Read gets the newest version of the secret at path.
func (s *session) Read(ctx context.Context, path string, fields []string) (secrets.Secret, error) {
	p := s.provider
	m, rest, ok := p.mountOf(path)
	if !ok || !validPath(path) {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonInvalidReference)
	}
	prefix := "/v1/" + escape(m.path) + "/"
	if m.version == 2 {
		prefix += "data/"
	}
	a, err := p.call(ctx, http.MethodGet, prefix+escape(rest), p.header(string(s.token.Reveal())), nil)
	if err != nil {
		return secrets.Secret{}, transportError(err)
	}
	if a.status != http.StatusOK {
		return secrets.Secret{}, p.refusal(ctx, a, readRefusal)
	}
	if len(a.body) > secrets.MaxEngineBody {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonTooLarge)
	}
	data, err := secretData(a.body, m.version)
	if err != nil {
		return secrets.Secret{}, err
	}
	out := secrets.Secret{Fields: make(map[string]secrets.Value, len(fields))}
	for _, f := range fields {
		value, ok := fieldText(data[f])
		if !ok {
			missing := secrets.NewError(secrets.ReasonFieldMissing)
			missing.Field = f
			return secrets.Secret{}, missing
		}
		if len(value) > secrets.MaxFieldBytes {
			return secrets.Secret{}, secrets.NewError(secrets.ReasonTooLarge)
		}
		out.Fields[f] = secrets.NewValue(value)
	}
	return out, nil
}

// Close ends the session at the engine. A role can leave out this right, so the
// answer has no meaning.
func (s *session) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_, _ = s.provider.call(ctx, http.MethodPost, "/v1/auth/token/revoke-self", s.provider.header(string(s.token.Reveal())), nil)
}

// secretData returns the fields of an answer. Version 1 of the key-value engine
// answers a lease time with no lease id, so only the id shows a lease.
func secretData(body []byte, version int32) (map[string]json.RawMessage, error) {
	var outer struct {
		LeaseID string                     `json:"lease_id"`
		Data    map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &outer); err != nil {
		return nil, secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	if outer.LeaseID != "" {
		return nil, secrets.NewError(secrets.ReasonLeaseUnsupported)
	}
	data := outer.Data
	if version == 2 {
		data = nil
		if raw := outer.Data["data"]; raw != nil {
			if err := json.Unmarshal(raw, &data); err != nil {
				return nil, secrets.NewError(secrets.ReasonEngineUnreachable)
			}
		}
	}
	if data == nil {
		return nil, secrets.NewError(secrets.ReasonNotFound)
	}
	return data, nil
}

// fieldText returns the text of a string, and the JSON text of each other type.
// An absent field and null give false.
func fieldText(raw json.RawMessage) ([]byte, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	if raw[0] != '"' {
		return raw, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, false
	}
	return []byte(s), true
}

// escape encodes each segment of a path.
func escape(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}
