package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/go-jose/go-jose/v4"
)

// issuerPath is the end of the path of each issuer. The BFF serves the two
// documents only there. Another path can name the documents of a sign-in issuer,
// and the engine would then trust its keys.
const issuerPath = "/api/v1/identity"

// The two documents below the issuer.
const (
	DiscoveryPath = "/.well-known/openid-configuration"
	JWKSPath      = "/jwks.json"
)

type discoveryDocument struct {
	Issuer        string   `json:"issuer"`
	JWKSURI       string   `json:"jwks_uri"`
	ResponseTypes []string `json:"response_types_supported"`
	SubjectTypes  []string `json:"subject_types_supported"`
	SigningAlgs   []string `json:"id_token_signing_alg_values_supported"`
}

// Discovery returns the OpenID configuration of the issuer.
func Discovery(issuer string) ([]byte, error) {
	if err := ValidateIssuer(issuer); err != nil {
		return nil, err
	}
	return json.Marshal(discoveryDocument{
		Issuer:        issuer,
		JWKSURI:       issuer + JWKSPath,
		ResponseTypes: []string{"id_token"},
		SubjectTypes:  []string{"public"},
		SigningAlgs:   []string{string(jose.RS256)},
	})
}

// JWKS returns the JSON Web Key Set of the keys.
func JWKS(keys []PublicKey) ([]byte, error) {
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{}}
	for _, k := range keys {
		public, err := parsePublic([]byte(k.PEM))
		if err != nil {
			return nil, fmt.Errorf("key %s: %w", k.KID, err)
		}
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: public, KeyID: k.KID, Algorithm: string(jose.RS256), Use: "sig"})
	}
	return json.Marshal(set)
}

// ValidateIssuer accepts an absolute http or https URL with no user part, query,
// fragment, or final slash. Its path ends with /api/v1/identity. An engine
// compares the issuer as text.
func ValidateIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	switch {
	case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "":
		return errors.New("the issuer is no absolute http or https URL")
	case u.User != nil:
		return errors.New("the issuer has a user part")
	case strings.Contains(issuer, "?"):
		return errors.New("the issuer has a query")
	case strings.Contains(issuer, "#"):
		return errors.New("the issuer has a fragment")
	case strings.HasSuffix(issuer, "/"):
		return errors.New("the issuer ends with a slash")
	case !strings.HasSuffix(u.EscapedPath(), issuerPath):
		return errors.New("the path of the issuer does not end with " + issuerPath)
	}
	return nil
}
