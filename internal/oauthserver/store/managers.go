package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// ClientInfo describes one client of any kind: "static", "dynamic", or
// "metadataDocument".
type ClientInfo struct {
	ID           string
	Name         string
	Kind         string
	Verified     bool
	IDHost       string
	RedirectURIs []string
	GrantTypes   []string
}

// Managers implements the go-oidc managers over the store. Each method reads
// the Tx of the request context. The client lookup, the owner check, and the
// refresh-token maker are functions, because this package cannot import the
// package that holds them. A grant that a manager gives to the library is a
// copy, so a change by the library never reaches Tx.Grant, the value of the
// leader read.
type Managers struct {
	S *Store
	// Canonical is the canonical resource, <issuer>/api/v1/mcp.
	Canonical string
	// Lookup gives a client. It gives goidc.ErrNotFound for an unknown client.
	Lookup func(ctx context.Context, id string) (*ClientInfo, error)
	// Owner gives nil, ErrOwnerGone, or ErrOwnerRead.
	Owner func(ctx context.Context, g *GrantRecord) error
	// NewRefreshToken makes a refresh token of the grant. Random bytes cannot
	// fail, so it gives no error.
	NewRefreshToken func(ctx context.Context, grantID string) string
	// MaxLifetime is refreshMaxLifetime: AbsoluteExpiresAt is CreatedAt plus
	// MaxLifetime.
	MaxLifetime time.Duration
	// IdleLifetime is refreshIdleLifetime, the idle expiry of a refresh token.
	IdleLifetime time.Duration
}

var (
	_ goidc.GrantManager        = (*Managers)(nil)
	_ goidc.AuthManager         = (*Managers)(nil)
	_ goidc.RefreshTokenManager = (*Managers)(nil)
	_ goidc.OpaqueTokenManager  = (*Managers)(nil)
	_ goidc.DCRManager          = (*Managers)(nil)
)

var (
	errNoTx  = errors.New("oauth store: no request transaction")
	errRoute = errors.New("oauth store: no write on this route")
)

const mcpScopeIDs = "mcp:read mcp:write offline_access"

func txOf(ctx context.Context) (*Tx, error) {
	tx, ok := TxFrom(ctx)
	if !ok {
		return nil, errNoTx
	}
	return tx, nil
}

func hash16(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return bytes.Clone(sum[:16])
}

// readGrantFault reads a grant. A missing grant gives goidc.ErrNotFound. A
// read error sets tx.Fault and passes up.
func (m *Managers) readGrantFault(ctx context.Context, tx *Tx, key string) (*GrantRecord, error) {
	rec, _, err := m.S.ReadGrant(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return nil, goidc.ErrNotFound
	}
	if err != nil {
		tx.Fault = true
		return nil, err
	}
	return rec, nil
}

// Grant implements goidc.GrantManager.
func (m *Managers) Grant(ctx context.Context, id string) (*goidc.Grant, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	key, ok := GrantKey(id)
	if !ok {
		return nil, goidc.ErrNotFound
	}
	rec, err := m.readGrantFault(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	g := rec.Grant
	return &g, nil
}

// Session implements goidc.AuthManager. It keeps the revision of req.<id> in
// the Tx.
func (m *Managers) Session(ctx context.Context, id string) (*goidc.AuthnSession, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	_, raw, rev, err := m.S.ReadRequest(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, goidc.ErrNotFound
	}
	if err != nil {
		tx.Fault = true
		return nil, err
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		tx.Fault = true
		return nil, err
	}
	tx.setRevision(requestKey(id), rev)
	return &as, nil
}

// Client implements goidc.DCRManager. At the callback it copies the snapshot
// of the request and makes no lookup. It gives a new goidc.Client for each
// call and shares no slice with the lookup. RedirectURIs is the redirect URI
// of the Tx when it is set, else the registered list.
func (m *Managers) Client(ctx context.Context, id string) (*goidc.Client, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	var info ClientInfo
	switch {
	case tx.Route == "callback" && tx.Snapshot != nil:
		if tx.Snapshot.ID != id {
			return nil, goidc.ErrNotFound
		}
		snap := tx.Snapshot
		info = ClientInfo{ID: snap.ID, Name: snap.Name, Kind: snap.Kind, Verified: snap.Verified,
			IDHost: snap.IDHost, RedirectURIs: []string{snap.RedirectURI}, GrantTypes: snap.GrantTypes}
	case m.Lookup == nil:
		return nil, goidc.ErrNotFound
	default:
		found, err := m.Lookup(ctx, id)
		if errors.Is(err, goidc.ErrNotFound) {
			return nil, goidc.ErrNotFound
		}
		if err != nil {
			tx.Fault = true
			return nil, err
		}
		info = *found
	}
	grantTypes := make([]goidc.GrantType, 0, len(info.GrantTypes))
	for _, gt := range info.GrantTypes {
		grantTypes = append(grantTypes, goidc.GrantType(gt))
	}
	redirects := slices.Clone(info.RedirectURIs)
	if tx.RedirectURI != "" {
		redirects = []string{tx.RedirectURI}
	}
	return &goidc.Client{
		ID: info.ID,
		ClientMeta: goidc.ClientMeta{
			Name:             info.Name,
			ApplicationType:  goidc.ApplicationTypeWeb,
			RedirectURIs:     redirects,
			GrantTypes:       grantTypes,
			ResponseTypes:    []goidc.ResponseType{goidc.ResponseTypeCode},
			ScopeIDs:         mcpScopeIDs,
			TokenAuthnMethod: goidc.AuthnMethodNone,
		},
	}, nil
}

// GrantByAuthCode implements goidc.AuthManager. It reads the code index and
// the grant from the leader and applies the owner check before it gives the
// grant. A read error and an owner read error set tx.Fault and give
// goidc.ErrNotFound; the wrapper answers 503 before it reads the library
// answer. A failed owner check gives goidc.ErrNotFound and writes nothing.
// For a live grant whose client declares refresh_token, it makes the refresh
// token in memory and stages its hash and its idle expiry.
func (m *Managers) GrantByAuthCode(ctx context.Context, code string) (*goidc.Grant, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	idx, err := m.S.ReadCode(ctx, Hash32(code))
	if errors.Is(err, ErrNotFound) {
		return nil, goidc.ErrNotFound
	}
	if err != nil {
		tx.Fault = true
		return nil, goidc.ErrNotFound
	}
	key, ok := GrantKey(idx.GrantID)
	if !ok {
		return nil, goidc.ErrNotFound
	}
	rec, rev, err := m.S.ReadGrant(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return nil, goidc.ErrNotFound
	}
	if err != nil {
		tx.Fault = true
		return nil, goidc.ErrNotFound
	}
	if m.Owner != nil {
		if err := m.Owner(ctx, rec); err != nil {
			if !errors.Is(err, ErrOwnerGone) {
				tx.Fault = true
			}
			return nil, goidc.ErrNotFound
		}
	}
	tx.Grant = rec
	tx.GrantKey = key
	tx.setRevision(key, rev)
	g := rec.Grant
	now := time.Now()
	live := rec.Grant.RevokedAt == 0 && now.Before(rec.AbsoluteExpiresAt)
	if live && m.NewRefreshToken != nil && slices.Contains(rec.Client.GrantTypes, string(goidc.GrantRefreshToken)) {
		t := m.NewRefreshToken(ctx, g.ID)
		exp := now.Add(m.IdleLifetime)
		if exp.After(rec.AbsoluteExpiresAt) {
			exp = rec.AbsoluteExpiresAt
		}
		g.RefreshToken = t
		g.RefreshTokenExpiresAt = int(exp.Unix())
		tx.Stage.RefreshCurrent = hash16(t)
		tx.Stage.RefreshExpiresAt = int(exp.Unix())
	}
	return &g, nil
}

// GrantByRefreshToken implements goidc.RefreshTokenManager. On the refresh
// route it gives the grant that the refresh gate read. On the revoke route
// it gives the grant whose current or previous refresh hash matches t, and
// it rotates nothing. Each other route and each other form give
// goidc.ErrNotFound.
func (m *Managers) GrantByRefreshToken(ctx context.Context, t string) (*goidc.Grant, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	switch tx.Route {
	case "refresh":
		if tx.Grant == nil {
			return nil, goidc.ErrNotFound
		}
		g := tx.Grant.Grant
		g.RefreshToken = t
		return &g, nil
	case "revoke":
		id, ok := TokenGrantID("vmr_", t)
		if !ok {
			return nil, goidc.ErrNotFound
		}
		key, _ := GrantKey(id)
		rec, err := m.readGrantFault(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		h := hash16(t)
		match := len(rec.Refresh.Current) > 0 && bytes.Equal(h, rec.Refresh.Current)
		if !match {
			prev, err := UnpackPrevious(rec.Refresh.Previous)
			if err != nil {
				tx.Fault = true
				return nil, err
			}
			match = slices.ContainsFunc(prev, func(e PreviousEntry) bool { return bytes.Equal(h, e.Hash) })
		}
		if !match {
			return nil, goidc.ErrNotFound
		}
		g := rec.Grant
		return &g, nil
	default:
		return nil, goidc.ErrNotFound
	}
}

// Token implements goidc.OpaqueTokenManager. Only the revoke route reads a
// token: it gives the access entry of the grant whose hash matches id,
// expired or not.
func (m *Managers) Token(ctx context.Context, id string) (*goidc.Token, error) {
	tx, err := txOf(ctx)
	if err != nil {
		return nil, err
	}
	if tx.Route != "revoke" {
		return nil, goidc.ErrNotFound
	}
	gid, ok := TokenGrantID("vma_", id)
	if !ok {
		return nil, goidc.ErrNotFound
	}
	key, _ := GrantKey(gid)
	rec, err := m.readGrantFault(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(id))
	h := hex.EncodeToString(sum[:])
	for _, e := range rec.AccessTokens {
		if e.Hash != h {
			continue
		}
		return &goidc.Token{
			ID:        id,
			GrantID:   rec.Grant.ID,
			ClientID:  rec.Grant.ClientID,
			Subject:   rec.Grant.Subject,
			ExpiresAt: int(e.ExpiresAt.Unix()),
			RevokedAt: rec.Grant.RevokedAt,
			Format:    goidc.TokenFormatOpaque,
			Scopes:    e.Scope,
		}, nil
	}
	return nil, goidc.ErrNotFound
}

// SaveSession implements goidc.AuthManager. The authorize route creates the
// request. Each other route writes it at the revision in the Tx and keeps the
// new revision there. An error sets tx.Fault.
func (m *Managers) SaveSession(ctx context.Context, s *goidc.AuthnSession) error {
	tx, err := txOf(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		tx.Fault = true
		return err
	}
	if tx.Route == "authorize" {
		err = m.S.CreateRequest(ctx, s.ID, raw)
	} else {
		var rev uint64
		rev, err = m.S.UpdateRequest(ctx, s.ID, raw, tx.Revisions[requestKey(s.ID)])
		if err == nil {
			tx.setRevision(requestKey(s.ID), rev)
		}
	}
	if err != nil {
		tx.Fault = true
		return err
	}
	return nil
}

// SaveGrant implements goidc.GrantManager. The callback creates the grant
// and its code index. A library revocation writes at once: on the code route
// with the reason code-reuse, on the revoke route with the reason client. On
// the code and refresh routes each other save stages the change in the Tx
// and writes nothing.
func (m *Managers) SaveGrant(ctx context.Context, g *goidc.Grant) error {
	tx, err := txOf(ctx)
	if err != nil {
		return err
	}
	switch {
	case tx.Route == "callback":
		return m.createGrant(ctx, tx, g)
	case g.RevokedAt != 0 && tx.Route == "code":
		key, ok := GrantKey(g.ID)
		if !ok {
			return goidc.ErrNotFound
		}
		if err := m.S.Revoke(ctx, key, "code-reuse", ""); err != nil {
			m.S.log.Error("oauth store could not revoke a grant", "bucket", bus.OAuthGrantsBucket, "reason", "code-reuse", "error", err)
		}
		return nil
	case g.RevokedAt != 0 && tx.Route == "revoke":
		key, ok := GrantKey(g.ID)
		if !ok {
			return goidc.ErrNotFound
		}
		if err := m.S.Revoke(ctx, key, "client", ""); err != nil {
			tx.RevokeFailed = true
			return err
		}
		return nil
	case tx.Route == "code":
		tx.Stage.ConsumedAt = g.AuthCodeConsumedAt
		tx.Stage.JWKThumbprint = g.JWKThumbprint
		tx.Stage.CertThumbprint = g.CertThumbprint
		return nil
	case tx.Route == "refresh":
		tx.Stage.RefreshCurrent = hash16(g.RefreshToken)
		tx.Stage.RefreshExpiresAt = g.RefreshTokenExpiresAt
		return nil
	default:
		return errRoute
	}
}

// createGrant builds the grant record at the callback from the grant of the
// library, the decider, and the snapshot. The record holds the canonical
// scope and no code, refresh token, or request store. A grant at the owner
// limit sets tx.Refusal to grant_limit, a grant above the create limit sets
// it to server_error, and each other error sets tx.Fault.
func (m *Managers) createGrant(ctx context.Context, tx *Tx, g *goidc.Grant) error {
	if tx.Decider == nil || tx.Snapshot == nil {
		tx.Fault = true
		return errors.New("oauth store: callback grant without a decider or a snapshot")
	}
	code := g.AuthCode
	scope, err := canonicalScope(g.Scopes)
	if err != nil {
		tx.Fault = true
		return err
	}
	now := time.Now()
	d := tx.Decider
	snap := *tx.Snapshot
	snap.GrantTypes = slices.Clone(snap.GrantTypes)
	rec := &GrantRecord{
		Grant:     *g,
		Owner:     d.Owner,
		OwnerKind: d.OwnerKind,
		UserRef:   d.UserRef,
		UserUID:   d.UserUID,
		Client:    snap,
		Identity: Identity{
			Sub:               d.Sub,
			Email:             d.Email,
			Name:              d.Name,
			PreferredUsername: d.PreferredUsername,
			Extra:             maps.Clone(d.Extra),
		},
		CreatedAt:         now,
		AbsoluteExpiresAt: now.Add(m.MaxLifetime),
	}
	rec.Grant.AuthCode = ""
	rec.Grant.RefreshToken = ""
	rec.Grant.Store = nil
	rec.Grant.Scopes = scope
	if err := m.S.CreateGrantHeld(ctx, tx, rec); err != nil {
		switch {
		case errors.Is(err, ErrGrantLimit):
			tx.Refusal = "grant_limit"
		case errors.Is(err, ErrGrantTooLarge):
			tx.Refusal = "server_error"
		default:
			tx.Fault = true
		}
		return err
	}
	if err := m.S.CreateCode(ctx, Hash32(code), g.ID); err != nil {
		tx.Fault = true
		return err
	}
	return nil
}

// SaveToken implements goidc.OpaqueTokenManager. On the code and refresh
// routes it stages the access entry of the token, with the canonical scope,
// and writes nothing.
func (m *Managers) SaveToken(ctx context.Context, t *goidc.Token) error {
	tx, err := txOf(ctx)
	if err != nil {
		return err
	}
	if tx.Route != "code" && tx.Route != "refresh" {
		return errRoute
	}
	scope, err := canonicalScope(t.Scopes)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(t.ID))
	tx.Stage.Access = &AccessEntry{
		Hash:      hex.EncodeToString(sum[:]),
		ExpiresAt: time.Unix(int64(t.ExpiresAt), 0),
		Scope:     scope,
		Canonical: slices.Contains(t.Resources, m.Canonical),
	}
	return nil
}

// SaveClient implements goidc.DCRManager. It writes nothing: the
// registration route stores a dynamic client, so no registration access
// token exists.
func (m *Managers) SaveClient(context.Context, *goidc.Client) error {
	return errors.New("oauth store: the library registers no client")
}

// DeleteClient implements goidc.DCRManager. It writes nothing: no RFC 7592
// route reaches it.
func (m *Managers) DeleteClient(context.Context, string) error {
	return errors.New("oauth store: the library deletes no client")
}
