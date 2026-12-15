package oauthserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
	natsserver "github.com/nats-io/nats-server/v2/server"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// TestVerifier checks the access token verifier of the MCP endpoint (R37,
// R38, R39).
func TestVerifier(t *testing.T) {
	t.Run("fill", verifierFill)
	t.Run("cache", verifierCache)
}

// verifierClock is the clock of one test replica.
type verifierClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *verifierClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *verifierClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// verifierUsers holds User and Group objects. err answers each user read
// and listErr each group list. onGet runs inside each user read, after the
// leader read of the grant and before the insert of the fill.
type verifierUsers struct {
	mu      sync.Mutex
	users   map[string]*v1alpha1.User
	groups  []*v1alpha1.Group
	err     error
	listErr error
	calls   int
	onGet   func()
}

func (f *verifierUsers) GetUserCRD(_ context.Context, name, _ string) (*v1alpha1.User, error) {
	f.mu.Lock()
	f.calls++
	hook, err, u := f.onGet, f.err, f.users[name]
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
	}
	return u, nil
}

func (f *verifierUsers) ListGroupCRDs(context.Context) ([]*v1alpha1.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groups, f.listErr
}

func (f *verifierUsers) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *verifierUsers) set(fn func(f *verifierUsers)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// verifierHarness is one embedded NATS server, one store, and the verifier
// of one replica with its own clock.
type verifierHarness struct {
	srv   *natsserver.Server
	conn  *bus.Conn
	st    *store.Store
	users *verifierUsers
	clock *verifierClock
	v     *Verifier
}

func newVerifierHarness(t *testing.T) *verifierHarness {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(srv.Shutdown)
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	st, err := store.New(conn, store.Config{})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	clock := &verifierClock{t: time.Now().Truncate(time.Second)}
	users := &verifierUsers{users: map[string]*v1alpha1.User{
		"alice": {
			ObjectMeta: metav1.ObjectMeta{Name: "alice", UID: types.UID("uid-1")},
			Status:     v1alpha1.UserStatus{ObservedGroups: []string{"idp-admins"}},
		},
	}}
	return &verifierHarness{
		srv:   srv,
		conn:  conn,
		st:    st,
		users: users,
		clock: clock,
		v:     newVerifier(st, users, "ns", clock.now, slog.New(slog.DiscardHandler)),
	}
}

// userGrant is a grant of the User object alice for a static client, with no
// access entry.
func (h *verifierHarness) userGrant() *store.GrantRecord {
	now := h.clock.now()
	return &store.GrantRecord{
		Grant:     goidc.Grant{ClientID: "static-client", Scopes: "mcp:read mcp:write"},
		Owner:     "alice",
		OwnerKind: "user",
		UserRef:   "alice",
		UserUID:   "uid-1",
		Client:    store.Snapshot{ID: "static-client", Name: "Example Client", Kind: "static", Verified: true},
		Identity: store.Identity{
			Sub:               "oidc-sub-alice",
			Email:             "alice@example.com",
			Name:              "Alice",
			PreferredUsername: "alice",
			Extra:             map[string]string{"department": "ops"},
		},
		CreatedAt:         now,
		AbsoluteExpiresAt: now.Add(90 * 24 * time.Hour),
	}
}

// ldapGrant is a grant of the ldap user bob, with no access entry.
func (h *verifierHarness) ldapGrant() *store.GrantRecord {
	rec := h.userGrant()
	rec.Owner = "bob"
	rec.OwnerKind = "ldap"
	rec.UserRef = ""
	rec.UserUID = ""
	rec.Identity = store.Identity{Sub: "bob", Email: "bob@example.com", Name: "Bob", PreferredUsername: "bob"}
	return rec
}

// newToken gives a new access token of rec and its access entry: canonical,
// with the scope of the grant, for one hour.
func (h *verifierHarness) newToken(rec *store.GrantRecord) (string, store.AccessEntry) {
	token := "vma_" + rec.Grant.ID + "_" + randomToken()
	sum := sha256.Sum256([]byte(token))
	return token, store.AccessEntry{
		Hash:      hex.EncodeToString(sum[:]),
		ExpiresAt: h.clock.now().Add(time.Hour),
		Scope:     rec.Grant.Scopes,
		Canonical: true,
	}
}

// put creates rec in the store and answers its key. It gives rec a grant ID
// with the owner hash of rec.Owner.
func (h *verifierHarness) put(t *testing.T, rec *store.GrantRecord) string {
	t.Helper()
	ctx := context.Background()
	tx := &store.Tx{Route: "callback"}
	release, err := h.st.HoldGrants(ctx, tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := h.st.CreateGrantHeld(ctx, tx, rec); err != nil {
		t.Fatalf("create grant: %v", err)
	}
	return tx.GrantKey
}

// grantWithToken stores rec with one access entry and answers the token.
// edit changes the entry before the create.
func (h *verifierHarness) grantWithToken(t *testing.T, rec *store.GrantRecord, edit func(*store.AccessEntry)) string {
	t.Helper()
	rec.Grant.ID = store.Owner16(rec.Owner) + random16Hex()
	token, entry := h.newToken(rec)
	if edit != nil {
		edit(&entry)
	}
	rec.AccessTokens = append(rec.AccessTokens, entry)
	h.put(t, rec)
	return token
}

func verifierFill(t *testing.T) {
	ctx := context.Background()

	t.Run("valid token", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		claims, cred, err := h.v.Verify(ctx, token)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		wantClaims := &auth.Claims{
			Subject: "oidc-sub-alice", Email: "alice@example.com", Name: "Alice", PreferredUsername: "alice",
			Groups: []string{"idp-admins"}, Extra: map[string]string{"department": "ops"},
		}
		if !reflect.DeepEqual(claims, wantClaims) {
			t.Fatalf("claims %+v, want %+v", claims, wantClaims)
		}
		wantCred := auth.Credential{
			Kind: auth.CredentialOAuth, ClientID: "static-client", ClientName: "Example Client",
			GrantID: rec.Grant.ID, Scopes: []string{"mcp:read", "mcp:write"},
		}
		if !reflect.DeepEqual(cred, wantCred) {
			t.Fatalf("credential %+v, want %+v", cred, wantCred)
		}
	})

	t.Run("ldap grant answers the stored identity with no group", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.ldapGrant(), nil)
		claims, cred, err := h.v.Verify(ctx, token)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		want := &auth.Claims{Subject: "bob", Email: "bob@example.com", Name: "Bob", PreferredUsername: "bob", Groups: []string{}}
		if !reflect.DeepEqual(claims, want) || cred.Kind != auth.CredentialOAuth {
			t.Fatalf("claims %+v credential %+v, want %+v", claims, cred, want)
		}
		if n := h.users.reads(); n != 0 {
			t.Fatalf("user reads %d, want 0", n)
		}
	})

	t.Run("groups of a local User object", func(t *testing.T) {
		h := newVerifierHarness(t)
		h.users.set(func(f *verifierUsers) {
			f.users["carol"] = &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{
				Name: "carol", UID: types.UID("uid-3"),
				Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal},
			}}
			f.groups = []*v1alpha1.Group{
				{ObjectMeta: metav1.ObjectMeta{Name: "ops"}, Spec: v1alpha1.GroupSpec{Members: []string{"carol"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "dev"}, Spec: v1alpha1.GroupSpec{Members: []string{"dave"}}},
			}
		})
		rec := h.userGrant()
		rec.Owner, rec.UserRef, rec.UserUID = "local:carol", "carol", "uid-3"
		rec.Identity = store.Identity{Sub: "local:carol", PreferredUsername: "local:carol"}
		token := h.grantWithToken(t, rec, nil)
		claims, _, err := h.v.Verify(ctx, token)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if !reflect.DeepEqual(claims.Groups, []string{"ops"}) {
			t.Fatalf("groups %v, want [ops]", claims.Groups)
		}
	})

	t.Run("entry scope", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), func(e *store.AccessEntry) { e.Scope = "mcp:read" })
		_, cred, err := h.v.Verify(ctx, token)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if !reflect.DeepEqual(cred.Scopes, []string{"mcp:read"}) || cred.MayWrite() {
			t.Fatalf("scopes %v, want [mcp:read] with no write", cred.Scopes)
		}
	})

	refused := []struct {
		name  string
		grant func(h *verifierHarness) *store.GrantRecord
		entry func(e *store.AccessEntry)
		after func(t *testing.T, h *verifierHarness, rec *store.GrantRecord)
	}{
		{name: "owner with another UID", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.UserUID = "uid-2"
			return rec
		}},
		{name: "missing owner object", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.UserRef = "bob"
			return rec
		}},
		{name: "unknown owner kind", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.OwnerKind = "group"
			return rec
		}},
		{name: "ldap grant with a UID", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.ldapGrant()
			rec.UserUID = "uid-1"
			return rec
		}},
		{name: "revoked grant", after: func(t *testing.T, h *verifierHarness, rec *store.GrantRecord) {
			key, _ := store.GrantKey(rec.Grant.ID)
			if err := h.st.Revoke(context.Background(), key, "user", "alice"); err != nil {
				t.Fatalf("revoke: %v", err)
			}
		}},
		{name: "past absoluteExpiresAt", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.AbsoluteExpiresAt = h.clock.now()
			return rec
		}},
		{name: "expired entry", entry: func(e *store.AccessEntry) { e.ExpiresAt = e.ExpiresAt.Add(-time.Hour) }},
		{name: "entry not for the canonical resource", entry: func(e *store.AccessEntry) { e.Canonical = false }},
		{name: "agent subject", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.ldapGrant()
			rec.Identity.Sub = auth.ReservedSubjectPrefix + "ns/team/a"
			return rec
		}},
		{name: "dynamic client gone", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.Grant.ClientID = "dcr_gone"
			rec.Client.ID = "dcr_gone"
			return rec
		}},
		{name: "dynamic client tombstone", grant: func(h *verifierHarness) *store.GrantRecord {
			rec := h.userGrant()
			rec.Grant.ClientID = "dcr_deleted"
			rec.Client.ID = "dcr_deleted"
			return rec
		}, after: func(t *testing.T, h *verifierHarness, _ *store.GrantRecord) {
			h.activeClient(t, "dcr_deleted")
			if err := h.st.WriteTombstone(context.Background(), "dcr_deleted"); err != nil {
				t.Fatalf("tombstone: %v", err)
			}
		}},
	}
	for _, tc := range refused {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			h := newVerifierHarness(t)
			rec := h.userGrant()
			if tc.grant != nil {
				rec = tc.grant(h)
			}
			token := h.grantWithToken(t, rec, tc.entry)
			if tc.after != nil {
				tc.after(t, h, rec)
			}
			claims, cred, err := h.v.Verify(ctx, token)
			if !errors.Is(err, errInvalid) || claims != nil || !reflect.DeepEqual(cred, auth.Credential{}) {
				t.Fatalf("Verify = %v, %+v, %v; want errInvalid", claims, cred, err)
			}
			if len(h.v.cache) != 0 {
				t.Fatalf("cache holds %d entries, want 0", len(h.v.cache))
			}
		})
	}

	t.Run("dynamic client that is active passes", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		rec.Grant.ClientID, rec.Client.ID = "dcr_live", "dcr_live"
		token := h.grantWithToken(t, rec, nil)
		h.activeClient(t, "dcr_live")
		if _, cred, err := h.v.Verify(ctx, token); err != nil || cred.ClientID != "dcr_live" {
			t.Fatalf("Verify = %+v, %v", cred, err)
		}
	})

	t.Run("dynamic client that is still pending passes", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		rec.Grant.ClientID, rec.Client.ID = "dcr_pending", "dcr_pending"
		token := h.grantWithToken(t, rec, nil)
		pending := &store.ClientRecord{ClientID: "dcr_pending", ClientName: "Dynamic", RedirectURIs: []string{"http://127.0.0.1/cb"}, CreatedAt: time.Now()}
		if err := h.st.CreatePending(ctx, pending); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		if _, cred, err := h.v.Verify(ctx, token); err != nil || cred.ClientID != "dcr_pending" {
			t.Fatalf("Verify = %+v, %v", cred, err)
		}
	})

	t.Run("refused/unknown grant", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		rec.Grant.ID = store.Owner16(rec.Owner) + random16Hex()
		token, _ := h.newToken(rec)
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify error %v, want errInvalid", err)
		}
	})

	t.Run("refused/tampered token", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		last := token[len(token)-1]
		swap := byte('A')
		if last == 'A' {
			swap = 'B'
		}
		tampered := token[:len(token)-1] + string(swap)
		if _, _, err := h.v.Verify(ctx, tampered); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify error %v, want errInvalid", err)
		}
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify of the real token: %v", err)
		}
	})

	t.Run("malformed token makes no read", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		// With the server gone, each read fails. A refusal with errInvalid
		// therefore proves that no read happened.
		h.conn.Close()
		h.srv.Shutdown()
		for _, bad := range []string{
			"vma_short",
			strings.Replace(token, "vma_", "vmr_", 1),
			token + "x",
			"vma_G" + token[len("vma_")+1:],
			"vma_" + rec.Grant.ID + "." + token[len("vma_")+33:],
		} {
			if _, _, err := h.v.Verify(ctx, bad); !errors.Is(err, errInvalid) {
				t.Fatalf("Verify(%d bytes) error %v, want errInvalid", len(bad), err)
			}
		}
	})

	t.Run("store down gives ErrUnavailable", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		h.srv.Shutdown()
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, _, err := h.v.Verify(dctx, token); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify error %v, want ErrUnavailable", err)
		}
	})

	t.Run("owner read error gives ErrUnavailable", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		h.users.set(func(f *verifierUsers) { f.err = errors.New("api server down") })
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify error %v, want ErrUnavailable", err)
		}
	})

	t.Run("group list error gives ErrUnavailable", func(t *testing.T) {
		h := newVerifierHarness(t)
		h.users.set(func(f *verifierUsers) {
			f.users["carol"] = &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{
				Name: "carol", UID: types.UID("uid-3"),
				Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal},
			}}
			f.listErr = errors.New("api server down")
		})
		rec := h.userGrant()
		rec.Owner, rec.UserRef, rec.UserUID = "local:carol", "carol", "uid-3"
		token := h.grantWithToken(t, rec, nil)
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify error %v, want ErrUnavailable", err)
		}
	})
}

// activeClient makes id an active dynamic client: a pending create, then the
// move of the first grant.
func (h *verifierHarness) activeClient(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	rec := &store.ClientRecord{ClientID: id, ClientName: "Dynamic", RedirectURIs: []string{"http://127.0.0.1/cb"}, CreatedAt: time.Now()}
	if err := h.st.CreatePending(ctx, rec); err != nil {
		t.Fatalf("create pending: %v", err)
	}
	tx := &store.Tx{Route: "callback"}
	release, err := h.st.HoldGrants(ctx, tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := h.st.Move(ctx, tx, rec); err != nil {
		t.Fatalf("move: %v", err)
	}
}
