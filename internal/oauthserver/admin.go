package oauthserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/userdirectory"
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

// RevokeGrant revokes the grant with the key key. The store hook of the
// commit publishes the revocation and writes its event.
func (s *Server) RevokeGrant(ctx context.Context, key, reason, actor string) error {
	return s.st.Revoke(ctx, key, reason, actor)
}

// RevokeUser revokes each live grant with the owner kind user and the UID of
// user, under each owner key that user names: its name, local:<name> for a
// local account, the OIDC subject and preferred username, and the former
// identifiers. A failed scan stops it before any revocation that the scan
// would count. The first failed revocation stops it too. A revoked grant
// stays revoked, so a repeat revokes the rest. An ldap grant belongs to no
// User object and stays.
func (s *Server) RevokeUser(ctx context.Context, user *v1alpha1.User, reason, actor string) error {
	uid := string(user.UID)
	if uid == "" {
		return nil
	}
	for _, owner := range userOwnerKeys(user) {
		grants, err := s.st.GrantsByOwner(ctx, store.Owner16(owner))
		if err != nil {
			return err
		}
		for _, g := range grants {
			r := g.Record
			if r.OwnerKind != "user" || r.UserUID != uid || r.Grant.RevokedAt != 0 {
				continue
			}
			if err := s.st.Revoke(ctx, g.Key, reason, actor); err != nil {
				return err
			}
		}
	}
	return nil
}

// userOwnerKeys gives each owner key that a grant of user can carry, once.
func userOwnerKeys(user *v1alpha1.User) []string {
	keys := []string{user.Name}
	if user.Labels[v1alpha1.LabelManagedBy] == v1alpha1.ManagedByLocal {
		keys = append(keys, auth.LocalSubjectPrefix+user.Name)
	}
	keys = append(keys,
		user.Annotations[v1alpha1.AnnotationOIDCSubject],
		user.Annotations[v1alpha1.AnnotationOIDCPreferredUsername])
	keys = append(keys, userdirectory.FormerIdentifiers(user)...)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// liveGrant reports whether a grant is not revoked and before its absolute
// expiry.
func liveGrant(r *store.GrantRecord, now time.Time) bool {
	return r.Grant.RevokedAt == 0 && now.Before(r.AbsoluteExpiresAt)
}

// ListClients gives the pending dynamic clients, the active dynamic clients
// with no tombstone, the static clients, and the metadata document clients
// that live grants name. A client with a pending and an active record shows
// one time, from the active record. GrantCount counts the live grants.
func (s *Server) ListClients(ctx context.Context) ([]api.OAuthClientView, error) {
	pending, err := s.st.ListPending(ctx)
	if err != nil {
		return nil, err
	}
	active, err := s.st.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	grants, err := s.st.ListGrants(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	counts := map[string]int{}
	documents := map[string]string{}
	for _, g := range grants {
		r := g.Record
		if !liveGrant(&r, now) {
			continue
		}
		counts[r.Grant.ClientID]++
		if strings.HasPrefix(r.Grant.ClientID, "https://") {
			documents[r.Grant.ClientID] = r.Client.Name
		}
	}
	live := map[string]store.ClientRecord{}
	for _, rec := range active {
		if !rec.Deleted {
			live[rec.ClientID] = rec
		}
	}
	dynamic := func(rec store.ClientRecord, state string) api.OAuthClientView {
		return api.OAuthClientView{
			Key: store.Hash32(rec.ClientID), ID: rec.ClientID, Name: rec.ClientName, Kind: "dynamic", State: state,
			CreatedAt: rec.CreatedAt, LastUsedAt: rec.LastUsedAt, GrantCount: counts[rec.ClientID],
		}
	}
	var out []api.OAuthClientView
	slices.SortFunc(pending, func(a, b store.ClientRecord) int { return strings.Compare(a.ClientID, b.ClientID) })
	for _, rec := range pending {
		if _, ok := live[rec.ClientID]; !ok {
			out = append(out, dynamic(rec, "pending"))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(live)) {
		out = append(out, dynamic(live[id], "active"))
	}
	for _, id := range slices.Sorted(maps.Keys(s.lookup.static)) {
		info := s.lookup.static[id]
		out = append(out, api.OAuthClientView{
			Key: store.Hash32(id), ID: id, Name: info.Name, Kind: "static", State: "static", GrantCount: counts[id],
		})
	}
	for _, id := range slices.Sorted(maps.Keys(documents)) {
		out = append(out, api.OAuthClientView{
			Key: store.Hash32(id), ID: id, Name: documents[id], Kind: "metadataDocument", State: "active", GrantCount: counts[id],
		})
	}
	return out, nil
}

// DeleteClient deletes the client whose key is key and revokes each grant
// of it with the reason client-deleted. The client is found among the
// pending and the active records (tombstones included), the static clients,
// and the client IDs that any grant names. A static client gives
// store.ErrStaticClient. A metadata document client has no record to
// delete. A dynamic client loses its pending record, gets its tombstone, and
// then its grants are revoked: the tombstone already refuses each grant, so
// a failed revocation leaves no live access, and a repeat finds the client
// by its tombstone and revokes the rest.
func (s *Server) DeleteClient(ctx context.Context, key, actor string) error {
	id, err := s.findClient(ctx, key)
	if err != nil {
		return err
	}
	if _, ok := s.lookup.static[id]; ok {
		return store.ErrStaticClient
	}
	if strings.HasPrefix(id, "dcr_") {
		if err := s.st.DeletePending(ctx, id); err != nil {
			return err
		}
		if err := s.st.WriteTombstone(ctx, id); err != nil {
			return err
		}
	}
	grants, err := s.st.ListGrants(ctx)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.Record.Grant.ClientID != id || g.Record.Grant.RevokedAt != 0 {
			continue
		}
		if err := s.st.Revoke(ctx, g.Key, "client-deleted", actor); err != nil {
			return err
		}
	}
	return nil
}

// findClient gives the client ID whose key is key, or store.ErrNotFound.
func (s *Server) findClient(ctx context.Context, key string) (string, error) {
	match := func(id string) bool { return id != "" && store.Hash32(id) == key }
	for id := range s.lookup.static {
		if match(id) {
			return id, nil
		}
	}
	for _, list := range []func(context.Context) ([]store.ClientRecord, error){s.st.ListPending, s.st.ListActive} {
		recs, err := list(ctx)
		if err != nil {
			return "", err
		}
		for _, rec := range recs {
			if match(rec.ClientID) {
				return rec.ClientID, nil
			}
		}
	}
	grants, err := s.st.ListGrants(ctx)
	if err != nil {
		return "", err
	}
	for _, g := range grants {
		if match(g.Record.Grant.ClientID) {
			return g.Record.Grant.ClientID, nil
		}
	}
	return "", store.ErrNotFound
}
