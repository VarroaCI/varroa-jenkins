package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// identityQueueGroup is the queue group of the identity subjects. The replicas of
// the recorder share the requests.
const identityQueueGroup = "recorder"

// identityLimits is the number of requests of each kind that one replica answers
// at a time.
var identityLimits = map[string]int{
	bus.IdentityKindCell:      16,
	bus.IdentityKindOperator:  4,
	bus.IdentityKindAssistant: 4,
}

// errIdentityLate marks a request whose time ended during the ledger check.
var errIdentityLate = errors.New("the request is too old")

// IdentityFactSource answers the facts of a request. *IdentityFactReader is the
// only one outside the tests.
type IdentityFactSource interface {
	Facts(ctx context.Context, cluster, kind string, req identity.Request) (identity.Facts, error)
}

// IdentitySigner answers the identity requests of the fleet. It is the only
// signer. The issuer and the audience come from its own settings, and a request
// cannot name them.
type IdentitySigner struct {
	Facts    IdentityFactSource
	Keys     *identity.KeySet
	Issuer   string
	Audience string
	Metrics  *IdentityMetrics
	Logger   *slog.Logger
	// Now is the clock. Nil is time.Now.
	Now func() time.Time
}

// Answer is a bus.SubjectRequestHandler. Its result holds the token, so the
// caller sends it to the requester and does nothing else with it. A nil result is
// a request that nobody waits for.
func (s *IdentitySigner) Answer(subject string, data []byte, arrived time.Time) []byte {
	cluster, kind, ok := bus.ParseLedgerIdentitySubject(subject)
	if !ok {
		return nil
	}
	age := s.now().Sub(arrived)
	if age > identity.RequestTimeout {
		s.Metrics.record(kind, identityResultExpired, age)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), identity.RequestTimeout-age)
	defer cancel()

	var req identity.Request
	reply, err := identity.Reply{}, error(identityRefusal("the request is not valid JSON"))
	if json.Unmarshal(data, &req) == nil {
		reply, err = s.reply(ctx, cluster, kind, req, arrived)
	}
	result := identityResultSigned
	var refusal identityRefusal
	switch {
	case errors.As(err, &refusal):
		result, reply = identityResultRefused, identity.Reply{Reason: identity.ReasonRefused}
		s.log(slog.LevelWarn, "identity refused", cluster, kind, req, err)
	case errors.Is(err, errIdentityLate):
		s.Metrics.record(kind, identityResultExpired, s.now().Sub(arrived))
		return nil
	case err != nil:
		result, reply = identityResultUnavailable, identity.Reply{Reason: identity.ReasonUnavailable}
		s.log(slog.LevelWarn, "identity unavailable", cluster, kind, req, err)
	case req.PublicKeys:
		result = identityResultPublicKeys
	}
	s.Metrics.record(kind, result, s.now().Sub(arrived))
	out, err := identity.EncodeReply(reply)
	if err != nil {
		return nil
	}
	return out
}

func (s *IdentitySigner) reply(ctx context.Context, cluster, kind string, req identity.Request, arrived time.Time) (identity.Reply, error) {
	public := s.Keys.PublicKeys()
	if req.PublicKeys {
		if kind != bus.IdentityKindOperator {
			return identity.Reply{}, identityRefusal("the subject does not give the public keys")
		}
		if len(public) == 0 {
			return identity.Reply{}, identity.ErrNoKey
		}
		return identity.Reply{Issuer: s.Issuer, Audience: s.Audience, Keys: public}, nil
	}
	if len(public) == 0 {
		return identity.Reply{}, identity.ErrNoKey
	}
	facts, err := s.Facts.Facts(ctx, cluster, kind, req)
	if err != nil {
		return identity.Reply{}, err
	}
	if ctx.Err() != nil || s.now().Sub(arrived) > identity.RequestTimeout {
		return identity.Reply{}, errIdentityLate
	}
	claims, err := identity.BuildClaims(facts)
	if err != nil {
		return identity.Reply{}, identityRefusal(err.Error())
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return identity.Reply{}, fmt.Errorf("make the identifier of an identity: %w", err)
	}
	now := s.now()
	exp := now.Add(identity.Life)
	claims.Issuer, claims.Audience, claims.ID = s.Issuer, s.Audience, id.String()
	claims.IssuedAt, claims.NotBefore, claims.Expiry = now.Unix(), now.Unix(), exp.Unix()
	token, err := s.Keys.Sign(claims, exp)
	if err != nil {
		return identity.Reply{}, err
	}
	return identity.Reply{Token: token}, nil
}

func (s *IdentitySigner) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

// log writes the facts that a person needs to find the request. It never gets a
// reply.
func (s *IdentitySigner) log(level slog.Level, message, cluster, kind string, req identity.Request, err error) {
	if s.Logger == nil {
		return
	}
	s.Logger.Log(context.Background(), level, message,
		"reason", err.Error(), "cluster", loggable(cluster), "kind", kind, "purpose", loggable(string(req.Subject.Purpose)),
		"namespace", loggable(req.Namespace), "cell", loggable(req.Cell), "item_path", loggable(req.Subject.ItemPath),
		"tenant", loggable(req.Subject.Tenant))
}

// loggable replaces a text that no valid request holds.
func loggable(text string) string {
	if identity.CheckStrings(text) != nil {
		return "(not valid)"
	}
	return text
}

// IdentityResponders holds the three subscriptions of the signer.
type IdentityResponders struct{ responders []*bus.Responder }

// RegisterIdentityResponders subscribes to the three identity subjects of each
// cluster. A denied subscription is not an error: it starts again until the server
// permits it.
func RegisterIdentityResponders(conn *bus.Conn, signer *IdentitySigner) (*IdentityResponders, error) {
	out := &IdentityResponders{}
	for _, kind := range []string{bus.IdentityKindCell, bus.IdentityKindOperator, bus.IdentityKindAssistant} {
		subject := bus.LedgerIdentitySubject("*", kind)
		r, err := conn.ServeSubjectRequests(subject, identityQueueGroup, identityLimits[kind], signer.Answer)
		if err != nil {
			_ = out.Unsubscribe()
			return nil, fmt.Errorf("subscribe to %s: %w", subject, err)
		}
		out.responders = append(out.responders, r)
		if signer.Logger != nil {
			signer.Logger.Info("identity subscription", "subject", subject, "limit", identityLimits[kind])
		}
	}
	return out, nil
}

// Ready reports whether the server accepted the three subscriptions.
func (r *IdentityResponders) Ready() bool {
	return !slices.ContainsFunc(r.responders, func(one *bus.Responder) bool { return !one.Confirmed() })
}

// Drain takes no new request, and returns after each request that this replica
// has got its answer. ctx must have a deadline, and its end drops the requests
// that remain.
func (r *IdentityResponders) Drain(ctx context.Context) error {
	errs := make([]error, len(r.responders))
	var wg sync.WaitGroup
	for i, one := range r.responders {
		wg.Go(func() { errs[i] = one.Drain(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Unsubscribe ends the three subscriptions.
func (r *IdentityResponders) Unsubscribe() error {
	errs := make([]error, 0, len(r.responders))
	for _, one := range r.responders {
		errs = append(errs, one.Unsubscribe())
	}
	return errors.Join(errs...)
}
