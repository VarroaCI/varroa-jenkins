package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// BusTransport implements Transport over NATS. The operator reaches mites
// through the bus regardless of which gateway holds the socket.
type BusTransport struct {
	cluster    string
	conn       *bus.Conn
	snapshotKV *bus.KV
	presenceKV *bus.KV

	mu      sync.Mutex
	results map[string]chan *mitev1.CommandResult  // keyed by "ns/name"
	subs    map[string]*inboundSub                 // subscriptions per mite
	reports map[string]*mitev1.ObservabilityReport // latest report per mite

	// TokenGrantFunc mints a fresh Jenkins token for a mite. When set, a
	// TokenRefreshRequest received from a mite is answered with a TokenGrant
	// sent as a core NATS request on the desired-state subject. Nil disables
	// the grant path.
	TokenGrantFunc func(ns, name string) (token string, exp int64, err error)

	// OnCommandResult runs after a result is in the buffer. It must not
	// block. Nil disables it.
	OnCommandResult func(ns, name string, res *mitev1.CommandResult)

	Logger *slog.Logger
}

// Ensure BusTransport implements Transport.
var _ Transport = (*BusTransport)(nil)

func (b *BusTransport) log() *slog.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return slog.Default()
}

// NewBusTransport creates a BusTransport. snapshotKV holds mite snapshots and
// presenceKV holds liveness records.
func NewBusTransport(cluster string, conn *bus.Conn, snapshotKV, presenceKV *bus.KV) *BusTransport {
	return &BusTransport{
		cluster:    cluster,
		conn:       conn,
		snapshotKV: snapshotKV,
		presenceKV: presenceKV,
		results:    make(map[string]chan *mitev1.CommandResult),
		subs:       make(map[string]*inboundSub),
		reports:    make(map[string]*mitev1.ObservabilityReport),
	}
}

// inboundSub is the operator's subscription to one mite's inbound subject.
// The server can reject a subscription after the subscribe call returned,
// so denied holds the watcher signal for that subject. Only ensureSub reads
// it, under BusTransport.mu.
type inboundSub struct {
	sub     *bus.Sub
	denied  <-chan struct{}
	release func()
	// wasDenied records that this entry replaces a denied subscription.
	// ensureSub logs the first denial at Error and later rebuilds at Debug.
	// It logs Info once when the entry is older than inboundAcceptGrace
	// and has no denial signal.
	wasDenied bool
	// subscribedAt is when ensureSub sent this subscription. A denial
	// arrives asynchronously, so a call soon after the subscribe cannot
	// tell an accepted subscription from one that the server will deny.
	subscribedAt time.Time
}

// inboundAcceptGrace is how long a rebuilt subscription must stay without
// a denial signal before ensureSub reports it as accepted. The server
// answers a subscription in one round trip, so one second is ample.
const inboundAcceptGrace = time.Second

func (s *inboundSub) close() {
	_ = s.sub.Unsubscribe()
	s.release()
}

// ensureSub creates a NATS subscription for the given mite if none exists.
// It subscribes again when the server denied the current subscription.
// Incoming CommandResult messages go to a buffered channel that a rebuild
// keeps.
//
// Every read and write of b.subs and b.results happens under b.mu. A denial
// only queues a signal on the entry's buffered watcher channel, and only
// this function reads that signal and replaces the entry.
func (b *BusTransport) ensureSub(ns, name string) {
	key := ns + "/" + name
	subject := bus.MiteInSubject(b.cluster, ns, name)
	b.mu.Lock()
	defer b.mu.Unlock()

	wasDenied := false
	if cur, ok := b.subs[key]; ok {
		select {
		case <-cur.denied:
		default:
			if cur.wasDenied && time.Since(cur.subscribedAt) >= inboundAcceptGrace {
				cur.wasDenied = false
				b.log().Info("mite inbound subscription accepted again", "controller", key, "subject", subject)
			}
			return
		}
		cur.close()
		delete(b.subs, key)
		if cur.wasDenied {
			b.log().Debug("mite inbound subscription still denied; subscribing again", "controller", key, "subject", subject)
		} else {
			b.log().Error("mite inbound subscription denied; subscribing again", "controller", key, "subject", subject)
		}
		wasDenied = true
	}

	ch, kept := b.results[key]
	if !kept {
		ch = make(chan *mitev1.CommandResult, 64)
		b.results[key] = ch
	}

	denied, release := b.conn.WatchSubscribeDenied(subject)
	entry := &inboundSub{denied: denied, release: release, wasDenied: wasDenied}
	sub, err := b.conn.SubscribeData(subject, func(data []byte) {
		var mm mitev1.MiteMessage
		if err := json.Unmarshal(data, &mm); err != nil {
			b.log().Error("unmarshal mite message failed", "controller", key, "error", err)
			return
		}
		if cr := mm.GetCommandResult(); cr != nil {
			select {
			case ch <- cr:
				if b.OnCommandResult != nil {
					b.OnCommandResult(ns, name, cr)
				}
			default:
				b.log().Error("results channel full, dropping message", "controller", key)
			}
			return
		}
		if report := mm.GetObservabilityReport(); report != nil {
			b.storeReport(key, entry, report)
			return
		}
		if mm.GetTokenRefreshRequest() != nil {
			b.handleTokenRefresh(ns, name)
		}
	})
	if err != nil {
		release()
		b.log().Error("subscribe failed", "subject", subject, "error", err)
		if !kept {
			delete(b.results, key)
		}
		return
	}
	entry.sub = sub
	entry.subscribedAt = time.Now()
	b.subs[key] = entry
}

// EnsureInbound subscribes to the inbound subject of the mite of ns/name
// when no subscription exists. Every holder of the subscription answers
// the token refresh of the mite, so only the owning replica calls it.
func (b *BusTransport) EnsureInbound(ns, name string) { b.ensureSub(ns, name) }

// storeReport keeps report as the latest report of key while entry is still
// the current subscription of key. A callback can run after Forget or a
// rebuild replaced entry, and its report must not come back into b.reports.
func (b *BusTransport) storeReport(key string, entry *inboundSub, report *mitev1.ObservabilityReport) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs[key] != entry {
		return
	}
	b.reports[key] = report
}

// Forget removes every entry that BusTransport keeps for the mite of ns/name.
// It unsubscribes from the inbound subject, releases the denial watcher, and
// deletes the result channel and the latest report. The reconciler calls it
// when the controller is deleted. A later call for the same key, from a new
// controller of the same name, starts with a new subscription and an empty
// result channel. A result that a callback delivers after Forget goes to the
// old channel, which no reader holds.
func (b *BusTransport) Forget(ns, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forgetLocked(ns + "/" + name)
}

// ForgetMatching forgets every mite whose ns and name match. It reads the
// keys of all three maps, because a failed subscribe can leave a report
// without a subscription.
func (b *BusTransport) ForgetMatching(match func(ns, name string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys := make(map[string]struct{}, len(b.subs))
	for key := range b.subs {
		keys[key] = struct{}{}
	}
	for key := range b.results {
		keys[key] = struct{}{}
	}
	for key := range b.reports {
		keys[key] = struct{}{}
	}
	for key := range keys {
		ns, name, ok := strings.Cut(key, "/")
		if ok && match(ns, name) {
			b.forgetLocked(key)
		}
	}
}

// forgetLocked removes every entry of key. The caller holds b.mu.
func (b *BusTransport) forgetLocked(key string) {
	if cur, ok := b.subs[key]; ok {
		cur.close()
		delete(b.subs, key)
	}
	delete(b.results, key)
	delete(b.reports, key)
}

// tokenGrantRequestTimeout bounds how long handleTokenRefresh waits for the
// gateway to confirm the send of a grant. handleTokenRefresh runs in the
// inbound subscription callback of the mite, so the command results of that
// mite wait for at most this long.
const tokenGrantRequestTimeout = 5 * time.Second

// handleTokenRefresh mints a fresh Jenkins token and sends a TokenGrant to the
// gateway that holds the mite stream, as a core NATS request on the
// desired-state subject. The token is a credential, so no stream may store
// it, and the imperative backlog of the mite must not hold it. The operator
// does not send again a grant that no gateway confirms: the mite asks again
// on its next refresh check.
func (b *BusTransport) handleTokenRefresh(ns, name string) {
	key := ns + "/" + name
	if b.TokenGrantFunc == nil {
		b.log().Warn("token refresh request received but no grant function configured", "controller", key)
		return
	}
	token, exp, err := b.TokenGrantFunc(ns, name)
	if err != nil {
		b.log().Error("token grant mint failed", "controller", key, "error", err)
		return
	}
	data, err := json.Marshal(&mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_TokenGrant{
			TokenGrant: &mitev1.TokenGrant{
				MiteJenkinsToken:    token,
				MiteJenkinsTokenExp: exp,
			},
		},
	})
	if err != nil {
		b.log().Error("marshal token grant failed", "controller", key, "error", err)
		return
	}
	if _, err := b.conn.Request(bus.MiteDesiredSubject(b.cluster, ns, name), data, tokenGrantRequestTimeout); err != nil {
		if bus.IsNoReply(err) {
			b.log().Warn("token grant not delivered: no gateway confirmed the send", "controller", key, "error", err)
			return
		}
		b.log().Error("token grant request failed", "controller", key, "error", err)
		return
	}
	b.log().Debug("token grant delivered", "controller", key, "exp", exp)
}

// desiredRequestTimeout bounds how long Send waits for the gateway to
// confirm that it forwarded the desired state to the mite stream.
const desiredRequestTimeout = 5 * time.Second

// Send delivers the desired state to the mite as a core NATS request. The
// gateway that holds the mite stream answers after it forwards the command.
// NATS keeps no copy of the command, because the command carries credential
// values. When no gateway answers, Send returns ErrMiteUnreachable. The
// reconciler sends the command again on the next tick or on the reconnect.
func (b *BusTransport) Send(ctx context.Context, ns, name string, msg *mitev1.OperatorMessage) error {
	// Send also opens the inbound subscription; see EnsureInbound.
	b.ensureSub(ns, name)

	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := b.conn.RequestWithContext(ctx, bus.MiteDesiredSubject(b.cluster, ns, name), data, desiredRequestTimeout); err != nil {
		if bus.IsNoReply(err) {
			return fmt.Errorf("%w: %v", ErrMiteUnreachable, err)
		}
		if errors.Is(err, nats.ErrMaxPayload) {
			return fmt.Errorf("desired-state command is %d bytes, above the NATS max payload: %w", len(data), err)
		}
		return fmt.Errorf("desired-state request: %w", err)
	}
	return nil
}

// OfferSecretsState sends the secrets state of a cell on the subject of the
// desired state and returns with no wait for the gateway. A later Send follows
// it, because both use one subject and one connection. done gets nil after the
// gateway forwarded the command to the mite stream. When the command cannot be
// published, done runs before the return. Else it runs in another goroutine,
// after at most desiredRequestTimeout.
func (b *BusTransport) OfferSecretsState(ns, name string, state *mitev1.SecretsState, done func(error)) {
	b.offer(ns, name, "secrets state", &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: state}}, done)
}

// OfferAgentTasksState sends the feature state of the agent tasks to a cell. It has
// the path, the order, and the result of OfferSecretsState.
func (b *BusTransport) OfferAgentTasksState(ns, name string, enabled bool, done func(error)) {
	b.offer(ns, name, "agent tasks state", &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_AgentTasksState{
		AgentTasksState: &mitev1.AgentTasksState{Enabled: enabled}}}, done)
}

// offer is the send of OfferSecretsState and OfferAgentTasksState. what names the
// message in an error.
func (b *BusTransport) offer(ns, name, what string, msg *mitev1.OperatorMessage, done func(error)) {
	data, err := json.Marshal(msg)
	if err != nil {
		done(err)
		return
	}
	err = b.conn.RequestAsync(bus.MiteDesiredSubject(b.cluster, ns, name), data, desiredRequestTimeout, func(_ []byte, err error) {
		if bus.IsNoReply(err) {
			err = fmt.Errorf("%w: %v", ErrMiteUnreachable, err)
		}
		done(err)
	})
	switch {
	case errors.Is(err, nats.ErrMaxPayload):
		done(fmt.Errorf("%s is %d bytes, above the NATS max payload: %w", what, len(data), err))
	case err != nil:
		done(fmt.Errorf("%s request: %w", what, err))
	}
}

// SendImperative publishes an edge-triggered one-shot command to the JetStream
// durable subject (NOT the desired-state request path), so the command survives
// gateway restarts. JetStream delivery is at-least-once (a lost ack triggers
// redelivery); the gateway only acks a command after the mite reports a matching
// CommandResult, and the mite's actions (e.g. safe restart) are idempotent, so a
// duplicate delivery is harmless. An ended ctx publishes nothing: a shard
// release cancels ctx when another replica can own the controller.
func (b *BusTransport) SendImperative(ctx context.Context, ns, name string, cmd *mitev1.ImperativeCommand) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(&mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_Imperative{Imperative: cmd},
	})
	if err != nil {
		return err
	}
	// The publish ignores ctx. A cancel during the ack wait would report a
	// command that the server already has as not sent.
	_, err = b.conn.PublishJetStream(bus.MiteOutSubject(b.cluster, ns, name), data)
	return err
}

// ObservabilityReport returns the latest observability report seen on the mite's
// inbound subject or from the snapshot KV. The cache remains available after
// disconnect until replaced.
func (b *BusTransport) ObservabilityReport(ns, name string) *mitev1.ObservabilityReport {
	b.ensureSub(ns, name)
	key := ns + "/" + name
	b.mu.Lock()
	report := b.reports[key]
	b.mu.Unlock()
	if report != nil {
		return report
	}
	// Fallback: read from KV (written by the gateway's BusHandler).
	data, err := b.snapshotKV.Get(bus.ObservabilityKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return nil
	}
	var r mitev1.ObservabilityReport
	if err := json.Unmarshal(data, &r); err != nil {
		return nil
	}
	report = &r
	b.mu.Lock()
	b.reports[key] = report
	b.mu.Unlock()
	return report
}

// DrainResults returns buffered command results received since the last
// drain. It subscribes to the mite's inbound subject on first call.
func (b *BusTransport) DrainResults(ns, name string) []*mitev1.CommandResult {
	b.ensureSub(ns, name)

	key := ns + "/" + name
	b.mu.Lock()
	ch := b.results[key]
	b.mu.Unlock()

	if ch == nil {
		return nil
	}

	var results []*mitev1.CommandResult
	for {
		select {
		case res := <-ch:
			results = append(results, res)
		default:
			return results
		}
	}
}

// Snapshot returns the latest state snapshot from KV, or nil.
func (b *BusTransport) Snapshot(ns, name string) *mitev1.StateSnapshot {
	data, err := b.snapshotKV.Get(bus.SnapshotKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return nil
	}
	var snap mitev1.StateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil
	}
	return &snap
}

// Health returns the last reported Jenkins health, or "unreachable".
func (b *BusTransport) Health(ns, name string) string {
	snap := b.Snapshot(ns, name)
	if snap == nil {
		return "unreachable"
	}
	if snap.JenkinsHealth == "" {
		return "unknown"
	}
	return snap.JenkinsHealth
}

// Connected reports whether the mite has a presence entry in KV with a
// fresh heartbeat. The gateway keeps the entry of a silent open stream, so
// the entry alone does not show a live mite.
func (b *BusTransport) Connected(ns, name string) bool {
	return presenceConnected(b.presenceKV, bus.PresenceKey(b.cluster, ns, name), time.Now())
}

// presenceConnected reports whether the presence entry under key exists and
// shows a fresh heartbeat at now. A read or decode failure answers false.
func presenceConnected(kv *bus.KV, key string, now time.Time) bool {
	data, err := kv.Get(key)
	if err != nil || data == nil {
		return false
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return false
	}
	return p.HeartbeatFresh(now)
}

// Info returns the presence record of the mite of ns/name. A missing record
// gives ok=false and a nil error. A read or decode failure gives an error.
// The read goes to the stream leader, so a stale replica never answers it.
func (b *BusTransport) Info(ns, name string) (info MiteInfo, ok bool, err error) {
	// Info reads from the stream leader, because its answer moves the phase.
	data, err := b.presenceKV.GetFromLeader(bus.PresenceKey(b.cluster, ns, name))
	if err != nil {
		return MiteInfo{}, false, err
	}
	if data == nil {
		return MiteInfo{}, false, nil
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return MiteInfo{}, false, fmt.Errorf("decode presence %s/%s: %w", ns, name, err)
	}
	return miteInfoFromPresence(p), true, nil
}

// IdleGauges returns idle gauges from the presence record, if available.
func (b *BusTransport) IdleGauges(ns, name string) (*mitev1.IdleGauges, time.Time, bool) {
	data, err := b.presenceKV.Get(bus.PresenceKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return nil, time.Time{}, false
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, time.Time{}, false
	}
	if p.IdleGaugesJSON == "" {
		return nil, time.Time{}, false
	}
	var gauges mitev1.IdleGauges
	if err := json.Unmarshal([]byte(p.IdleGaugesJSON), &gauges); err != nil {
		return nil, time.Time{}, false
	}
	return &gauges, p.IdleGaugesReceivedAt, true
}

// ConnEpoch returns the connection epoch from the presence record.
// The epoch is set once on registration and stable across heartbeats.
func (b *BusTransport) ConnEpoch(ns, name string) (int64, bool) {
	data, err := b.presenceKV.Get(bus.PresenceKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return 0, false
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return 0, false
	}
	return p.Epoch, true
}

// StreamDegraded reports whether the gateway's bus→gRPC bridge for this mite
// is broken, from the presence record the gateway writes. A missing or
// unreadable presence record reports not-degraded: absence of evidence is not
// evidence of breakage, and a disconnected mite is already handled by Info.
func (b *BusTransport) StreamDegraded(ns, name string) (string, bool) {
	data, err := b.presenceKV.Get(bus.PresenceKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return "", false
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return "", false
	}
	return p.StreamDegradedReason, p.StreamDegraded
}

// Close unsubscribes all mite subscriptions. The NATS connection is owned
// by the caller and must be closed separately.
func (b *BusTransport) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, sub := range b.subs {
		sub.close()
		delete(b.subs, key)
		delete(b.results, key)
	}
	clear(b.reports)
}

// FetchLastApplied requests the mite's last-applied content via a NATS
// request/reply bridged through the gateway to the mite stream.
func (b *BusTransport) FetchLastApplied(ctx context.Context, ns, name string) (*mitev1.ContentResponse, error) {
	reqID := uuid.New().String()
	payload, err := json.Marshal(&mitev1.ContentRequest{RequestId: reqID})
	if err != nil {
		return nil, err
	}
	reply, err := b.conn.RequestWithContext(ctx, bus.MiteContentSubject(b.cluster, ns, name), payload, 10*time.Second)
	if err != nil {
		return nil, ErrContentUnavailable
	}
	var resp mitev1.ContentResponse
	if err := json.Unmarshal(reply.Data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PluginInventory returns the latest plugin inventory from KV, or nil.
func (b *BusTransport) PluginInventory(ns, name string) *mitev1.PluginInventory {
	data, err := b.snapshotKV.Get(bus.PluginInventoryKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return nil
	}
	var inv mitev1.PluginInventory
	if err := json.Unmarshal(data, &inv); err != nil {
		return nil
	}
	return &inv
}

// InstalledPluginsHash returns the installed_plugins_hash from the presence record.
func (b *BusTransport) InstalledPluginsHash(ns, name string) (string, bool) {
	data, err := b.presenceKV.Get(bus.PresenceKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return "", false
	}
	var p bus.Presence
	if err := json.Unmarshal(data, &p); err != nil {
		return "", false
	}
	if p.InstalledPluginsHash == "" {
		return "", false
	}
	return p.InstalledPluginsHash, true
}

// PluginClassification returns the stored classified inventory from KV.
func (b *BusTransport) PluginClassification(ns, name string) (*ClassifiedInventory, bool) {
	data, err := b.snapshotKV.Get(bus.PluginClassificationKey(b.cluster, ns, name))
	if err != nil || data == nil {
		return nil, false
	}
	var c ClassifiedInventory
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, false
	}
	return &c, true
}

// PutPluginClassification stores a classified inventory in KV.
func (b *BusTransport) PutPluginClassification(_ context.Context, ns, name string, c *ClassifiedInventory) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return b.snapshotKV.Put(bus.PluginClassificationKey(b.cluster, ns, name), data)
}
