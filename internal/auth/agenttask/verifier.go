// Package agenttask verifies the session token of an agent task run. The
// verifier answers "not mine" for a token with another key id. A token with
// the key id must pass every check below, or the request is refused.
package agenttask

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	tasktoken "github.com/varroaci/varroa-jenkins/internal/agenttask/token"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	agentaccept "github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
)

// Sessions reads one session row.
type Sessions interface {
	GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error)
}

// Cache is the view of the present AgentTask and Tenant objects.
type Cache interface {
	Snapshot() accept.Input
	Synced() bool
}

// Verifier checks the session tokens of agent task runs.
type Verifier struct {
	key      *token.KeyFile
	sessions Sessions
	cache    Cache
	now      func() time.Time
}

// NewVerifier reads the key at start. A missing or short key fails here.
func NewVerifier(keyPath string, sessions Sessions, cache Cache) (*Verifier, error) {
	key, err := token.OpenKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	return &Verifier{key: key, sessions: sessions, cache: cache, now: time.Now}, nil
}

// Verify returns the claims of a session token and its run id. The matched
// result is false when the token has another key id. An error with matched true
// refuses the token, except an error that wraps auth.ErrUnavailable.
func (v *Verifier) Verify(r *http.Request, raw string) (claims *auth.Claims, sessionID string, matched bool, err error) {
	if kid, ok := token.PeekKeyID(raw); !ok || kid != tasktoken.KeyID {
		return nil, "", false, nil
	}
	c, err := v.check(r, raw)
	if err != nil {
		return nil, "", true, err
	}
	return &auth.Claims{Subject: c.Sub, PreferredUsername: c.Sub, Name: c.Sub}, c.SID, true, nil
}

// check runs every rule in order. The first failed rule is the error.
func (v *Verifier) check(r *http.Request, raw string) (token.Claims, error) {
	c, err := v.key.Verify(raw, tasktoken.KeyID, v.now(), tasktoken.Lifetime)
	if err != nil {
		return c, err
	}
	if c.Aud != tasktoken.Audience || c.Iss != agentaccept.TokenIssuer {
		return c, errors.New("other audience or issuer")
	}
	if !accept.IsPrincipal(c.Sub) {
		return c, errors.New("subject is not an agent task")
	}
	sid, err := uuid.Parse(c.SID)
	if err != nil || sid.String() != c.SID {
		return c, errors.New("the session id is not valid")
	}
	if !pathAllowed(r.URL.Path, c.SID) {
		return c, errors.New("path not allowed for the token of this run")
	}
	return c, v.checkRun(r.Context(), c, sid)
}

// pathAllowed reports whether the token of a run is valid on a path: the MCP
// endpoint, and the report routes of the same run. A path that is not in its
// shortest form is refused, because a later cleaning step could leave the
// prefix.
func pathAllowed(p, sid string) bool {
	return p == agentaccept.MCPPath ||
		strings.HasPrefix(p, tasktoken.RunPathPrefix+sid+"/") && path.Clean(p) == p
}

// checkRun requires a running row of the subject, and the same task object and
// Tenant object as at the start of the run.
func (v *Verifier) checkRun(ctx context.Context, c token.Claims, sid uuid.UUID) error {
	sess, err := v.sessions.GetSession(ctx, sid)
	if errors.Is(err, agentstore.ErrNotFound) {
		return errors.New("unknown run")
	}
	if err != nil {
		return fmt.Errorf("%w: read the run: %w", auth.ErrUnavailable, err)
	}
	if sess.Kind != agent.KindAgentTask || sess.Principal != c.Sub {
		return errors.New("the session is not a run of the subject")
	}
	if sess.State != agent.StateRunning {
		return errors.New("the run is not running")
	}
	snap, err := snapshot.Read(sess)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	if !v.cache.Synced() {
		return fmt.Errorf("%w: the agent task cache is not synced", auth.ErrUnavailable)
	}
	in := v.cache.Snapshot()
	task, ok := accept.Resolve(in, snap.Tenant, snap.Task.Name)
	if !ok || task.UID == "" || task.UID != snap.Task.UID || string(task.UID) != c.UID || accept.Principal(task) != c.Sub {
		return errors.New("the task of the run is gone or not accepted")
	}
	if !snapshot.SameTenant(snap, accept.TenantOf(in, task)) {
		return errors.New("the Tenant of the run changed")
	}
	return nil
}
