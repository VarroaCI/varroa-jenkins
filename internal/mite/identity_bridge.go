package mite

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const (
	// identityMaxInFlight bounds the identity requests of one connection. A
	// mite has the same number of read slots, so it never sends more.
	identityMaxInFlight = 16
	// identityTimeout is the longest work on one identity request, with its
	// repeat. It stays below the 4 seconds that the mite waits.
	identityTimeout = identity.RequestTimeout
	// identityRetryDelay is the wait before the one repeat of a request that
	// no recorder received.
	identityRetryDelay = 250 * time.Millisecond
	// identityLogEvery is the shortest time between two log lines about slow
	// identities of one cell.
	identityLogEvery = time.Minute
)

// The results of the identity counter. A result never holds a tenant or a token.
const (
	identityResultSigned      = "signed"
	identityResultRefused     = "refused"
	identityResultUnavailable = "unavailable"
	identityResultFull        = "full"
)

// identityConn holds the identity requests of one connection. ctx ends with the
// stream, so a request never outlives the mite that waits for it.
type identityConn struct {
	ctx      context.Context
	cancel   context.CancelFunc
	inFlight int
}

// identityNote limits the log lines about slow identities of one cell.
type identityNote struct {
	loggedAt time.Time
	count    int
}

// cellTenantReader is an optional capability of a CellTenantResolver. known is
// false when the placement could not be read, and tenant is "" when the cell
// does not host the tenant of itemPath.
type cellTenantReader interface {
	readCellTenant(cluster, ns, cell, itemPath string) (tenant string, known bool)
}

// SetIdentityRelay turns the identity relay on. While it is off, each identity
// request gets IdentityUnavailable with no NATS request. Call it before the
// gateway serves.
func (h *BusHandler) SetIdentityRelay(on bool) { h.identityRelay = on }

// tryReserveIdentitySlot reserves one identity slot of this connection. It
// reports false when identityMaxInFlight requests already run.
func (h *BusHandler) tryReserveIdentitySlot(ns, name string, connToken int64) (context.Context, bool) {
	key := claimKey(ns, name, connToken)
	h.identityMu.Lock()
	defer h.identityMu.Unlock()
	c := h.identityConns[key]
	if c == nil {
		ctx, cancel := context.WithCancel(context.Background())
		c = &identityConn{ctx: ctx, cancel: cancel}
		if h.identityConns == nil {
			h.identityConns = make(map[string]*identityConn)
		}
		h.identityConns[key] = c
	}
	if c.inFlight >= identityMaxInFlight {
		return nil, false
	}
	c.inFlight++
	return c.ctx, true
}

// releaseIdentitySlot releases one slot of tryReserveIdentitySlot. A release
// after the end of the connection changes nothing.
func (h *BusHandler) releaseIdentitySlot(ns, name string, connToken int64) {
	h.identityMu.Lock()
	defer h.identityMu.Unlock()
	if c := h.identityConns[claimKey(ns, name, connToken)]; c != nil && c.inFlight > 0 {
		c.inFlight--
	}
}

// clearIdentitySlots ends each identity request of the connection and drops its
// counter.
func (h *BusHandler) clearIdentitySlots(ns, name string, connToken int64) {
	key := claimKey(ns, name, connToken)
	h.identityMu.Lock()
	defer h.identityMu.Unlock()
	if c := h.identityConns[key]; c != nil {
		c.cancel()
		delete(h.identityConns, key)
	}
}

// OnIdentityRequest has no certificate of a stream, so it refuses each request. The
// server calls OnStreamIdentityRequest instead.
func (h *BusHandler) OnIdentityRequest(name, ns string, connToken int64, req *mitev1.IdentityRequest, send Sender) {
	h.OnStreamIdentityRequest(name, ns, "", connToken, req, send)
}

// OnStreamIdentityRequest relays one identity request to the recorder.
// cellInstance is the instance of the stream's own certificate. The request runs
// in its own goroutine, so a slow recorder never blocks the read loop. A request
// with no instance is refused: the cached instance can be the one of another pod.
func (h *BusHandler) OnStreamIdentityRequest(name, ns, cellInstance string, connToken int64, req *mitev1.IdentityRequest, send Sender) {
	if !h.identityRelay {
		h.replyIdentity(ns, name, send, req, identity.Reply{Reason: identity.ReasonUnavailable})
		return
	}
	if cellInstance == "" {
		h.countIdentity(identityResultRefused)
		h.replyIdentity(ns, name, send, req, identity.Reply{Reason: identity.ReasonRefused})
		return
	}
	ctx, ok := h.tryReserveIdentitySlot(ns, name, connToken)
	if !ok {
		h.countIdentity(identityResultFull)
		h.noteSlowIdentity(ns, name)
		h.replyIdentity(ns, name, send, req, identity.Reply{Reason: identity.ReasonUnavailable})
		return
	}
	go func() {
		defer h.releaseIdentitySlot(ns, name, connToken)
		reply := h.askIdentity(ctx, ns, name, cellInstance, req)
		if ctx.Err() != nil {
			// The stream ended, so nobody waits for the reply.
			return
		}
		h.replyIdentity(ns, name, send, req, reply)
	}()
}

// askIdentity sets the facts that the mite cannot prove, and asks the recorder.
func (h *BusHandler) askIdentity(ctx context.Context, ns, name, cellInstance string, req *mitev1.IdentityRequest) identity.Reply {
	ctx, cancel := context.WithTimeout(ctx, h.identityWaitOrDefault())
	defer cancel()

	tenant, known := h.identityTenant(ns, name, req.ItemPath)
	if !known {
		h.countIdentity(identityResultUnavailable)
		return identity.Reply{Reason: identity.ReasonUnavailable}
	}
	if tenant == "" {
		h.countIdentity(identityResultRefused)
		return identity.Reply{Reason: identity.ReasonRefused}
	}
	data, err := json.Marshal(identity.Request{
		Subject: identity.Subject{
			Purpose:    identity.Purpose(req.Purpose),
			Tenant:     tenant,
			ItemPath:   req.ItemPath,
			Job:        req.Job,
			RefType:    req.RefType,
			Ref:        req.Ref,
			Fork:       req.Fork,
			Repository: req.Repository,
			Script:     req.Script,
			RunID:      req.RunId,
		},
		Namespace:    ns,
		Cell:         name,
		CellInstance: cellInstance,
	})
	if err != nil {
		h.countIdentity(identityResultUnavailable)
		return identity.Reply{Reason: identity.ReasonUnavailable}
	}
	reply, ok := h.requestIdentity(ctx, data)
	switch {
	case !ok:
		h.countIdentity(identityResultUnavailable)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			h.noteSlowIdentity(ns, name)
		}
		return identity.Reply{Reason: identity.ReasonUnavailable}
	case reply.Reason == identity.ReasonRefused:
		h.countIdentity(identityResultRefused)
	case reply.Reason != "":
		h.countIdentity(identityResultUnavailable)
	default:
		h.countIdentity(identityResultSigned)
	}
	return reply
}

// requestIdentity sends one request, and one more after identityRetryDelay when
// no recorder received the first.
func (h *BusHandler) requestIdentity(ctx context.Context, data []byte) (identity.Reply, bool) {
	subject := bus.LedgerIdentitySubject(h.cluster, bus.IdentityKindCell)
	msg, err := h.ledger.RequestWithContext(ctx, subject, data, h.identityWaitOrDefault())
	if bus.IsNoResponder(err) {
		timer := time.NewTimer(identityRetryDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return identity.Reply{}, false
		case <-timer.C:
		}
		msg, err = h.ledger.RequestWithContext(ctx, subject, data, h.identityWaitOrDefault())
	}
	if err != nil {
		return identity.Reply{}, false
	}
	reply, err := identity.DecodeReply(msg.Data)
	return reply, err == nil
}

// identityTenant returns the tenant of itemPath on this cell. A controller that
// is not a cell hosts no tenant.
func (h *BusHandler) identityTenant(ns, name, itemPath string) (tenant string, known bool) {
	resolver := h.resolver()
	if r, ok := resolver.(cellTenantReader); ok {
		return r.readCellTenant(h.cluster, ns, name, itemPath)
	}
	tenant, _ = resolver.ResolveJobTenant(h.cluster, ns, name, itemPath)
	if strings.Contains(tenant, "/") {
		return "", true
	}
	return tenant, true
}

// replyIdentity sends the reply to the mite. A log line of it never holds the
// message, because the message can hold a token.
func (h *BusHandler) replyIdentity(ns, name string, send Sender, req *mitev1.IdentityRequest, reply identity.Reply) {
	out := &mitev1.IdentityReply{RequestId: req.RequestId, Reason: reply.Reason}
	if reply.Reason == "" {
		if out.Token = reply.Token.Raw(); out.Token == "" {
			out.Reason = identity.ReasonUnavailable
		} else {
			out.ExpiresAtUnix = reply.Token.Expires().Unix()
		}
	}
	err := send(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_IdentityReply{IdentityReply: out}})
	if err != nil {
		h.log().Warn("send identity reply failed", "controller", ns+"/"+name, "error", err)
	}
}

// noteSlowIdentity counts a request that found no slot or ran out of time. It
// writes one line in identityLogEvery for each cell, with the count since the
// line before.
func (h *BusHandler) noteSlowIdentity(ns, name string) {
	now := time.Now()
	if h.identityNow != nil {
		now = h.identityNow()
	}
	key := ns + "/" + name
	h.identityMu.Lock()
	n := h.identityNotes[key]
	n.count++
	count := 0
	if n.loggedAt.IsZero() || now.Sub(n.loggedAt) >= identityLogEvery {
		count = n.count
		n = identityNote{loggedAt: now}
	}
	if h.identityNotes == nil {
		h.identityNotes = make(map[string]identityNote)
	}
	h.identityNotes[key] = n
	h.identityMu.Unlock()
	if count > 0 {
		h.log().Warn("identity requests of the cell found no free slot or got no answer in time",
			"controller", key, "count", count, "limit", identityMaxInFlight, "timeout", h.identityWaitOrDefault())
	}
}

func (h *BusHandler) countIdentity(result string) {
	h.metrics.identityRequests.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("result", result)))
}

func (h *BusHandler) identityWaitOrDefault() time.Duration {
	if h.identityWait > 0 {
		return h.identityWait
	}
	return identityTimeout
}
