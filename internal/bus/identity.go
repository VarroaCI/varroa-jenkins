package bus

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// The kinds of an identity subject. Each kind has its own publishers, and the
// NATS authorization keeps them apart.
const (
	// IdentityKindCell is for the gateway, which asks for a cell.
	IdentityKindCell = "cell"
	// IdentityKindOperator is for the operator.
	IdentityKindOperator = "operator"
	// IdentityKindAssistant is for the BFF and the agent runner.
	IdentityKindAssistant = "assistant"
)

const ledgerIdentityPrefix = "varroa.ledger.identity."

// LedgerIdentitySubject returns the core NATS subject of an identity request.
// The recorder answers it. No stream and no key-value bucket may capture this
// subject, because the answer holds a token.
// Format: varroa.ledger.identity.<cluster>.<kind>
func LedgerIdentitySubject(cluster, kind string) string {
	return ledgerIdentityPrefix + cluster + "." + kind
}

// ParseLedgerIdentitySubject returns the cluster and the kind of an identity
// subject. ok is false for each other subject.
func ParseLedgerIdentitySubject(subject string) (cluster, kind string, ok bool) {
	rest, found := strings.CutPrefix(subject, ledgerIdentityPrefix)
	if !found {
		return "", "", false
	}
	cluster, kind, found = strings.Cut(rest, ".")
	if !found || cluster == "" {
		return "", "", false
	}
	switch kind {
	case IdentityKindCell, IdentityKindOperator, IdentityKindAssistant:
		return cluster, kind, true
	default:
		return "", "", false
	}
}

// identityInboxes holds, for each kind, the inbox prefixes of the users that can
// ask for it. An answer holds a token, and the requester chooses the subject of
// the answer. So the recorder answers only below these prefixes, and no stream
// gets a token. testdata/identity-inboxes.txt holds the same list for the chart
// test, which compares it with the grants.
var identityInboxes = map[string][]string{
	IdentityKindCell:      {"_INBOX_gateway."},
	IdentityKindOperator:  {"_INBOX_operator."},
	IdentityKindAssistant: {"_INBOX_bff.", "_INBOX_agentrunner."},
}

// identityReplyAllowed reports whether a request on subject can get its answer on
// reply. A connection with no inbox prefix gets no answer, also on a bus with no
// users, and a subject that is not an identity subject has no permitted reply.
func identityReplyAllowed(subject, reply string) bool {
	_, kind, ok := ParseLedgerIdentitySubject(subject)
	if !ok || strings.ContainsAny(reply, "*>") {
		return false
	}
	return slices.ContainsFunc(identityInboxes[kind], func(prefix string) bool {
		return len(reply) > len(prefix) && strings.HasPrefix(reply, prefix)
	})
}

// maxWaitingRequests is the number of requests of one ServeSubjectRequests that
// can wait for a slot. It is a bound for the memory only.
const maxWaitingRequests = 4096

// SubjectRequestHandler answers one request. subject is the full subject of the
// request, and arrived is the time when this process got it. A nil answer sends
// no reply.
type SubjectRequestHandler func(subject string, data []byte, arrived time.Time) []byte

// ServeSubjectRequests serves identity subjects. It is ServeRequestsConcurrently
// with a handler that gets the subject and the time of arrival. subject can hold
// wildcards. A request whose reply subject is not in the inbox of a user of its
// kind gets no answer, and the handler does not run. A request over
// limit waits outside the NATS callback, so its wait never changes arrived. When
// maxWaitingRequests requests wait, one more gets no answer.
func (c *Conn) ServeSubjectRequests(subject, queue string, limit int, handler SubjectRequestHandler) (*Responder, error) {
	return c.serveSubjectRequests(subject, queue, newRequestSlots(limit), handler, responderBaseBackoff)
}

func (c *Conn) serveSubjectRequests(subject, queue string, slots *requestSlots, handler SubjectRequestHandler, backoff time.Duration) (*Responder, error) {
	var refused sync.Once
	r, err := c.keepSubscribed("subject request responder", subject, queue, backoff, func() (*Sub, error) {
		sub, err := c.nc.QueueSubscribe(subject, queue, func(msg *nats.Msg) {
			arrived := time.Now()
			if !identityReplyAllowed(msg.Subject, msg.Reply) {
				refused.Do(func() {
					if c.logger != nil {
						c.logger.Warn("identity request with a reply subject outside the inbox of its kind; later ones are not logged", "subject", subject)
					}
				})
				return
			}
			slots.run(func() {
				if resp := handler(msg.Subject, msg.Data, arrived); resp != nil {
					_ = msg.Respond(resp)
				}
			})
		})
		if err != nil {
			return nil, err
		}
		return &Sub{natsSub: sub}, nil
	})
	if err != nil {
		return nil, err
	}
	// Drain reads the field after the return of this function, so no other
	// goroutine reads it now.
	r.waitIdle = slots.wait
	return &Responder{r}, nil
}

// slotPoll is the time between two looks at the calls in flight during a drain.
const slotPoll = 5 * time.Millisecond

// wait returns after the last call. The caller makes sure that no new call
// starts.
func (s *requestSlots) wait(ctx context.Context) error {
	poll := time.NewTicker(slotPoll)
	defer poll.Stop()
	for len(s.known) > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
	return nil
}

// requestSlots bounds the calls in flight and the calls that wait. Each
// subscribe attempt of a responder shares one requestSlots.
type requestSlots struct {
	running chan struct{}
	known   chan struct{}
}

func newRequestSlots(limit int) *requestSlots {
	limit = max(limit, 1)
	return &requestSlots{running: make(chan struct{}, limit), known: make(chan struct{}, limit+maxWaitingRequests)}
}

// run calls f in its own goroutine when a slot is free, and never blocks. It
// drops f when too many calls wait.
func (s *requestSlots) run(f func()) {
	select {
	case s.known <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-s.known }()
		s.running <- struct{}{}
		defer func() { <-s.running }()
		f()
	}()
}
