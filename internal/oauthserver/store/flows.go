package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func requestKey(id string) string    { return "req." + id }
func codeKey(hash32 string) string   { return "code." + hash32 }
func replayKey(hNew16 string) string { return "replay." + hNew16 }

// requestShare is the count of the flows bucket at which a new request is
// refused: half of the admission count, so an authorize flood leaves room
// for codes and replay records.
func (s *Store) requestShare() uint64 { return s.flows.count / 2 }

// CreateRequest creates req.<id> with the JSON of a goidc.AuthnSession. It
// refuses with ErrFull at the request share of the flows bucket.
func (s *Store) CreateRequest(ctx context.Context, id string, session []byte) error {
	return s.admitCreate(ctx, s.flows, requestKey(id), session, func(n uint64) error {
		if n >= s.requestShare() {
			return ErrFull
		}
		return nil
	})
}

// RequestShareFull reports whether the flows bucket holds the request share.
// A count error gives false and that error.
func (s *Store) RequestShareFull(ctx context.Context) (bool, error) {
	n, err := s.flows.kv.Count(ctx)
	if err != nil {
		return false, err
	}
	return n >= s.requestShare(), nil
}

// ReadRequest reads req.<id> from the stream leader. It gives the view, the
// raw session, and its revision. A missing request gives ErrNotFound.
func (s *Store) ReadRequest(ctx context.Context, id string) (RequestView, []byte, uint64, error) {
	v, rev, err := s.flows.kv.EntryFromLeader(ctx, requestKey(id))
	if err != nil {
		return RequestView{}, nil, 0, err
	}
	if v == nil {
		return RequestView{}, nil, 0, ErrNotFound
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(v, &as); err != nil {
		return RequestView{}, nil, 0, fmt.Errorf("decode request %s: %w", id, err)
	}
	vr, err := DecodeVarroa(as.Store["varroa"])
	if err != nil {
		return RequestView{}, nil, 0, fmt.Errorf("decode request %s: %w", id, err)
	}
	view := RequestView{ID: id, ExpiresAt: time.Unix(int64(as.ExpiresAt), 0), Varroa: vr}
	return view, v, rev, nil
}

// UpdateRequest writes req.<id> at revision rev and gives the new revision.
// A lost write gives ErrConflict. Revision zero means no read of the key, so
// it gives ErrConflict too: a zero write would create the key and skip the
// admission count.
func (s *Store) UpdateRequest(ctx context.Context, id string, session []byte, rev uint64) (uint64, error) {
	if rev == 0 {
		return 0, ErrConflict
	}
	newRev, err := s.update(ctx, s.flows, requestKey(id), session, rev)
	if errors.Is(err, bus.ErrKVRevisionMismatch) {
		return 0, ErrConflict
	}
	return newRev, err
}

// CreateCode creates code.<hash32>, the index from a code to its grant.
func (s *Store) CreateCode(ctx context.Context, hash32, grantID string) error {
	value, err := json.Marshal(CodeIndex{GrantID: grantID})
	if err != nil {
		return err
	}
	return s.admitCreate(ctx, s.flows, codeKey(hash32), value, nil)
}

// ReadCode reads code.<hash32> from the stream leader. A missing code gives
// ErrNotFound.
func (s *Store) ReadCode(ctx context.Context, hash32 string) (CodeIndex, error) {
	var idx CodeIndex
	err := s.readFlow(ctx, codeKey(hash32), &idx)
	return idx, err
}

// CreateReplay creates replay.<hNew16>, the sealed answer of one refresh.
func (s *Store) CreateReplay(ctx context.Context, hNew16 string, rec Replay) error {
	value, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.admitCreate(ctx, s.flows, replayKey(hNew16), value, nil)
}

// ReadReplay reads replay.<hNew16> from the stream leader. A missing record
// gives ErrNotFound.
func (s *Store) ReadReplay(ctx context.Context, hNew16 string) (Replay, error) {
	var rec Replay
	err := s.readFlow(ctx, replayKey(hNew16), &rec)
	return rec, err
}

func (s *Store) readFlow(ctx context.Context, key string, out any) error {
	v, _, err := s.flows.kv.EntryFromLeader(ctx, key)
	if err != nil {
		return err
	}
	if v == nil {
		return ErrNotFound
	}
	if err := json.Unmarshal(v, out); err != nil {
		return fmt.Errorf("decode %s: %w", key, err)
	}
	return nil
}
