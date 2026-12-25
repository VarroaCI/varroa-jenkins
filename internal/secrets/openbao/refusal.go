package openbao

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// refusal returns the error of an answer that is not 200. The status gives the
// reason. other gives the error of a 4xx answer.
func (p *Provider) refusal(ctx context.Context, a answer, other func(answer) *secrets.Error) error {
	switch {
	case a.status == http.StatusServiceUnavailable:
		if _, h, err := p.health(ctx); err == nil && h.Sealed != nil && *h.Sealed {
			return secrets.NewError(secrets.ReasonEngineLocked)
		}
		return secrets.NewError(secrets.ReasonEngineUnreachable)
	case a.status == http.StatusTooManyRequests, a.status < 400, a.status >= 500:
		return secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	return other(a)
}

func readRefusal(a answer) *secrets.Error {
	if a.status == http.StatusNotFound {
		return secrets.NewError(secrets.ReasonNotFound)
	}
	return secrets.NewError(secrets.ReasonReadRefused)
}

func loginRefusal(a answer) *secrets.Error {
	e := secrets.NewError(secrets.ReasonLoginRefused)
	if a.status == http.StatusBadRequest {
		var body struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(a.body, &body)
		e.Claim = claimOf(strings.Join(body.Errors, "\n"))
	}
	return e
}

// quotedClaim finds the claim in a text such as: claim "fork" does not match
// any associated bound claim values.
var quotedClaim = regexp.MustCompile(`claim "([a-z_]{1,64})"`)

// claimWords maps a part of a text of the engine to a word of the closed list.
// The first match wins.
var claimWords = []struct{ part, claim string }{
	{"(aud)", "aud"},
	{"audience", "aud"},
	{"(iss)", "iss"},
	{"issuer", "iss"},
	{"(exp)", secrets.ClaimTime},
	{"(nbf)", secrets.ClaimTime},
	{"(iat)", secrets.ClaimTime},
	{"expired", secrets.ClaimTime},
	{"signature", secrets.ClaimSignature},
	{"role ", secrets.ClaimRole},
}

// claimOf returns the name that a refusal shows. It never returns a text that
// is not in the closed list.
func claimOf(text string) string {
	if m := quotedClaim.FindStringSubmatch(text); m != nil {
		return secrets.KnownClaim(m[1])
	}
	for _, w := range claimWords {
		if strings.Contains(text, w.part) {
			return w.claim
		}
	}
	return ""
}

// transportError returns the error of a request with no answer. A connection
// that failed is safe to try again. A certificate that is wrong stays wrong, and
// a time that ended is spent.
func transportError(err error) error {
	unreachable := secrets.NewError(secrets.ReasonEngineUnreachable)
	if errors.Is(err, errAnswerCut) || isTimeout(err) || tlsCause(err) != "" {
		return unreachable
	}
	return fmt.Errorf("%w (%w)", unreachable, secrets.ErrNoAnswer)
}

// checkFailure names the cause for the administrator. It uses its own words,
// because an error of net/http can quote the answer of the server.
func checkFailure(err error) error {
	out := &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable)}
	var dns *net.DNSError
	switch cause := tlsCause(err); {
	case cause != "":
		out.TLS = true
		out.Cause = cause
	case isTimeout(err):
		out.Cause = "No answer came in time."
	case errors.As(err, &dns):
		out.Cause = "The host name of the address has no IP address."
	default:
		out.Cause = "The connection failed."
	}
	return out
}

func isTimeout(err error) bool {
	var n net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (errors.As(err, &n) && n.Timeout())
}

// tlsCause returns the cause of a TLS error, or "" for another error.
func tlsCause(err error) string {
	var (
		authority x509.UnknownAuthorityError
		host      x509.HostnameError
		invalid   x509.CertificateInvalidError
		verify    *tls.CertificateVerificationError
		record    tls.RecordHeaderError
		alert     tls.AlertError
	)
	switch {
	case errors.As(err, &authority):
		return "No trusted authority signs the certificate of the engine."
	case errors.As(err, &host):
		return "The certificate of the engine is not for the host of the address."
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "The certificate of the engine is expired, or its time did not start."
	case errors.As(err, &invalid), errors.As(err, &verify):
		return "The certificate of the engine is not valid."
	// net/http replaces the record error with a plain text.
	case errors.As(err, &record), strings.Contains(err.Error(), "server gave HTTP response to HTTPS client"):
		return "The port of the address does not use TLS."
	case errors.As(err, &alert):
		return "The engine refused the TLS handshake."
	}
	return ""
}
