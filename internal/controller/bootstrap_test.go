package controller

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func TestBootstrapLocalAdmin_Idempotent(t *testing.T) {
	client := newTestClient()
	logger := slog.Default()
	ctx := context.Background()

	// First bootstrap should succeed and generate credentials.
	err := BootstrapLocalAdmin(ctx, client, client.store, "default", logger)
	if err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}

	// Verify the admin user was created in the store.
	adminUser, err := crdstore.Get[v1alpha1.User](ctx, client.store, bootstrapAdminUser, "default")
	if err != nil {
		t.Fatalf("expected admin user in store: %v", err)
	}
	if got := adminUser.Labels[v1alpha1.LabelManagedBy]; got != v1alpha1.ManagedByLocal {
		t.Errorf("expected admin user label %s=%s, got %q", v1alpha1.LabelManagedBy, v1alpha1.ManagedByLocal, got)
	}

	// Verify the group was created.
	groups, _ := crdstore.List[v1alpha1.Group](ctx, client.store, "", "")
	var foundGroup *v1alpha1.Group
	for _, g := range groups {
		if g.Name == bootstrapGroupName {
			foundGroup = g
			break
		}
	}
	if foundGroup == nil {
		t.Fatal("expected varroa-admins group to be created")
	}
	if len(foundGroup.Spec.Members) != 1 || foundGroup.Spec.Members[0] != bootstrapAdminUser {
		t.Errorf("expected group members=[%s], got %v", bootstrapAdminUser, foundGroup.Spec.Members)
	}

	// Verify the role binding was created.
	bindings, _ := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, client.store, "", "")
	var foundBinding *v1alpha1.VarroaRoleBinding
	for _, b := range bindings {
		if b.Name == bootstrapRoleBindingName {
			foundBinding = b
			break
		}
	}
	if foundBinding == nil {
		t.Fatal("expected role binding to be created")
	}
	if foundBinding.Spec.RoleRef != bootstrapAdminRole {
		t.Errorf("expected RoleRef=%s, got %s", bootstrapAdminRole, foundBinding.Spec.RoleRef)
	}
	if len(foundBinding.Spec.Subjects) != 2 ||
		foundBinding.Spec.Subjects[0].Kind != "User" || foundBinding.Spec.Subjects[0].Name != bootstrapAdminUser ||
		foundBinding.Spec.Subjects[1].Kind != "Group" || foundBinding.Spec.Subjects[1].Name != bootstrapGroupName {
		t.Errorf("expected subjects [User:%s Group:%s], got %v", bootstrapAdminUser, bootstrapGroupName, foundBinding.Spec.Subjects)
	}

	// Verify the secret was annotated as consumed.
	sec, _ := client.GetSecret(ctx, bootstrapSecretName, "default")
	if string(sec[bootstrapAnnotation]) != "true" {
		t.Error("expected bootstrap-consumed annotation to be true")
	}

	// Verify the password was logged (generated case).
	pw := string(sec["password"])
	if len(pw) != 24 {
		t.Errorf("expected 24-char password, got %d chars", len(pw))
	}

	// Second bootstrap should be a no-op.
	prevUsers, _ := crdstore.List[v1alpha1.User](ctx, client.store, "", "")
	prevGroups, _ := crdstore.List[v1alpha1.Group](ctx, client.store, "", "")
	prevBindings, _ := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, client.store, "", "")

	err = BootstrapLocalAdmin(ctx, client, client.store, "default", logger)
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}

	usersAfter, _ := crdstore.List[v1alpha1.User](ctx, client.store, "", "")
	groupsAfter, _ := crdstore.List[v1alpha1.Group](ctx, client.store, "", "")
	bindingsAfter, _ := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, client.store, "", "")
	if len(usersAfter) != len(prevUsers) {
		t.Error("second bootstrap should not create additional users")
	}
	if len(groupsAfter) != len(prevGroups) {
		t.Error("second bootstrap should not create additional groups")
	}
	if len(bindingsAfter) != len(prevBindings) {
		t.Error("second bootstrap should not create additional role bindings")
	}
}

func TestBootstrapLocalAdmin_UsesExistingSecret(t *testing.T) {
	client := newTestClient()
	logger := slog.Default()
	ctx := context.Background()

	// Pre-populate a secret with explicit credentials.
	client.existingSecrets[bootstrapSecretName] = map[string][]byte{
		"username": []byte("myadmin"),
		"password": []byte("supersecretpassword!!"),
	}

	err := BootstrapLocalAdmin(ctx, client, client.store, "default", logger)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// Should use the pre-set username, not "admin".
	_, err = crdstore.Get[v1alpha1.User](ctx, client.store, "myadmin", "default")
	if err != nil {
		t.Fatalf("expected user 'myadmin' to be created: %v", err)
	}

	// Group should reference myadmin.
	groups, _ := crdstore.List[v1alpha1.Group](ctx, client.store, "", "")
	for _, g := range groups {
		if g.Name == bootstrapGroupName {
			if g.Spec.Members[0] != "myadmin" {
				t.Errorf("expected group member 'myadmin', got %s", g.Spec.Members[0])
			}
			break
		}
	}

	// RoleBinding should reference myadmin.
	bindings, _ := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, client.store, "", "")
	for _, b := range bindings {
		if b.Name == bootstrapRoleBindingName {
			if b.Spec.Subjects[0].Name != "myadmin" {
				t.Errorf("expected binding subject 'myadmin', got %s", b.Spec.Subjects[0].Name)
			}
			break
		}
	}
}

func TestBootstrapLocalAdmin_DoesNotLogPassword(t *testing.T) {
	client := newTestClient()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	ctx := context.Background()

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", logger); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	sec, _ := client.GetSecret(ctx, bootstrapSecretName, "default")
	pw := string(sec["password"])
	if pw == "" {
		t.Fatal("expected a generated password in the secret")
	}
	if strings.Contains(buf.String(), pw) {
		t.Error("bootstrap log output must not contain the generated password")
	}
	if !strings.Contains(buf.String(), bootstrapSecretName) {
		t.Error("expected the log to reference the secret name")
	}
}

// deleteOnceAfterGetInController deletes the object of gvr once, right after
// the first Get that finds it.
func deleteOnceAfterGetInController(store *crdstore.Fake, gvr schema.GroupVersionResource, ns, name string) {
	fired := false
	store.SetAfterGet(gvr, func(gotNS, gotName string) {
		if fired || gotNS != ns || gotName != name {
			return
		}
		fired = true
		_ = store.DeleteObject(context.Background(), gvr, ns, name)
	})
}

func TestBootstrapLocalAdmin_RecreatesGroupDeletedMidUpdate(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	crdstore.MustSeed(client.store, &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: bootstrapGroupName},
		Spec:       v1alpha1.GroupSpec{Members: []string{"alice"}},
	})
	gvr, _ := crdstore.GVRFor[v1alpha1.Group]()
	deleteOnceAfterGetInController(client.store, gvr, "", bootstrapGroupName)

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	group, err := crdstore.Get[v1alpha1.Group](ctx, client.store, bootstrapGroupName, "")
	if err != nil {
		t.Fatalf("get group: %v", err)
	}
	if want := []string{bootstrapAdminUser}; !slices.Equal(group.Spec.Members, want) {
		t.Errorf("members = %v, want %v", group.Spec.Members, want)
	}
}

func TestBootstrapLocalAdmin_RecreatesBindingDeletedMidUpdate(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	crdstore.MustSeed(client.store, &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: bootstrapRoleBindingName},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			RoleRef:  bootstrapAdminRole,
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "alice"}},
		},
	})
	gvr, _ := crdstore.GVRFor[v1alpha1.VarroaRoleBinding]()
	deleteOnceAfterGetInController(client.store, gvr, "", bootstrapRoleBindingName)

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	binding, err := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, client.store, bootstrapRoleBindingName, "")
	if err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if binding.Spec.RoleRef != bootstrapAdminRole {
		t.Errorf("RoleRef = %s, want %s", binding.Spec.RoleRef, bootstrapAdminRole)
	}
	want := []v1alpha1.SubjectRef{
		{Kind: "User", Name: bootstrapAdminUser},
		{Kind: "Group", Name: bootstrapGroupName},
	}
	if !slices.Equal(binding.Spec.Subjects, want) {
		t.Errorf("subjects = %v, want %v", binding.Spec.Subjects, want)
	}
}

func TestBootstrapLocalAdmin_RecreatesUserWhenStatusPatchAnswersNotFound(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	userGVR, _ := crdstore.GVRFor[v1alpha1.User]()
	client.store.FailNext("patchstatus", userGVR, apierrors.NewNotFound(userGVR.GroupResource(), bootstrapAdminUser))

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	user, err := crdstore.Get[v1alpha1.User](ctx, client.store, bootstrapAdminUser, "default")
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	if user.Status.Credentials == nil || user.Status.Credentials.PasswordHash == "" {
		t.Errorf("user status has no password hash: %+v", user.Status)
	}
}

func TestUserReconciler_HashesPassword(t *testing.T) {
	client := newTestClient()
	ns := "default"
	ctx := context.Background()

	// Create a user with a raw password in spec and seed the store.
	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
		Spec: v1alpha1.UserSpec{
			Password: "rawpassword123",
			Email:    "alice@example.com",
		},
	}
	client.users["alice"] = user
	crdstore.MustSeed(client.store, user)

	ur := NewUserReconciler(client, client.store, ns)
	ur.Logger = slog.Default()

	err := ur.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Password should have been cleared from spec (via ClearUserPassword on client).
	if client.users["alice"].Spec.Password != "" {
		t.Error("expected spec.password to be cleared after reconciliation")
	}

	// A status patch should have been made with a password hash.
	userGVR, _ := crdstore.GVRFor[v1alpha1.User]()
	patches := client.store.StatusPatches(userGVR)
	if len(patches) != 1 {
		t.Fatalf("expected 1 status patch, got %d", len(patches))
	}
	p, ok := patches[0].Status.(*v1alpha1.UserStatus)
	if !ok {
		t.Fatalf("expected *v1alpha1.UserStatus, got %T", patches[0].Status)
	}
	if p.Credentials == nil || p.Credentials.PasswordHash == "" {
		t.Error("expected password hash in status patch")
	}
	if p.Credentials.LastChanged == nil {
		t.Error("expected LastChanged timestamp in status patch")
	}

	// Verify the hash is a valid bcrypt hash.
	if !strings.HasPrefix(p.Credentials.PasswordHash, "$2a$") {
		t.Error("expected bcrypt hash prefix $2a$")
	}
}

func TestUserReconciler_SkipsEmptyPassword(t *testing.T) {
	client := newTestClient()
	ns := "default"
	ctx := context.Background()

	// Create a user WITHOUT a password in spec.
	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: ns},
		Spec: v1alpha1.UserSpec{
			Email: "bob@example.com",
		},
	}
	client.users["bob"] = user
	crdstore.MustSeed(client.store, user)

	ur := NewUserReconciler(client, client.store, ns)
	ur.Logger = slog.Default()

	err := ur.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// No status patch should have been made.
	userGVR, _ := crdstore.GVRFor[v1alpha1.User]()
	patches := client.store.StatusPatches(userGVR)
	if len(patches) != 0 {
		t.Errorf("expected 0 status patches, got %d", len(patches))
	}
	if len(client.passwordClears) != 0 {
		t.Errorf("expected 0 password clears, got %d", len(client.passwordClears))
	}
}

// TestBootstrapLocalAdmin_KeepsExistingUser pins that the bootstrap run keeps
// an admin User that already exists. Its labels, annotations, email, and
// purpose survive, and the bootstrap password hash is written to status.
func TestBootstrapLocalAdmin_KeepsExistingUser(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	crdstore.MustSeed(client.store, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name:        bootstrapAdminUser,
			Namespace:   "default",
			Labels:      map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal, "tenant": "ops"},
			Annotations: map[string]string{"a": "b"},
		},
		Spec: v1alpha1.UserSpec{
			Email:       "ops@example.com",
			DisplayName: "Ops",
			Purpose:     v1alpha1.UserPurposeBreakGlass,
		},
	})

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	got, err := crdstore.Get[v1alpha1.User](ctx, client.store, bootstrapAdminUser, "default")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Labels["tenant"] != "ops" || got.Labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByLocal {
		t.Errorf("labels = %v, want the existing labels", got.Labels)
	}
	if got.Annotations["a"] != "b" {
		t.Errorf("annotations = %v, want a=b", got.Annotations)
	}
	if got.Spec.Email != "ops@example.com" {
		t.Errorf("email = %q, want ops@example.com", got.Spec.Email)
	}
	if got.Spec.Purpose != v1alpha1.UserPurposeBreakGlass {
		t.Errorf("purpose = %q, want break-glass", got.Spec.Purpose)
	}
	if got.Status.Credentials == nil || got.Status.Credentials.PasswordHash == "" {
		t.Fatalf("status.credentials.passwordHash is empty; want the bootstrap hash")
	}
	sec := client.createdSecrets[bootstrapSecretName]
	if string(sec[bootstrapAnnotation]) != "true" {
		t.Errorf("bootstrap Secret not consumed: %q", sec[bootstrapAnnotation])
	}
	if err := bcrypt.CompareHashAndPassword([]byte(got.Status.Credentials.PasswordHash), sec["password"]); err != nil {
		t.Errorf("status hash does not match the Secret password: %v", err)
	}
}

func TestBootstrapLocalAdmin_KeepsGroupMembersAndBindingSubjects(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()

	crdstore.MustSeed(client.store,
		&v1alpha1.Group{
			ObjectMeta: metav1.ObjectMeta{Name: bootstrapGroupName, Labels: map[string]string{"ops": "true"}},
			Spec: v1alpha1.GroupSpec{
				DisplayName: "Ops admins",
				Members:     []string{"alice"},
			},
		},
		&v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bootstrapRoleBindingName},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				RoleRef: bootstrapAdminRole,
				Subjects: []v1alpha1.SubjectRef{
					{Kind: "User", Name: "alice"},
					{Kind: "Group", Name: "ops"},
				},
			},
		},
	)
	client.existingSecrets[bootstrapSecretName] = map[string][]byte{
		"username": []byte("myadmin"),
		"password": []byte("supersecretpassword!!"),
	}

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	group, err := crdstore.Get[v1alpha1.Group](ctx, client.store, bootstrapGroupName, "")
	if err != nil {
		t.Fatalf("get group: %v", err)
	}
	if want := []string{"alice", "myadmin"}; !slices.Equal(group.Spec.Members, want) {
		t.Errorf("expected group members %v, got %v", want, group.Spec.Members)
	}
	if group.Spec.DisplayName != "Ops admins" {
		t.Errorf("expected display name kept, got %q", group.Spec.DisplayName)
	}
	if group.Labels["ops"] != "true" {
		t.Errorf("expected group label kept, got %v", group.Labels)
	}

	binding, err := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, client.store, bootstrapRoleBindingName, "")
	if err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if binding.Spec.RoleRef != bootstrapAdminRole {
		t.Errorf("expected RoleRef %s kept, got %s", bootstrapAdminRole, binding.Spec.RoleRef)
	}
	want := []v1alpha1.SubjectRef{
		{Kind: "User", Name: "alice"},
		{Kind: "Group", Name: "ops"},
		{Kind: "User", Name: "myadmin"},
		{Kind: "Group", Name: bootstrapGroupName},
	}
	if !slices.Equal(binding.Spec.Subjects, want) {
		t.Errorf("expected subjects %v, got %v", want, binding.Spec.Subjects)
	}
}

func TestBootstrapLocalAdmin_RerunAddsNoDuplicates(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	logger := slog.Default()

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", logger); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}

	// Clear the consumed marker so the second run executes the write path.
	sec := client.createdSecrets[bootstrapSecretName]
	delete(sec, bootstrapAnnotation)
	client.existingSecrets[bootstrapSecretName] = sec

	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", logger); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}

	group, err := crdstore.Get[v1alpha1.Group](ctx, client.store, bootstrapGroupName, "")
	if err != nil {
		t.Fatalf("get group: %v", err)
	}
	if len(group.Spec.Members) != 1 {
		t.Errorf("expected 1 group member, got %v", group.Spec.Members)
	}

	binding, err := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, client.store, bootstrapRoleBindingName, "")
	if err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if len(binding.Spec.Subjects) != 2 {
		t.Errorf("expected 2 binding subjects, got %v", binding.Spec.Subjects)
	}
}

// TestUserReconciler_MovesPasswordTimePastReplaced pins that a spec.password
// set writes a lastChanged time later than the replaced one, also when the
// replaced time came from a clock 30 seconds ahead. Every session of the
// replaced password then fails the BFF session check.
func TestUserReconciler_MovesPasswordTimePastReplaced(t *testing.T) {
	client := newTestClient()
	ns := "default"
	ahead := metav1.NewTime(time.Unix(time.Now().Add(30*time.Second).Unix(), 0))
	user := &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
		Spec:       v1alpha1.UserSpec{Password: "rawpassword123"},
		Status: v1alpha1.UserStatus{Credentials: &v1alpha1.UserCredentials{
			PasswordHash: "$2a$04$replaced", LastChanged: &ahead,
		}},
	}
	client.users["alice"] = user
	crdstore.MustSeed(client.store, user)

	ur := NewUserReconciler(client, client.store, ns)
	if err := ur.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	userGVR, _ := crdstore.GVRFor[v1alpha1.User]()
	patches := client.store.StatusPatches(userGVR)
	if len(patches) != 1 {
		t.Fatalf("status patches = %d, want 1", len(patches))
	}
	st := patches[0].Status.(*v1alpha1.UserStatus)
	if st.Credentials == nil || st.Credentials.LastChanged == nil {
		t.Fatalf("status patch = %+v, want a lastChanged time", st)
	}
	if got, want := st.Credentials.LastChanged.Unix(), ahead.Unix()+1; got != want {
		t.Errorf("lastChanged = %d, want %d", got, want)
	}
}

// TestBootstrapLocalAdmin_MovesPasswordTimePastExistingUser pins that a
// bootstrap run on an existing admin User writes a lastChanged time later
// than the stored one.
func TestBootstrapLocalAdmin_MovesPasswordTimePastExistingUser(t *testing.T) {
	client := newTestClient()
	ctx := context.Background()
	ahead := metav1.NewTime(time.Unix(time.Now().Add(30*time.Second).Unix(), 0))
	crdstore.MustSeed(client.store, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: bootstrapAdminUser, Namespace: "default"},
		Status: v1alpha1.UserStatus{Credentials: &v1alpha1.UserCredentials{
			PasswordHash: "$2a$04$replaced", LastChanged: &ahead,
		}},
	})
	if err := BootstrapLocalAdmin(ctx, client, client.store, "default", slog.Default()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	got, err := crdstore.Get[v1alpha1.User](ctx, client.store, bootstrapAdminUser, "default")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status.Credentials == nil || got.Status.Credentials.LastChanged == nil {
		t.Fatalf("status = %+v, want a lastChanged time", got.Status)
	}
	if lc, want := got.Status.Credentials.LastChanged.Unix(), ahead.Unix()+1; lc != want {
		t.Errorf("lastChanged = %d, want %d", lc, want)
	}
}
