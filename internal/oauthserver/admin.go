package oauthserver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

var _ api.OAuthAdmin = (*Server)(nil)

// requestIDPattern is the form of a request ID that sessionID makes: 26
// lowercase base32 characters. An ID of another form can hold a NATS
// wildcard, so no read of the store takes it.
var requestIDPattern = regexp.MustCompile(`^[a-z2-7]{26}$`)

// GetRequest reads the request id from the stream leader and gives its view
// and revision. An ID of another form and a missing request give
// store.ErrNotFound. A request whose library status is success or failure
// has the state "used".
func (s *Server) GetRequest(ctx context.Context, id string) (store.RequestView, uint64, error) {
	if !requestIDPattern.MatchString(id) {
		return store.RequestView{}, 0, store.ErrNotFound
	}
	view, raw, rev, err := s.st.ReadRequest(ctx, id)
	if err != nil {
		return store.RequestView{}, 0, err
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		return store.RequestView{}, 0, fmt.Errorf("decode request %s: %w", id, err)
	}
	if as.Status == goidc.StatusSuccess || as.Status == goidc.StatusFailure {
		view.Varroa.State = "used"
	}
	return view, rev, nil
}

// BindRequest binds the request id to owner. The write is at revision rev,
// so a reader that lost the bind reads again. It gives the new revision.
func (s *Server) BindRequest(ctx context.Context, id, owner string, rev uint64) (uint64, error) {
	return s.writeRequest(ctx, id, rev, func(v *store.VarroaRequest) {
		v.BoundTo = owner
	})
}

// Decide writes the decision on the request id at revision rev. The state
// takes the decision word, and the decider is stored for a denial too, so
// the account check of the callback passes for both.
func (s *Server) Decide(ctx context.Context, id string, d store.Decision, rev uint64) error {
	_, err := s.writeRequest(ctx, id, rev, func(v *store.VarroaRequest) {
		v.State = d.Decision
		v.Decision = d.Decision
		v.Scope = d.Scope
		v.DecidedAt = d.DecidedAt
		v.Decider = d.Decider
	})
	return err
}

// writeRequest reads the request id, refuses a revision other than rev with
// store.ErrConflict, changes its Varroa part, and writes it at rev.
func (s *Server) writeRequest(ctx context.Context, id string, rev uint64, change func(*store.VarroaRequest)) (uint64, error) {
	if !requestIDPattern.MatchString(id) {
		return 0, store.ErrNotFound
	}
	_, raw, readRev, err := s.st.ReadRequest(ctx, id)
	if err != nil {
		return 0, err
	}
	if readRev != rev {
		return 0, store.ErrConflict
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		return 0, fmt.Errorf("decode request %s: %w", id, err)
	}
	part, ok := as.Store["varroa"]
	if !ok {
		return 0, fmt.Errorf("request %s has no Varroa part", id)
	}
	v, err := store.DecodeVarroa(part)
	if err != nil {
		return 0, fmt.Errorf("decode request %s: %w", id, err)
	}
	change(&v)
	as.Store["varroa"] = v
	next, err := json.Marshal(&as)
	if err != nil {
		return 0, err
	}
	return s.st.UpdateRequest(ctx, id, next, rev)
}

// ListGrantsByOwner gives each grant under the owner hash of owner. A failed
// scan gives no list. The list holds revoked and expired grants, and grants
// of another owner with the same owner hash, so each caller filters.
func (s *Server) ListGrantsByOwner(ctx context.Context, owner string) ([]store.GrantRecord, error) {
	grants, err := s.st.GrantsByOwner(ctx, store.Owner16(owner))
	if err != nil {
		return nil, err
	}
	out := make([]store.GrantRecord, 0, len(grants))
	for _, g := range grants {
		out = append(out, g.Record)
	}
	return out, nil
}
