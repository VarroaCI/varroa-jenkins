package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ReplayWindow is the age below which a previous refresh entry is young: the
// 10 s of the replay rule, 2 s for the commit, and 1 s of clock difference.
const ReplayWindow = 13 * time.Second

// The limits of a grant record. A new grant above grantCreateMax, without its
// access tokens and its refresh history, is refused.
const (
	grantCreateMax  = 11 << 10
	accessEntryMax  = 4
	previousMax     = 200
	previousEntryLn = 24
)

var (
	grantIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	tokenPattern   = regexp.MustCompile(`^vm[ar]_([0-9a-f]{32})_[A-Za-z0-9_-]{43}$`)
)

// GrantKey gives the key of a grant ID of 32 lowercase hex characters:
// grant.<first 16>.<last 16>. It gives false for each other form.
func GrantKey(grantID string) (string, bool) {
	if !grantIDPattern.MatchString(grantID) {
		return "", false
	}
	return "grant." + grantID[:16] + "." + grantID[16:], true
}

// TokenGrantID gives the grant ID of a token of the fixed form: prefix ("vma_"
// or "vmr_"), the 32 hex characters of the grant ID, "_", and 43 base64url
// characters. It gives false for each other form, so a caller reads nothing.
func TokenGrantID(prefix, token string) (string, bool) {
	if !strings.HasPrefix(token, prefix) {
		return "", false
	}
	m := tokenPattern.FindStringSubmatch(token)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// encodeGrant is the only encoder of a grant value. It blanks the code, the
// refresh token, and the copy of the request store, so no token reaches the
// store in clear text.
func encodeGrant(rec *GrantRecord) ([]byte, error) {
	c := *rec
	c.Grant.AuthCode = ""
	c.Grant.RefreshToken = ""
	c.Grant.Store = nil
	return json.Marshal(c)
}

// ReadGrant reads a grant and its revision from the stream leader. A missing
// grant gives ErrNotFound. Each other error passes up unchanged.
func (s *Store) ReadGrant(ctx context.Context, key string) (*GrantRecord, uint64, error) {
	v, rev, err := s.grants.kv.EntryFromLeader(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if v == nil {
		return nil, 0, ErrNotFound
	}
	var rec GrantRecord
	if err := json.Unmarshal(v, &rec); err != nil {
		return nil, 0, fmt.Errorf("decode grant %s: %w", key, err)
	}
	return &rec, rev, nil
}

// CreateGrantHeld creates a new grant. The callback calls it only while it
// holds the grants mutex (HoldGrants), so it takes no lock and makes no
// admission count. The first 16 characters of the grant ID must be the owner
// hash. It refuses the grant at ownerGrantLimit live grants of the owner
// (ErrGrantLimit) and above grantCreateMax without the access tokens and the
// refresh history (ErrGrantTooLarge). It sets tx.GrantKey and calls the
// Created hook after the create.
func (s *Store) CreateGrantHeld(ctx context.Context, tx *Tx, rec *GrantRecord) error {
	if !tx.GrantsHeld {
		return errors.New("oauth store: grant create without the grants mutex")
	}
	key, ok := GrantKey(rec.Grant.ID)
	if !ok || rec.Grant.ID[:16] != Owner16(rec.Owner) {
		return fmt.Errorf("oauth store: grant ID %q does not start with the owner hash", rec.Grant.ID)
	}
	n, err := s.OwnerCount(ctx, Owner16(rec.Owner), rec.UserUID, rec.OwnerKind, time.Now())
	if err != nil {
		return err
	}
	if n >= ownerGrantLimit {
		return ErrGrantLimit
	}
	base := *rec
	base.AccessTokens = nil
	base.Refresh.Previous = ""
	b, err := encodeGrant(&base)
	if err != nil {
		return err
	}
	if len(b) > grantCreateMax {
		s.log.Error("oauth store refused a grant above the create limit", "bucket", s.grants.name, "size", len(b))
		return ErrGrantTooLarge
	}
	value, err := encodeGrant(rec)
	if err != nil {
		return err
	}
	if err := s.checkSize(s.grants, value); err != nil {
		return err
	}
	if _, err := s.grants.kv.CreateContext(ctx, key, value); err != nil {
		return err
	}
	tx.GrantKey = key
	if s.Created != nil {
		s.Created(rec, rec.Owner)
	}
	return nil
}

// canonicalScope gives the known scope words, each once, in the order
// mcp:read, mcp:write, offline_access, joined by one space. An unknown word
// gives an error.
func canonicalScope(scope string) (string, error) {
	have := map[string]bool{}
	for _, w := range strings.Fields(scope) {
		switch w {
		case "mcp:read", "mcp:write", "offline_access":
			have[w] = true
		default:
			return "", fmt.Errorf("oauth store: unknown scope word %q", w)
		}
	}
	words := make([]string, 0, len(have))
	for _, w := range []string{"mcp:read", "mcp:write", "offline_access"} {
		if have[w] {
			words = append(words, w)
		}
	}
	return strings.Join(words, " "), nil
}

// AddAccessEntry drops the expired access entries of rec, appends e, and
// then drops the oldest entries above accessEntryMax. The token of a dropped
// entry answers 401.
func AddAccessEntry(rec *GrantRecord, e AccessEntry, now time.Time) {
	kept := make([]AccessEntry, 0, len(rec.AccessTokens)+1)
	for _, a := range rec.AccessTokens {
		if now.Before(a.ExpiresAt) {
			kept = append(kept, a)
		}
	}
	kept = append(kept, e)
	if len(kept) > accessEntryMax {
		kept = kept[len(kept)-accessEntryMax:]
	}
	rec.AccessTokens = kept
}

// PreviousEntry is one replaced refresh token: the first 16 bytes of its
// SHA-256 and the time T of the commit that replaced it.
type PreviousEntry struct {
	Hash []byte
	T    time.Time
}

// PackPrevious packs the list, newest first, into one base64 string. Each
// entry is 16 bytes of hash and 8 bytes of Unix nanoseconds, big endian.
func PackPrevious(list []PreviousEntry) string {
	b := make([]byte, 0, previousEntryLn*len(list))
	for _, e := range list {
		var h [16]byte
		copy(h[:], e.Hash)
		b = append(b, h[:]...)
		b = binary.BigEndian.AppendUint64(b, uint64(e.T.UnixNano()))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// UnpackPrevious unpacks a list that PackPrevious made.
func UnpackPrevious(packed string) ([]PreviousEntry, error) {
	b, err := base64.StdEncoding.DecodeString(packed)
	if err != nil {
		return nil, fmt.Errorf("oauth store: previous list: %w", err)
	}
	if len(b)%previousEntryLn != 0 {
		return nil, errors.New("oauth store: previous list has a partial entry")
	}
	out := make([]PreviousEntry, 0, len(b)/previousEntryLn)
	for i := 0; i < len(b); i += previousEntryLn {
		out = append(out, PreviousEntry{
			Hash: bytes.Clone(b[i : i+16]),
			T:    time.Unix(0, int64(binary.BigEndian.Uint64(b[i+16:i+previousEntryLn]))),
		})
	}
	return out, nil
}

// PushPrevious puts e first and keeps previousMax entries. It gives
// ErrConflict when it would drop an entry that is young at now, and the
// caller answers 503.
func PushPrevious(list string, e PreviousEntry, now time.Time) (string, error) {
	old, err := UnpackPrevious(list)
	if err != nil {
		return "", err
	}
	all := append([]PreviousEntry{e}, old...)
	if len(all) > previousMax {
		for _, d := range all[previousMax:] {
			if now.Sub(d.T) < ReplayWindow {
				return "", ErrConflict
			}
		}
		all = all[:previousMax]
	}
	return PackPrevious(all), nil
}
