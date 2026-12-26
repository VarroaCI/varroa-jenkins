// Package tokenreply answers the token requests of the operator. It decides
// from the session row and its snapshot what one audience of a run may get. A
// reply names a Secret or a declaration, and never holds its value.
package tokenreply

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/token"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// queueGroup lets one replica of the runner answer each request.
	queueGroup = "agent-task-token"
	// concurrency limits the requests that one replica answers at a time. One
	// slow read must not use the time limit of the requests behind it.
	concurrency = 16
	// readTimeout is less than tokenapi.RequestTimeout, so the runner answers
	// before the operator stops the wait.
	readTimeout = 1500 * time.Millisecond

	// expiresIn is less than token.Lifetime, so the gateway asks again while its
	// token is still good.
	expiresIn = 10 * time.Minute
)

// Sessions reads one session row.
type Sessions interface {
	GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error)
}

// Cache is the view of the present Tenant objects.
type Cache interface {
	Snapshot() accept.Input
	Synced() bool
}

// Responder answers token requests.
type Responder struct {
	Sessions Sessions
	Cache    Cache
	// Key signs the session tokens.
	Key    []byte
	Now    func() time.Time
	Logger *slog.Logger
}

// Run serves the token subject until ctx ends.
func (r *Responder) Run(ctx context.Context, conn *bus.Conn) error {
	sub, err := conn.ServeRequestsConcurrently(bus.AgentTasksTokenSubject, queueGroup, concurrency, func(data []byte) []byte {
		return r.handle(ctx, data)
	})
	if err != nil {
		return err
	}
	<-ctx.Done()
	return sub.Unsubscribe()
}

func (r *Responder) handle(ctx context.Context, data []byte) []byte {
	var req tokenapi.Request
	reply := tokenapi.Reply{Code: tokenapi.CodeNotRunning}
	if err := json.Unmarshal(data, &req); err != nil {
		r.Logger.Warn("agent task token request does not decode")
	} else {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		reply = r.answer(ctx, req)
	}
	out, err := json.Marshal(reply)
	if err != nil {
		// The reply holds only strings and numbers.
		return nil
	}
	return out
}

// answer decides one request. An error of a read is CodeUnavailable and no
// refusal.
func (r *Responder) answer(ctx context.Context, req tokenapi.Request) tokenapi.Reply {
	refuse := func(code string) tokenapi.Reply { return tokenapi.Reply{Code: code} }
	log := r.Logger.With("run", req.RunID, "audience", req.Audience)

	id, err := uuid.Parse(req.RunID)
	if err != nil {
		return refuse(tokenapi.CodeNotRunning)
	}
	sess, err := r.Sessions.GetSession(ctx, id)
	if errors.Is(err, agentstore.ErrNotFound) {
		return refuse(tokenapi.CodeNotRunning)
	}
	if err != nil {
		log.Warn("agent task token: read the run", "error", err)
		return refuse(tokenapi.CodeUnavailable)
	}
	if sess.Kind != agent.KindAgentTask || sess.State != agent.StateRunning {
		return refuse(tokenapi.CodeNotRunning)
	}
	snap, err := snapshot.Read(sess)
	if err != nil {
		log.Warn("agent task token: read the snapshot", "error", err)
		return refuse(tokenapi.CodeNotRunning)
	}
	if snap.Cluster == "" || snap.Cluster != req.Cluster {
		return refuse(tokenapi.CodeNotRunning)
	}
	if !r.Cache.Synced() {
		return refuse(tokenapi.CodeUnavailable)
	}
	tenant := tenantNamed(r.Cache.Snapshot(), snap.Tenant)
	if !snapshot.SameTenant(snap, tenant) {
		return refuse(tokenapi.CodeNotRunning)
	}

	reply := tokenapi.Reply{OK: true, Tenant: snap.Tenant, TenantUID: snap.TenantUID}
	switch req.Audience {
	case tokenapi.AudienceVarroa:
		raw, _, err := token.Mint(r.Key, sess.Principal, snap.Task.UID, sess.ID, r.Now())
		if err != nil {
			log.Error("agent task token: mint", "error", err)
			return refuse(tokenapi.CodeUnavailable)
		}
		reply.SessionToken, reply.ExpiresIn = raw, int(expiresIn/time.Second)
		return reply
	case tokenapi.AudienceWorkspace:
		if snap.Workspace == nil {
			return refuse(tokenapi.CodeUnknownAudience)
		}
		reply.Repository = snap.Workspace.Repository
		return reply
	}
	for i, entry := range snap.Reach {
		if req.Audience != tokenapi.AudienceReach(i) {
			continue
		}
		if entry.Credential == nil || entry.Passthrough || (snap.Fork && !entry.AllowForks) {
			break
		}
		switch c := entry.Credential; {
		case c.EngineCredential != "":
			reply.Reach = &tokenapi.ReachRef{Host: entry.Host, Declaration: c.EngineCredential, Task: snap.Task.Name, Fork: snap.Fork}
		case c.SecretRef != nil:
			if tenant.Spec.Pipelines != nil {
				reply.AgentNamespace = tenant.Spec.Pipelines.AgentNamespace
			}
			reply.Reach = &tokenapi.ReachRef{SecretName: c.SecretRef.Name, Key: c.SecretRef.Key, Host: entry.Host}
		default:
			return refuse(tokenapi.CodeUnknownAudience)
		}
		return reply
	}
	return refuse(tokenapi.CodeUnknownAudience)
}

// tenantNamed returns the present Tenant object of a name, or nil.
func tenantNamed(in accept.Input, name string) *v1alpha1.Tenant {
	for i := range in.Tenants {
		if in.Tenants[i].Name == name {
			return &in.Tenants[i]
		}
	}
	return nil
}
