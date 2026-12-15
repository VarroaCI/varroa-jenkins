package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// noUsers answers no User object. The client routes read none.
type noUsers struct{}

func (noUsers) GetUserCRD(_ context.Context, name, _ string) (*v1alpha1.User, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
}

func (noUsers) ListGroupCRDs(context.Context) ([]*v1alpha1.Group, error) { return nil, nil }

var (
	clientsAdmin = &auth.Claims{Subject: "root", PreferredUsername: "root", Groups: []string{"admins"}}
	clientsUser  = &auth.Claims{Subject: "alice", PreferredUsername: "alice"}
)

// clientsEnv is the router over a real OAuth server and its store on an
// embedded NATS server.
type clientsEnv struct {
	st *store.Store
	h  http.Handler
}

func newClientsEnv(t *testing.T) *clientsEnv {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new NATS server: %v", err)
	}
	ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS server not ready")
	}
	t.Cleanup(ns.Shutdown)
	conn, err := bus.Connect(ns.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.New(conn, store.Config{Logger: discard})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	cfg := oauthserver.Config{
		AccessTTL: time.Hour, RefreshIdleTTL: 720 * time.Hour, RefreshMaxTTL: 2160 * time.Hour,
		StaticClients: []oauthserver.StaticClient{{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}}},
	}
	srv, err := oauthserver.NewServer(cfg, "https://app.example.com", st, noUsers{}, "ns", auth.AuthModeOIDC, discard)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "admin"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-binding"},
		Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{{Kind: "Group", Name: "admins"}}, RoleRef: "admin"},
	}}
	deps := &api.Dependencies{
		Authorizer: api.NewAuthorizer(rbac.NewTestResolverWithRoles(roles, bindings), false),
		Logger:     discard,
		OAuthAdmin: srv,
	}
	return &clientsEnv{st: st, h: api.NewRouter(deps)}
}

// call sends method on path with the claims of claims.
func (e *clientsEnv) call(method, path string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, http.NoBody)
	r = r.WithContext(auth.ContextWithClaims(r.Context(), claims))
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// pending creates the pending record of the dynamic client id.
func (e *clientsEnv) pending(t *testing.T, id string) {
	t.Helper()
	rec := &store.ClientRecord{ClientID: id, ClientName: "Client " + id, RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
	if err := e.st.CreatePending(context.Background(), rec); err != nil {
		t.Fatalf("create pending: %v", err)
	}
}

// move runs the client move of the first grant of id, as the callback does.
func (e *clientsEnv) move(id string) error {
	ctx := context.Background()
	rec, _, err := e.st.Client(ctx, id)
	if err != nil {
		return err
	}
	tx := &store.Tx{Route: "callback"}
	release, err := e.st.HoldGrants(ctx, tx)
	if err != nil {
		return err
	}
	defer release()
	return e.st.Move(ctx, tx, rec)
}

// grant creates a live grant of alice of the client id and gives its key.
func (e *clientsEnv) grant(t *testing.T, id, kind string, n int) string {
	t.Helper()
	ctx := context.Background()
	rec := &store.GrantRecord{
		Owner: "alice", OwnerKind: "user", UserRef: "alice", UserUID: "uid-1",
		Client:            store.Snapshot{ID: id, Name: "Client", Kind: kind, RedirectURI: "http://127.0.0.1/cb"},
		CreatedAt:         time.Now(),
		AbsoluteExpiresAt: time.Now().Add(time.Hour),
	}
	rec.Grant.ID = store.Owner16("alice") + strings.Repeat("0", 15) + string(rune('0'+n))
	rec.Grant.ClientID = id
	rec.Grant.Scopes = "mcp:read"
	tx := &store.Tx{Route: "callback"}
	release, err := e.st.HoldGrants(ctx, tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := e.st.CreateGrantHeld(ctx, tx, rec); err != nil {
		t.Fatalf("create grant: %v", err)
	}
	return tx.GrantKey
}

// revokedByDelete reports whether the grant with the key key is revoked with
// the reason client-deleted.
func (e *clientsEnv) revokedByDelete(t *testing.T, key string) bool {
	t.Helper()
	rec, _, err := e.st.ReadGrant(context.Background(), key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	return rec.Grant.RevokedAt != 0 && rec.RevokedReason == "client-deleted"
}

func clientPath(id string) string { return "/api/v1/oauth/clients/" + store.Hash32(id) }

// TestOAuthClientsDelete checks DELETE /api/v1/oauth/clients/{key} through
// the router over a real OAuth server (R44).
func TestOAuthClientsDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("a dynamic delete writes the tombstone and revokes through the route", func(t *testing.T) {
		e := newClientsEnv(t)
		e.pending(t, "dcr_live")
		if err := e.move("dcr_live"); err != nil {
			t.Fatalf("move: %v", err)
		}
		a, b := e.grant(t, "dcr_live", "dynamic", 1), e.grant(t, "dcr_live", "dynamic", 2)
		if w := e.call(http.MethodDelete, clientPath("dcr_live"), clientsAdmin); w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body.String())
		}
		if !e.revokedByDelete(t, a) || !e.revokedByDelete(t, b) {
			t.Fatal("a grant of the deleted client is live")
		}
		if _, _, err := e.st.Client(ctx, "dcr_live"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("lookup after the delete = %v, want ErrNotFound", err)
		}
		w := e.call(http.MethodGet, "/api/v1/oauth/clients", clientsAdmin)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "dcr_live") {
			t.Fatalf("list after the delete = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("an approval that a delete overtook stops at the tombstone", func(t *testing.T) {
		e := newClientsEnv(t)
		e.pending(t, "dcr_new")
		if w := e.call(http.MethodDelete, clientPath("dcr_new"), clientsAdmin); w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body.String())
		}
		if err := e.move("dcr_new"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("move after the delete = %v, want ErrNotFound", err)
		}
	})

	t.Run("a repeat after a tombstone revokes the rest", func(t *testing.T) {
		e := newClientsEnv(t)
		e.pending(t, "dcr_half")
		if err := e.move("dcr_half"); err != nil {
			t.Fatalf("move: %v", err)
		}
		left := e.grant(t, "dcr_half", "dynamic", 1)
		if err := e.st.WriteTombstone(ctx, "dcr_half"); err != nil {
			t.Fatal(err)
		}
		if w := e.call(http.MethodDelete, clientPath("dcr_half"), clientsAdmin); w.Code != http.StatusNoContent {
			t.Fatalf("repeat = %d %s", w.Code, w.Body.String())
		}
		if !e.revokedByDelete(t, left) {
			t.Fatal("the repeat left a grant live")
		}
	})

	t.Run("a metadata document delete revokes", func(t *testing.T) {
		e := newClientsEnv(t)
		const doc = "https://c.example/meta.json"
		key := e.grant(t, doc, "metadataDocument", 1)
		if w := e.call(http.MethodDelete, clientPath(doc), clientsAdmin); w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body.String())
		}
		if !e.revokedByDelete(t, key) {
			t.Fatal("the metadata document grant is live")
		}
	})

	t.Run("a static delete answers 409 and revokes nothing", func(t *testing.T) {
		e := newClientsEnv(t)
		key := e.grant(t, "static1", "static", 1)
		w := e.call(http.MethodDelete, clientPath("static1"), clientsAdmin)
		var body map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusConflict || body["code"] != "static_client" || body["error"] != "remove the client from auth.mcp.oauth.staticClients" {
			t.Fatalf("delete = %d %s", w.Code, w.Body.String())
		}
		if e.revokedByDelete(t, key) {
			t.Fatal("a static delete revoked a grant")
		}
	})

	t.Run("an unknown key answers 404 and a non-admin 403", func(t *testing.T) {
		e := newClientsEnv(t)
		e.pending(t, "dcr_live")
		if w := e.call(http.MethodDelete, clientPath("dcr_none"), clientsAdmin); w.Code != http.StatusNotFound {
			t.Fatalf("unknown = %d", w.Code)
		}
		if w := e.call(http.MethodDelete, clientPath("dcr_live"), clientsUser); w.Code != http.StatusForbidden {
			t.Fatalf("non-admin = %d", w.Code)
		}
		if _, pending, err := e.st.Client(ctx, "dcr_live"); err != nil || !pending {
			t.Fatalf("the client changed after a refused delete: %v", err)
		}
	})
}
