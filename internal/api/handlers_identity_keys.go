package api

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// identityKeysPath is the path of the issuer. The authentication middleware
// names the two routes below it.
const identityKeysPath = "/identity"

var errNoIdentity = errors.New("no SecretsEngine object holds a key")

// handleIdentityDiscovery answers the OpenID configuration of the issuer that
// signs the identities for a secrets engine. It is not the issuer of a sign-in.
func (s *Server) handleIdentityDiscovery(w http.ResponseWriter, _ *http.Request) {
	var body []byte
	err := errNoIdentity
	if id := s.engineIdentity(); id != nil {
		body, err = identity.Discovery(id.Issuer)
	}
	s.writeIdentityDocument(w, body, err)
}

// handleIdentityJWKS answers the public keys of the identities.
func (s *Server) handleIdentityJWKS(w http.ResponseWriter, _ *http.Request) {
	var body []byte
	err := errNoIdentity
	if id := s.engineIdentity(); id != nil {
		keys := make([]identity.PublicKey, 0, len(id.Keys))
		for _, k := range id.Keys {
			keys = append(keys, identity.PublicKey{KID: k.KID, State: k.State, PEM: k.PublicKeyPEM})
		}
		body, err = identity.JWKS(keys)
	}
	s.writeIdentityDocument(w, body, err)
}

// writeIdentityDocument writes a public document. An engine can keep it for 300
// seconds. A failure has no cache time, and its text names no setting, because
// the caller has no session.
func (s *Server) writeIdentityDocument(w http.ResponseWriter, body []byte, err error) {
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "the identity keys are not published")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "max-age=300")
	_, _ = w.Write(body)
}

// engineIdentity returns the identity block of the oldest SecretsEngine object
// that has a key, or nil. The operator writes the same keys to each object.
func (s *Server) engineIdentity() *v1alpha1.SecretsEngineIdentity {
	if s.deps.SecretsEngines == nil {
		return nil
	}
	engines := slices.DeleteFunc(slices.Clone(s.deps.SecretsEngines()), func(e *v1alpha1.SecretsEngine) bool {
		return e.Status.Identity == nil || len(e.Status.Identity.Keys) == 0
	})
	if len(engines) == 0 {
		return nil
	}
	return slices.MinFunc(engines, func(a, b *v1alpha1.SecretsEngine) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), strings.Compare(a.Name, b.Name))
	}).Status.Identity
}
