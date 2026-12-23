// Package tenantagent verifies the session token of a Tenant agent. The verifier
// answers "not mine" for any token whose audience is not the Tenant agent
// audience. A token of that audience must pass every check below, or the
// request is refused.
package tenantagent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
)

// Objects gives the verifier the TenantAgent objects and the decision input.
// The BFF implements it from an informer cache, so a request costs no API
// call.
type Objects interface {
	// ByUID returns the TenantAgent object with the UID.
	ByUID(uid string) (*v1alpha1.TenantAgent, bool)
	// AcceptInput returns the state that accept.Decide reads.
	AcceptInput() accept.Input
}

// SessionPrincipal returns the principal that a session row names. It fails
// when the session does not exist.
type SessionPrincipal func(ctx context.Context, id uuid.UUID) (string, error)

// Verifier checks Tenant agent tokens against the mounted HMAC key.
type Verifier struct {
	key      *token.KeyFile
	objs     Objects
	sessions SessionPrincipal
	now      func() time.Time
}

// NewVerifier reads the key at start. A missing or short key fails here, so
// a broken mount stops the process before it serves a request.
func NewVerifier(keyPath string, objs Objects, sessions SessionPrincipal) (*Verifier, error) {
	key, err := token.OpenKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	return &Verifier{key: key, objs: objs, sessions: sessions, now: time.Now}, nil
}

// Verify returns the claims of a Tenant agent token and its session id. The
// matched result is false when the token is not a Tenant agent token. An error
// with matched true means the token is refused.
func (v *Verifier) Verify(r *http.Request, raw string) (*auth.Claims, string, bool, error) {
	if aud, ok := token.PeekAudience(raw); !ok || aud != accept.TokenAudience {
		return nil, "", false, nil
	}
	claims, sid, err := v.check(r, raw)
	if err != nil {
		return nil, "", true, err
	}
	return claims, sid, true, nil
}

// check runs every rule of a Tenant agent token in order. The first failed
// rule is the error.
func (v *Verifier) check(r *http.Request, raw string) (*auth.Claims, string, error) {
	c, err := v.key.Verify(raw, accept.TokenKeyID, v.now(), accept.TokenLifetime)
	if err != nil {
		return nil, "", err
	}
	if !accept.IsPrincipal(c.Sub) {
		return nil, "", errors.New("subject is not a tenant agent")
	}
	if err := v.checkObject(c); err != nil {
		return nil, "", err
	}
	if p := r.URL.Path; p != accept.MCPPath && !strings.HasPrefix(p, accept.MCPPath+"/") {
		return nil, "", errors.New("path not allowed for a tenant agent token")
	}
	sid, err := uuid.Parse(c.SID)
	if err != nil {
		return nil, "", fmt.Errorf("session id: %w", err)
	}
	if v.sessions == nil {
		return nil, "", errors.New("session lookup not configured")
	}
	principal, err := v.sessions(r.Context(), sid)
	if err != nil {
		return nil, "", fmt.Errorf("session: %w", err)
	}
	if principal != c.Sub {
		return nil, "", errors.New("session names another principal")
	}
	return &auth.Claims{Subject: c.Sub, PreferredUsername: c.Sub, Name: c.Sub}, c.SID, nil
}

// checkObject requires the TenantAgent named by uid to be the accepted, enabled
// agent whose principal equals the subject.
func (v *Verifier) checkObject(c token.Claims) error {
	ta, ok := v.objs.ByUID(c.UID)
	if !ok {
		return errors.New("unknown tenant agent")
	}
	if accept.Principal(ta) != c.Sub {
		return errors.New("subject does not match the tenant agent")
	}
	verdict := accept.Decide(v.objs.AcceptInput())[types.NamespacedName{Namespace: ta.Namespace, Name: ta.Name}]
	if !verdict.Accepted {
		return fmt.Errorf("tenant agent not accepted: %s", verdict.Reason)
	}
	if !accept.Enabled(ta) {
		return errors.New("tenant agent is disabled")
	}
	return nil
}
