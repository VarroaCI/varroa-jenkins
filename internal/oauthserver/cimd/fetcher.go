// Package cimd fetches and checks the Client ID Metadata Document of a
// client ID that is an https URL. It imports internal/oauthserver/redirect
// and internal/oauthserver/store, never internal/oauthserver, which imports
// it.
package cimd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/redirect"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

const (
	// maxURLLen is the longest client ID URL, in bytes.
	maxURLLen = 2048
	// maxBody is the largest document body, in bytes.
	maxBody = 16 << 10
	// maxHeaderBytes bounds the answer headers of a fetch.
	maxHeaderBytes = 32 << 10
	// fetchTimeout bounds one fetch in total: the wait for a slot, the dial,
	// the TLS handshake, the headers, and the body.
	fetchTimeout = 5 * time.Second
	// maxRunning is the most fetches at once on one replica, and maxWaiting
	// the most fetches that wait for a slot.
	maxRunning = 8
	maxWaiting = 32
	// maxDocuments is the size of the document cache of one replica.
	maxDocuments = 1000
	// fetchesPerMinute is the most new fetches a minute on one replica, with
	// a burst of the same size. The token and revoke routes look up a client
	// with no rate limit of their own. Without this limit, any caller sets
	// the rate at which a replica sends requests to public hosts.
	fetchesPerMinute = 60
	// maxRedirectURIs and maxClientName are the limits of D13.
	maxRedirectURIs = 10
	maxClientName   = 100
)

// The grant types that a document can declare.
var knownGrantTypes = []string{"authorization_code", "refresh_token"}

// authority is the host and port part of a valid client ID URL: a DNS host
// name and port 443 or no port. It holds no userinfo, no IP literal in
// brackets, and no percent escape.
var authority = regexp.MustCompile(`^[A-Za-z0-9.-]+(:443)?$`)

// dnsLabel is one label of a DNS host name, in lower case.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Option changes a Fetcher.
type Option func(*Fetcher)

// WithTransport sends each fetch through rt in place of the guarded
// transport. It exists for tests only: the dial guard refuses the loopback
// address of a test server.
func WithTransport(rt http.RoundTripper) Option {
	return func(f *Fetcher) { f.client.Transport = rt }
}

// Fetcher gets the metadata document of a client ID URL. It keeps a cache
// for each replica and shares one fetch among concurrent lookups of one URL.
type Fetcher struct {
	allowedHosts []string
	extraSchemes []string
	client       *http.Client
	flights      singleflight.Group
	slots        chan struct{}
	limit        *rate.Limiter
	cache        *cache
	timeout      time.Duration
	now          func() time.Time

	mu      sync.Mutex
	waiting int
}

// New makes a Fetcher. allowedHosts, when not empty, lists the only host
// names that a client ID URL may name. deniedCIDRs adds ranges to the deny
// list of the dial guard. extraSchemes are the custom redirect URI schemes.
// The transport uses no proxy and follows no redirect.
func New(allowedHosts []string, deniedCIDRs []netip.Prefix, extraSchemes []string, opts ...Option) *Fetcher {
	f := &Fetcher{
		extraSchemes: slices.Clone(extraSchemes),
		slots:        make(chan struct{}, maxRunning),
		limit:        rate.NewLimiter(rate.Limit(fetchesPerMinute)/60, fetchesPerMinute),
		cache:        newCache(maxDocuments),
		timeout:      fetchTimeout,
		now:          time.Now,
	}
	for _, h := range allowedHosts {
		f.allowedHosts = append(f.allowedHosts, strings.ToLower(h))
	}
	f.client = &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            newGuard(deniedCIDRs).dialer(nil),
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: maxHeaderBytes,
			TLSHandshakeTimeout:    fetchTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, o := range opts {
		o(f)
	}
	return f
}

// Fetch gives the client of a client ID URL. A URL that fails the rules,
// a failed fetch, and a document that fails the rules give an error, and the
// caller treats the client as unknown. A fetch refused for load or for the
// fetch rate gives an error that wraps store.ErrFetchBusy. Each answer is a
// new copy.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*store.ClientInfo, error) {
	host, err := f.validURL(rawURL)
	if err != nil {
		return nil, err
	}
	if e, ok := f.cache.get(rawURL, f.now()); ok {
		return e.answer()
	}
	ch := f.flights.DoChan(rawURL, func() (any, error) {
		return f.fetch(ctx, rawURL, host)
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return cloneInfo(r.Val.(*store.ClientInfo)), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetch runs once for each flight. Only a flight that finds no cache entry
// takes a token of the fetch rate, so a cache hit and a lookup that joins a
// running flight take none. Over the rate it refuses with
// store.ErrFetchBusy, sends no request, and makes no cache entry. The
// deadline starts before the slot wait, so the wait and the fetch share the
// 5 seconds. The flight does not end when the caller that started it goes
// away.
func (f *Fetcher) fetch(ctx context.Context, rawURL, host string) (*store.ClientInfo, error) {
	now := f.now()
	if e, ok := f.cache.get(rawURL, now); ok {
		return e.answer()
	}
	if !f.limit.AllowN(now, 1) {
		return nil, fmt.Errorf("cimd: fetch rate: %w", store.ErrFetchBusy)
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.timeout)
	defer cancel()
	release, err := f.acquire(fctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := fctx.Err(); err != nil {
		// The deadline passed during the slot wait. No request ran, so no cache entry is made.
		return nil, fmt.Errorf("cimd: no fetch slot: %w", err)
	}
	info, life, err := f.get(fctx, rawURL, host)
	if err != nil {
		f.cache.put(rawURL, nil, err, f.now().Add(failureLife))
		return nil, err
	}
	f.cache.put(rawURL, info, nil, f.now().Add(life))
	return cloneInfo(info), nil
}

// acquire takes one of the fetch slots. With every slot in use and
// maxWaiting fetches in the wait, it refuses at once with
// store.ErrFetchBusy. A wait that outlives ctx fails.
func (f *Fetcher) acquire(ctx context.Context) (func(), error) {
	release := func() { <-f.slots }
	select {
	case f.slots <- struct{}{}:
		return release, nil
	default:
	}
	f.mu.Lock()
	if f.waiting >= maxWaiting {
		f.mu.Unlock()
		return nil, fmt.Errorf("cimd: %w", store.ErrFetchBusy)
	}
	f.waiting++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.waiting--
		f.mu.Unlock()
	}()
	select {
	case f.slots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("cimd: no fetch slot: %w", ctx.Err())
	}
}

// get sends the request and checks the answer: status 200, a JSON content
// type, a body of at most 16 KiB, and a valid document. It also gives the
// cache life of the document.
func (f *Fetcher) get(ctx context.Context, rawURL, host string) (*store.ClientInfo, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("cimd: request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cimd: fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("cimd: status %d", resp.StatusCode)
	}
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return nil, 0, errors.New("cimd: the content type is not application/json")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, 0, fmt.Errorf("cimd: body: %w", err)
	}
	if len(body) > maxBody {
		return nil, 0, errors.New("cimd: the body is larger than 16 KiB")
	}
	info, err := validDocument(rawURL, host, body, f.extraSchemes)
	if err != nil {
		return nil, 0, err
	}
	return info, cacheLife(resp.Header), nil
}

// validURL checks a client ID URL (D14) and gives its host name in lower
// case: https; a DNS host name, not an IP literal; port 443 or no port; a
// path other than "/"; no fragment, userinfo, "." segment, or ".." segment;
// at most 2048 bytes; and a host of allowedHosts when that list is not
// empty.
func (f *Fetcher) validURL(raw string) (string, error) {
	if len(raw) > maxURLLen {
		return "", errors.New("cimd: the URL is longer than 2048 bytes")
	}
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		return "", errors.New("cimd: the URL is not https")
	}
	auth := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		auth = rest[:i]
	}
	if !authority.MatchString(auth) {
		return "", errors.New("cimd: the URL needs a DNS host name and port 443 or no port")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("cimd: %w", err)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") || u.User != nil {
		return "", errors.New("cimd: the URL holds a fragment or userinfo")
	}
	if u.Path == "" || u.Path == "/" {
		return "", errors.New("cimd: the URL needs a path other than /")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return "", errors.New("cimd: the URL path holds a dot segment")
		}
	}
	host := strings.ToLower(u.Hostname())
	if !dnsName(host) {
		return "", errors.New("cimd: the URL host is not a DNS host name")
	}
	if len(f.allowedHosts) > 0 && !slices.Contains(f.allowedHosts, host) {
		return "", errors.New("cimd: the URL host is not an allowed host")
	}
	return host, nil
}

// dnsName reports whether host is a DNS host name: labels of letters,
// digits, and hyphens, at most 253 bytes, and a last label that is not all
// digits. So an IPv4 address in any form is not a DNS host name.
func dnsName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	labels := strings.Split(host, ".")
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return false
		}
	}
	last := labels[len(labels)-1]
	return strings.ContainsFunc(last, func(r rune) bool { return r < '0' || r > '9' })
}

// document holds the fields of a metadata document that the fetcher reads.
// It ignores each other field.
type document struct {
	ClientID                *string  `json:"client_id"`
	ClientName              *string  `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod *string  `json:"token_endpoint_auth_method"`
}

// validDocument checks a document (D14) and gives its client. client_id
// equals the URL byte for byte; neither side is normalized.
func validDocument(rawURL, host string, body []byte, extraSchemes []string) (*store.ClientInfo, error) {
	if t := bytes.TrimLeft(body, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, errors.New("cimd: the document is not a JSON object")
	}
	var doc document
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("cimd: the document is not a JSON object: %w", err)
	}
	if doc.ClientID == nil || *doc.ClientID != rawURL {
		return nil, errors.New("cimd: client_id does not equal the URL")
	}
	if doc.ClientName == nil || !validClientName(*doc.ClientName) {
		return nil, errors.New("cimd: client_name needs 1 to 100 characters and no control or format character")
	}
	if doc.ResponseTypes != nil && !slices.Equal(doc.ResponseTypes, []string{"code"}) {
		return nil, errors.New(`cimd: response_types must be absent or ["code"]`)
	}
	grantTypes, ok := declaredGrantTypes(doc.GrantTypes)
	if !ok {
		return nil, errors.New("cimd: grant_types must hold authorization_code, and may hold refresh_token")
	}
	if n := len(doc.RedirectURIs); n == 0 || n > maxRedirectURIs {
		return nil, errors.New("cimd: redirect_uris needs 1 to 10 URIs")
	}
	for _, u := range doc.RedirectURIs {
		if err := redirect.Check(u, extraSchemes); err != nil {
			return nil, fmt.Errorf("cimd: %w", err)
		}
	}
	if m := doc.TokenEndpointAuthMethod; m != nil && *m != "none" {
		return nil, errors.New("cimd: token_endpoint_auth_method must be absent or none")
	}
	return &store.ClientInfo{
		ID:           rawURL,
		Name:         *doc.ClientName,
		Kind:         "metadataDocument",
		Verified:     true,
		IDHost:       host,
		RedirectURIs: slices.Clone(doc.RedirectURIs),
		GrantTypes:   grantTypes,
	}, nil
}

// declaredGrantTypes reads grant_types. An absent or empty list means
// authorization_code only. A value that the server does not have is ignored,
// because one document serves every authorization server. A repeated value is
// kept once.
func declaredGrantTypes(in []string) ([]string, bool) {
	if len(in) == 0 {
		return []string{knownGrantTypes[0]}, true
	}
	out := make([]string, 0, len(in))
	for _, gt := range in {
		if slices.Contains(knownGrantTypes, gt) && !slices.Contains(out, gt) {
			out = append(out, gt)
		}
	}
	// Only a client with the code grant can sign in, so a list without it is refused.
	if !slices.Contains(out, knownGrantTypes[0]) {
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

// cloneInfo gives a copy of info that shares no slice with it.
func cloneInfo(info *store.ClientInfo) *store.ClientInfo {
	out := *info
	out.RedirectURIs = slices.Clone(info.RedirectURIs)
	out.GrantTypes = slices.Clone(info.GrantTypes)
	return &out
}
