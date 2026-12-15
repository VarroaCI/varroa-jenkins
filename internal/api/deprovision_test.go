package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

func subj(kind, name string) v1alpha1.SubjectRef { return v1alpha1.SubjectRef{Kind: kind, Name: name} }

func TestDeprovisionUser_CrossPlaneCascade(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "alice",
			Annotations: map[string]string{
				v1alpha1.AnnotationOIDCSubject:           "subj-1",
				v1alpha1.AnnotationOIDCPreferredUsername: "alice-preferred",
			},
		},
		Spec: v1alpha1.UserSpec{Email: "alice@example.com", DisplayName: "Alice Cooper"},
	}

	crdstore.MustSeed(store,
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-shared"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "alice@example.com"), subj("Group", "devs")}},
		},
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-solo"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "alice-preferred")}},
		},
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-displayname"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "Alice Cooper")}},
		},
		&v1alpha1.JenkinsRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "jrb-solo"},
			Spec:       v1alpha1.JenkinsRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "alice")}},
		},
		&v1alpha1.Group{
			ObjectMeta: metav1.ObjectMeta{Name: "g1"},
			Spec:       v1alpha1.GroupSpec{Members: []string{"alice", "bob"}},
		},
	)

	if err := deprovisionUser(ctx, store, user, string(auth.AuthModeLocal)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	shared, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-shared", "")
	if shared == nil || len(shared.Spec.Subjects) != 1 || shared.Spec.Subjects[0].Kind != "Group" {
		t.Errorf("expected vrb-shared to retain only the Group subject, got %+v", shared)
	}
	if _, err := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-solo", ""); err == nil {
		t.Error("expected vrb-solo (emptied) to be deleted")
	}
	if _, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](ctx, store, "jrb-solo", ""); err == nil {
		t.Error("expected jrb-solo (emptied) to be deleted")
	}
	if dn, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-displayname", ""); dn == nil || len(dn.Spec.Subjects) != 1 {
		t.Error("expected vrb-displayname to be untouched")
	}
	if g, _ := crdstore.Get[v1alpha1.Group](ctx, store, "g1", ""); g == nil || len(g.Spec.Members) != 1 || g.Spec.Members[0] != "bob" {
		t.Errorf("expected group g1 to retain only 'bob', got %+v", g)
	}
}

func TestDeprovisionUser_OIDCSkipsGroupCleanup(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "oidc-abc"},
		Spec:       v1alpha1.UserSpec{Email: "x@example.com"},
	}
	crdstore.MustSeed(store, &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "g1"},
		Spec:       v1alpha1.GroupSpec{Members: []string{"oidc-abc"}},
	})
	if err := deprovisionUser(ctx, store, user, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}
	g, _ := crdstore.Get[v1alpha1.Group](ctx, store, "g1", "")
	if g == nil || len(g.Spec.Members) != 1 {
		t.Error("expected group membership untouched in OIDC mode")
	}
}

func TestDeprovisionUser_StripsFormerIdentifiers(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "carol",
			Annotations: map[string]string{
				v1alpha1.AnnotationOIDCSubject:           "subj-carol",
				v1alpha1.AnnotationOIDCFormerIdentifiers: `["old-name","old@example.com"]`,
			},
		},
		Spec: v1alpha1.UserSpec{Email: "carol@example.com"},
	}

	crdstore.MustSeed(store,
		&v1alpha1.JenkinsRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-old-name"},
			Spec:       v1alpha1.JenkinsRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "old-name")}},
		},
		&v1alpha1.JenkinsRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "jrb-old-email"},
			Spec: v1alpha1.JenkinsRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{
				subj("User", "old@example.com"), subj("Group", "devs"),
			}},
		},
	)

	if err := deprovisionUser(ctx, store, user, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	if b, _ := crdstore.Get[v1alpha1.JenkinsRoleBinding](ctx, store, "vrb-old-name", ""); b != nil {
		t.Errorf("expected vrb-old-name deleted, got %+v", b)
	}
	kept, _ := crdstore.Get[v1alpha1.JenkinsRoleBinding](ctx, store, "jrb-old-email", "")
	if kept == nil || len(kept.Spec.Subjects) != 1 || kept.Spec.Subjects[0].Kind != "Group" {
		t.Errorf("expected jrb-old-email to retain only the Group subject, got %+v", kept)
	}
}

func TestDeprovisionUser_KeepsFormerIdentifierHeldByLiveUser(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	departing := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "alice",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCFormerIdentifiers: `["dana"]`},
		},
	}
	live := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "bob",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCPreferredUsername: "dana"},
		},
	}

	crdstore.MustSeed(store,
		live,
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-dana"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "dana")}},
		},
	)

	if err := deprovisionUser(ctx, store, departing, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	kept, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-dana", "")
	if kept == nil || len(kept.Spec.Subjects) != 1 || kept.Spec.Subjects[0].Name != "dana" {
		t.Errorf("expected vrb-dana to keep subject dana held by a live user, got %+v", kept)
	}
}

func TestDeprovisionUser_StripsCustomUserClaimValue(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dave",
			Annotations: map[string]string{
				v1alpha1.AnnotationOIDCSubject:    "subj-dave",
				v1alpha1.AnnotationOIDCUserClaims: `{"employee_id":"E123"}`,
			},
		},
		Spec: v1alpha1.UserSpec{Email: "dave@example.com"},
	}

	crdstore.MustSeed(store,
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-employee"},
			Spec: v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{
				subj("User", "E123"), subj("Group", "devs"),
			}},
		},
	)

	if err := deprovisionUser(ctx, store, user, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	kept, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-employee", "")
	if kept == nil || len(kept.Spec.Subjects) != 1 || kept.Spec.Subjects[0].Kind != "Group" {
		t.Errorf("expected vrb-employee to retain only the Group subject, got %+v", kept)
	}
}

func TestDeprovisionUser_KeepsFormerCustomClaimHeldByLiveUser(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	departing := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "alice",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCFormerIdentifiers: `["E123"]`},
		},
	}
	live := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "bob",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCUserClaims: `{"employee_id":"E123"}`},
		},
	}

	crdstore.MustSeed(store,
		live,
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-e123"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "E123")}},
		},
	)

	if err := deprovisionUser(ctx, store, departing, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	kept, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-e123", "")
	if kept == nil || len(kept.Spec.Subjects) != 1 || kept.Spec.Subjects[0].Name != "E123" {
		t.Errorf("expected vrb-e123 to keep subject E123 held by a live user, got %+v", kept)
	}
}

func TestDeprovisionUser_KeepsCurrentCustomClaimHeldByLiveUser(t *testing.T) {
	store := crdstore.NewFake()
	ctx := context.Background()

	departing := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "alice",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCUserClaims: `{"department":"engineering"}`},
		},
	}
	live := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "bob",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP},
			Annotations: map[string]string{v1alpha1.AnnotationOIDCUserClaims: `{"department":"engineering"}`},
		},
	}

	crdstore.MustSeed(store,
		live,
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-dept"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "engineering")}},
		},
	)

	if err := deprovisionUser(ctx, store, departing, string(auth.AuthModeOIDC)); err != nil {
		t.Fatalf("deprovisionUser: %v", err)
	}

	kept, _ := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, store, "vrb-dept", "")
	if kept == nil || len(kept.Spec.Subjects) != 1 || kept.Spec.Subjects[0].Name != "engineering" {
		t.Errorf("expected vrb-dept to keep subject engineering held by a live user, got %+v", kept)
	}
}

// DeleteUser revokes the API keys of the User object that it deletes, for a
// local account and for an IdP user, and keeps the keys of other users.
func TestDeleteUser_RevokesAPIKeys(t *testing.T) {
	oidcName := identity.UserResourceName(&auth.Claims{Subject: "idp-subject-1"}, auth.AuthModeOIDC)
	cases := []struct {
		name   string
		mode   auth.AuthMode
		user   string
		claims *auth.Claims
	}{
		{"local account", auth.AuthModeLocal, "alice", &auth.Claims{Subject: "alice", PreferredUsername: "alice"}},
		{"idp user", auth.AuthModeOIDC, oidcName, &auth.Claims{Subject: "idp-subject-1", PreferredUsername: "alice@example.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := crdstore.NewFake()
			keyStore := newFakeKeyStore()
			owner := keyStore.addUser(tc.user)
			keyStore.addUser("bob")
			crdstore.MustSeed(store, &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: tc.user, Namespace: "varroa-system", UID: owner.UID}})
			kv := apikey.NewVerifier(keyStore, "varroa-system")

			prefix, _, token, err := kv.Generate(ctx, tc.claims, 0, tc.user, "")
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			if _, err := kv.Verify(ctx, token); err != nil {
				t.Fatalf("verify before the delete: %v", err)
			}
			bobPrefix, _, _, err := kv.Generate(ctx, &auth.Claims{Subject: "bob", PreferredUsername: "bob"}, 0, "bob", "")
			if err != nil {
				t.Fatalf("generate bob: %v", err)
			}

			if err := DeleteUser(ctx, store, kv, nil, "varroa-system", tc.user, string(tc.mode), ""); err != nil {
				t.Fatalf("DeleteUser: %v", err)
			}
			if _, ok := keyStore.secrets["apikey-"+prefix]; ok {
				t.Error("the key of the deleted user survived")
			}
			if _, err := kv.Verify(ctx, token); err == nil {
				t.Error("the key of the deleted user still verifies")
			}
			if _, ok := keyStore.secrets["apikey-"+bobPrefix]; !ok {
				t.Error("the key of bob was revoked")
			}
			if u, _ := crdstore.Get[v1alpha1.User](ctx, store, tc.user, "varroa-system"); u != nil {
				t.Error("the User object survived")
			}
		})
	}
}

// deleteFixture is a store with the local account alice (UID uid-1) in
// varroa-system, one role binding that names her, and a fake revoker that
// holds a grant of her UID, a grant of another UID, and an ldap grant.
type deleteFixture struct {
	store   *crdstore.Fake
	revoker *fakeOAuthAdmin
	gvr     schema.GroupVersionResource
	// logins counts the sign-ins that patchAlice writes.
	logins int
}

func newDeleteFixture(t *testing.T) *deleteFixture {
	t.Helper()
	f := &deleteFixture{store: crdstore.NewFake(), revoker: newFakeOAuthAdmin()}
	gvr, err := crdstore.GVRFor[v1alpha1.User]()
	if err != nil {
		t.Fatal(err)
	}
	f.gvr = gvr
	crdstore.MustSeed(f.store,
		&v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "varroa-system", UID: "uid-1"}},
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "vrb-alice"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{subj("User", "alice"), subj("User", "bob")}},
		},
	)
	f.revoker.grants["alice"] = []store.GrantRecord{
		testGrant("alice", "user", "uid-1", "alice", 1),
		testGrant("alice", "user", "uid-2", "alice", 2),
		testGrant("alice", "ldap", "", "alice", 3),
	}
	return f
}

func (f *deleteFixture) delete(ctx context.Context, revoker OAuthUserRevoker) error {
	return DeleteUser(ctx, f.store, nil, revoker, "varroa-system", "alice", string(auth.AuthModeLocal), "root")
}

// userUID gives the UID of the stored alice, or "" when she is gone.
func (f *deleteFixture) userUID(t *testing.T) string {
	t.Helper()
	u, err := crdstore.Get[v1alpha1.User](context.Background(), f.store, "alice", "varroa-system")
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(u.UID)
}

// bindingNamesAlice reports whether the role binding still names alice.
func (f *deleteFixture) bindingNamesAlice(t *testing.T) bool {
	t.Helper()
	b, err := crdstore.Get[v1alpha1.VarroaRoleBinding](context.Background(), f.store, "vrb-alice", "")
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(b.Spec.Subjects, func(s v1alpha1.SubjectRef) bool { return s.Name == "alice" })
}

// revokedUIDs gives the UIDs of the revoked grants of the fake revoker.
func (f *deleteFixture) revokedUIDs() []string {
	var out []string
	for _, g := range f.revoker.grants["alice"] {
		if g.Grant.RevokedAt != 0 {
			out = append(out, g.OwnerKind+":"+g.UserUID)
		}
	}
	return out
}

// replaceAlice deletes alice and creates her again with the UID uid.
func (f *deleteFixture) replaceAlice(t *testing.T, uid string) {
	t.Helper()
	if err := f.store.DeleteObject(context.Background(), f.gvr, "varroa-system", "alice"); err != nil {
		t.Fatal(err)
	}
	f.seedAlice(uid)
}

// seedAlice creates alice with the UID uid.
func (f *deleteFixture) seedAlice(uid string) {
	crdstore.MustSeed(f.store, &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "varroa-system", UID: types.UID(uid)}})
}

// TestDeleteUser checks the order of DeleteUser: revoke the grants of the
// UID, read again, strip the bindings, revoke the keys, and delete with the
// UID and the resourceVersion of the read (R45).
func TestDeleteUser(t *testing.T) {
	t.Run("revoke", deleteUserRevoke)
	t.Run("conflict", deleteUserConflict)
}

func deleteUserRevoke(t *testing.T) {
	ctx := context.Background()

	t.Run("revokes the grants of the UID and leaves the ldap grant", func(t *testing.T) {
		f := newDeleteFixture(t)
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if want := []fakeRevocation{{"uid-1", "user-deleted", "root"}}; !slices.Equal(f.revoker.userRevocations, want) {
			t.Fatalf("revocations %v, want %v", f.revoker.userRevocations, want)
		}
		if got := f.revokedUIDs(); !slices.Equal(got, []string{"user:uid-1"}) {
			t.Fatalf("revoked grants %v, want only the grant of uid-1", got)
		}
		if f.userUID(t) != "" || f.bindingNamesAlice(t) {
			t.Fatal("the user or her binding survived")
		}
	})

	t.Run("another UID at the second read answers ErrUserChanged before any binding changes", func(t *testing.T) {
		f := newDeleteFixture(t)
		reads := 0
		f.store.SetAfterGet(f.gvr, func(_, _ string) {
			reads++
			if reads == 1 {
				f.replaceAlice(t, "uid-9")
			}
		})
		if err := f.delete(ctx, f.revoker); !errors.Is(err, ErrUserChanged) {
			t.Fatalf("DeleteUser = %v, want ErrUserChanged", err)
		}
		f.store.SetAfterGet(f.gvr, nil)
		if f.userUID(t) != "uid-9" || !f.bindingNamesAlice(t) {
			t.Fatal("the delete changed the new account or its binding")
		}
		if want := []fakeRevocation{{"uid-1", "user-deleted", "root"}}; !slices.Equal(f.revoker.userRevocations, want) {
			t.Fatalf("revocations %v, want only uid-1", f.revoker.userRevocations)
		}
	})

	t.Run("a revocation error stops before any binding, key, or object changes, and a retry revokes again", func(t *testing.T) {
		f := newDeleteFixture(t)
		f.revoker.revokeErr = errors.New("store down")
		if err := f.delete(ctx, f.revoker); err == nil {
			t.Fatal("DeleteUser with a failed revocation gave no error")
		}
		if f.userUID(t) != "uid-1" || !f.bindingNamesAlice(t) {
			t.Fatal("a failed revocation changed the user or her binding")
		}
		f.revoker.revokeErr = nil
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if len(f.revoker.userRevocations) != 2 || f.userUID(t) != "" {
			t.Fatalf("retry revocations %v, user %q", f.revoker.userRevocations, f.userUID(t))
		}
	})

	t.Run("a nil revoker revokes no grant", func(t *testing.T) {
		f := newDeleteFixture(t)
		if err := f.delete(ctx, nil); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if len(f.revoker.userRevocations) != 0 || len(f.revokedUIDs()) != 0 {
			t.Fatal("a nil revoker revoked a grant")
		}
		if f.userUID(t) != "" {
			t.Fatal("the user survived")
		}
	})

	t.Run("the route maps a fifth revocation conflict to 503 and a changed object to 409", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			setup  func(f *deleteFixture)
			status int
			body   string
		}{
			{"conflict", func(f *deleteFixture) { f.revoker.revokeErr = store.ErrRevokeConflict }, http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`},
			{"changed", func(f *deleteFixture) {
				reads := 0
				f.store.SetAfterGet(f.gvr, func(_, _ string) {
					reads++
					if reads == 1 {
						f.replaceAlice(t, "uid-9")
					}
				})
			}, http.StatusConflict, `{"error":"the user object changed during the delete"}`},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newDeleteFixture(t)
				c.setup(f)
				s := &Server{deps: &Dependencies{
					Store:             f.store,
					OperatorNamespace: "varroa-system",
					Authorizer:        adminTestAuthorizer(),
					IdentityConfig:    IdentityConfig{Mode: string(auth.AuthModeLocal)},
					Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
					OAuthAdmin:        f.revoker,
				}}
				w := httptest.NewRecorder()
				s.HandleDeleteUser(w, reqWithClaims(http.MethodDelete, "/users/alice", "", adminClaims))
				if w.Code != c.status || strings.TrimSpace(w.Body.String()) != c.body {
					t.Fatalf("answer %d %s, want %d %s", w.Code, w.Body.String(), c.status, c.body)
				}
			})
		}
	})
}
