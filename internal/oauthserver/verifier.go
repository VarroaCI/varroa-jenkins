package oauthserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// The limits of the verifier cache.
const (
	// verifyCacheMax is the most cache entries of one replica.
	verifyCacheMax = 10000
	// verifyCacheLife is the longest life of a cache entry, from the leader
	// read of its fill. A replica that misses a revocation message refuses
	// the token at the end of this time.
	verifyCacheLife = 60 * time.Second
	// denyLife is the life of a deny time. It is longer than
	// verifyFillBudget, so each fill that began before a revocation message
	// ends while the deny time lives.
	denyLife = 2 * time.Minute
	// verifyFillBudget bounds one fill. It is shorter than verifyCacheLife
	// and denyLife. The leader read of an answer is then never older than
	// the cache life, and a fill that began before a revocation message
	// always ends while the deny time of the grant lives.
	verifyFillBudget = 30 * time.Second
	// touchEvery is the interval of the lastUsedAt flush.
	touchEvery = time.Minute
	// touchBudget bounds one flush, so a stalled store never delays the next
	// one.
	touchBudget = 30 * time.Second
)

// errInvalid refuses an access token. The middleware answers 401.
var errInvalid = errors.New("invalid token")

var _ auth.OAuthVerifier = (*Verifier)(nil)

// Verifier verifies the OAuth access tokens of the MCP endpoint. One mutex
// guards the cache, its index by grant, the deny times, and the last-use
// times. A fill reads the grant from the stream leader and holds no lock
// during the read.
type Verifier struct {
	st    *store.Store
	users identity.UserReader
	ns    string
	log   *slog.Logger
	// now is the clock of this replica. Tests set another clock.
	now func() time.Time

	mu sync.Mutex
	// cache holds the verified tokens by the hex SHA-256 of the token.
	cache map[string]*verifiedEntry
	// index holds the cache keys of each grant ID.
	index map[string]map[string]struct{}
	// deny holds the time at which this replica got the revocation message
	// of a grant.
	deny map[string]time.Time
	// used holds the time of the last answer for each grant key since the
	// last flush.
	used map[string]time.Time
}

// verifiedEntry is one verified token: its answer, its grant, and the end of
// its cache life.
type verifiedEntry struct {
	claims   auth.Claims
	cred     auth.Credential
	grantID  string
	grantKey string
	deadline time.Time
}

// answer gives a copy of the claims and the credential, so no caller can
// change the cache entry.
func (e *verifiedEntry) answer() (*auth.Claims, auth.Credential) {
	c := e.claims
	c.Groups = slices.Clone(e.claims.Groups)
	c.Extra = maps.Clone(e.claims.Extra)
	cred := e.cred
	cred.Scopes = slices.Clone(e.cred.Scopes)
	return &c, cred
}

// Verifier builds the access token verifier of the server. Each call gives a
// new cache, so the BFF calls it once.
func (s *Server) Verifier() *Verifier {
	return newVerifier(s.st, s.users, s.ns, s.now, s.log)
}

func newVerifier(st *store.Store, users identity.UserReader, ns string, now func() time.Time, logger *slog.Logger) *Verifier {
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Verifier{
		st:    st,
		users: users,
		ns:    ns,
		log:   logger,
		now:   now,
		cache: map[string]*verifiedEntry{},
		index: map[string]map[string]struct{}{},
		deny:  map[string]time.Time{},
		used:  map[string]time.Time{},
	}
}

// Verify answers the claims and the credential of an access token. A live
// cache entry answers with no read. Else a fill reads the grant. A refused
// token gives an error that the middleware answers with 401. A store fault
// gives an error that wraps auth.ErrUnavailable, and the middleware answers
// 503. A fill that takes more than verifyFillBudget gives an error that wraps
// auth.ErrUnavailable. A fill that ends at or after the end of its entry life
// refuses the token.
func (v *Verifier) Verify(ctx context.Context, token string) (*auth.Claims, auth.Credential, error) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])

	v.mu.Lock()
	if e, ok := v.cache[key]; ok && v.now().Before(e.deadline) {
		v.used[e.grantKey] = v.now()
		v.mu.Unlock()
		claims, cred := e.answer()
		return claims, cred, nil
	}
	v.mu.Unlock()

	// The fill start time comes before each read. A revocation message that
	// this replica gets at or after it refuses the fill.
	start := v.now()
	fillCtx, cancel := context.WithTimeout(ctx, verifyFillBudget)
	e, err := v.fill(fillCtx, token, key)
	cancel()
	if err != nil {
		return nil, auth.Credential{}, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	if now.Sub(start) > verifyFillBudget {
		return nil, auth.Credential{}, fmt.Errorf("%w: the token check took more than %s", auth.ErrUnavailable, verifyFillBudget)
	}
	if d, ok := v.deny[e.grantID]; ok && !d.Before(start) && now.Sub(d) < denyLife {
		return nil, auth.Credential{}, errInvalid
	}
	if !now.Before(e.deadline) {
		return nil, auth.Credential{}, errInvalid
	}
	v.insert(key, e, now)
	v.used[e.grantKey] = now
	claims, cred := e.answer()
	return claims, cred, nil
}

// insert stores e under key. The caller holds mu. An entry whose life has
// already ended is not stored. At verifyCacheMax entries, insert first
// drops the expired entries; when the cache is still full, it stores
// nothing and adds no index key.
func (v *Verifier) insert(key string, e *verifiedEntry, now time.Time) {
	if !now.Before(e.deadline) {
		return
	}
	if _, ok := v.cache[key]; !ok && len(v.cache) >= verifyCacheMax {
		v.dropExpired(now)
		if len(v.cache) >= verifyCacheMax {
			return
		}
	}
	v.cache[key] = e
	keys := v.index[e.grantID]
	if keys == nil {
		keys = map[string]struct{}{}
		v.index[e.grantID] = keys
	}
	keys[key] = struct{}{}
}

// dropExpired removes each expired cache entry and its index key. The
// caller holds mu.
func (v *Verifier) dropExpired(now time.Time) {
	for key, e := range v.cache {
		if now.Before(e.deadline) {
			continue
		}
		delete(v.cache, key)
		if keys := v.index[e.grantID]; keys != nil {
			delete(keys, key)
			if len(keys) == 0 {
				delete(v.index, e.grantID)
			}
		}
	}
}

// fill verifies a token with a leader read of its grant. A token of another
// form makes no read.
func (v *Verifier) fill(ctx context.Context, token, hash string) (*verifiedEntry, error) {
	id, ok := store.TokenGrantID("vma_", token)
	if !ok {
		return nil, errInvalid
	}
	key, _ := store.GrantKey(id)
	leaderRead := v.now()
	rec, _, err := v.st.ReadGrant(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read grant: %v", auth.ErrUnavailable, err)
	}
	now := v.now()
	if rec.Grant.RevokedAt != 0 || !now.Before(rec.AbsoluteExpiresAt) {
		return nil, errInvalid
	}
	entry := matchAccess(rec.AccessTokens, hash)
	if entry == nil || !now.Before(entry.ExpiresAt) || !entry.Canonical {
		return nil, errInvalid
	}
	if strings.HasPrefix(rec.Grant.ClientID, "dcr_") {
		if _, _, err := v.st.Client(ctx, rec.Grant.ClientID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, errInvalid
			}
			return nil, fmt.Errorf("%w: read client: %v", auth.ErrUnavailable, err)
		}
	}
	u, err := ownerCheck(ctx, v.users, v.ns, rec)
	if errors.Is(err, store.ErrOwnerGone) {
		return nil, errInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("%w: owner check: %v", auth.ErrUnavailable, err)
	}
	groups := []string{}
	if rec.OwnerKind == "user" {
		if u == nil {
			return nil, errInvalid
		}
		name := rec.Identity.PreferredUsername
		if name == "" {
			name = rec.Identity.Sub
		}
		groups, err = identity.OwnerGroups(ctx, v.users, u, name)
		if err != nil {
			return nil, fmt.Errorf("%w: groups: %v", auth.ErrUnavailable, err)
		}
	}
	claims := auth.Claims{
		Subject:           rec.Identity.Sub,
		Email:             rec.Identity.Email,
		Name:              rec.Identity.Name,
		PreferredUsername: rec.Identity.PreferredUsername,
		Groups:            groups,
		Extra:             maps.Clone(rec.Identity.Extra),
	}
	if auth.ReservedSubject(&claims) {
		return nil, errInvalid
	}
	deadline := leaderRead.Add(verifyCacheLife)
	if entry.ExpiresAt.Before(deadline) {
		deadline = entry.ExpiresAt
	}
	if rec.AbsoluteExpiresAt.Before(deadline) {
		deadline = rec.AbsoluteExpiresAt
	}
	return &verifiedEntry{
		claims: claims,
		cred: auth.Credential{
			Kind:       auth.CredentialOAuth,
			ClientID:   rec.Grant.ClientID,
			ClientName: rec.Client.Name,
			GrantID:    id,
			Scopes:     strings.Fields(entry.Scope),
		},
		grantID:  id,
		grantKey: key,
		deadline: deadline,
	}, nil
}

// matchAccess gives the access entry whose hash equals hash. The compare
// takes constant time for each entry.
func matchAccess(entries []store.AccessEntry, hash string) *store.AccessEntry {
	for i := range entries {
		if subtle.ConstantTimeCompare([]byte(entries[i].Hash), []byte(hash)) == 1 {
			return &entries[i]
		}
	}
	return nil
}

// revoked handles one message of bus.OAuthRevokedSubject.
func (v *Verifier) revoked(data []byte) {
	var msg struct {
		GrantID string `json:"grantId"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		v.log.Warn("oauth verifier ignored a revocation message that does not decode", "error", err)
		return
	}
	if _, ok := store.GrantKey(msg.GrantID); !ok {
		v.log.Warn("oauth verifier ignored a revocation message with a bad grant ID")
		return
	}
	v.denyGrant(msg.GrantID)
}

// denyGrant drops each cache entry of the grant and writes now as its deny
// time. It also drops each deny time older than denyLife.
func (v *Verifier) denyGrant(grantID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	for key := range v.index[grantID] {
		delete(v.cache, key)
	}
	delete(v.index, grantID)
	for id, t := range v.deny {
		if now.Sub(t) >= denyLife {
			delete(v.deny, id)
		}
	}
	v.deny[grantID] = now
}

// Start subscribes to bus.OAuthRevokedSubject with no queue group, so each
// replica gets each message, and starts the lastUsedAt flush. Both stop when
// ctx ends.
func (v *Verifier) Start(ctx context.Context, conn *bus.Conn) error {
	sub, err := conn.SubscribeData(bus.OAuthRevokedSubject, v.revoked)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(touchEvery)
	go func() {
		defer ticker.Stop()
		v.run(ctx, ticker.C)
		_ = sub.Unsubscribe()
	}()
	return nil
}

// run flushes the last-use times at each tick until ctx ends.
func (v *Verifier) run(ctx context.Context, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			v.flush(ctx)
		}
	}
}

// flush writes the last-use time of each grant that answered since the last
// flush. TouchLastUsed skips each failure, so a flush never blocks a token.
func (v *Verifier) flush(ctx context.Context) {
	v.mu.Lock()
	used := v.used
	v.used = map[string]time.Time{}
	v.mu.Unlock()
	if len(used) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, touchBudget)
	defer cancel()
	for key, t := range used {
		v.st.TouchLastUsed(fctx, key, t)
	}
}
