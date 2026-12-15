package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// storeUsers reads User objects from a crdstore backend for the owner check.
type storeUsers struct{ b crdstore.Backend }

func (u storeUsers) GetUserCRD(ctx context.Context, name, ns string) (*v1alpha1.User, error) {
	return crdstore.Get[v1alpha1.User](ctx, u.b, name, ns)
}

func (u storeUsers) ListGroupCRDs(context.Context) ([]*v1alpha1.Group, error) { return nil, nil }

// patchAlice writes the last login of alice, as a sign-in does. The write
// changes the resourceVersion and keeps the UID.
func (f *deleteFixture) patchAlice(t *testing.T) {
	t.Helper()
	f.logins++
	login := fmt.Sprintf("2026-12-15T10:00:%02dZ", f.logins)
	if err := crdstore.PatchStatus[v1alpha1.User](context.Background(), f.store, "alice", "varroa-system", map[string]any{"lastLogin": login}); err != nil {
		t.Fatalf("patch: %v", err)
	}
}

func deleteUserConflict(t *testing.T) {
	ctx := context.Background()

	t.Run("a sign-in before the delete makes it repeat with the new resourceVersion", func(t *testing.T) {
		f := newDeleteFixture(t)
		reads := 0
		f.store.SetAfterGet(f.gvr, func(_, _ string) {
			reads++
			if reads == 2 {
				f.patchAlice(t)
			}
		})
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if f.userUID(t) != "" {
			t.Fatal("the user survived")
		}
		if reads != 3 {
			t.Fatalf("user reads %d, want 3 (read, read again, read after the conflict)", reads)
		}
	})

	t.Run("four conflicts answer ErrUserChanged with the bindings and grants removed, and a repeat completes", func(t *testing.T) {
		f := newDeleteFixture(t)
		reads := 0
		f.store.SetAfterGet(f.gvr, func(_, _ string) {
			reads++
			if reads >= 2 {
				f.patchAlice(t)
			}
		})
		if err := f.delete(ctx, f.revoker); !errors.Is(err, ErrUserChanged) {
			t.Fatalf("DeleteUser = %v, want ErrUserChanged", err)
		}
		if reads != 2+userDeleteRepeats {
			t.Fatalf("user reads %d, want %d", reads, 2+userDeleteRepeats)
		}
		if f.userUID(t) != "uid-1" || f.bindingNamesAlice(t) || !slices.Equal(f.revokedUIDs(), []string{"user:uid-1"}) {
			t.Fatal("after the last conflict the user must stay with no binding and no live grant of her UID")
		}
		f.store.SetAfterGet(f.gvr, nil)
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("repeat: %v", err)
		}
		if f.userUID(t) != "" {
			t.Fatal("the repeat left the user")
		}
	})

	t.Run("a missing object at the repeat read is success", func(t *testing.T) {
		f := newDeleteFixture(t)
		reads := 0
		f.store.SetAfterGet(f.gvr, func(_, _ string) {
			reads++
			if reads == 2 {
				// Another delete removes alice after this read, and the
				// conditional delete of this request then loses.
				if err := f.store.DeleteObject(ctx, f.gvr, "varroa-system", "alice"); err != nil {
					t.Fatal(err)
				}
				f.store.FailNext("delete", f.gvr, apierrors.NewConflict(schema.GroupResource{Group: f.gvr.Group, Resource: f.gvr.Resource}, "alice", errors.New("changed")))
			}
		})
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("DeleteUser = %v, want nil", err)
		}
	})

	t.Run("a user created again between two deletions keeps the grants of the new UID", func(t *testing.T) {
		f := newDeleteFixture(t)
		reads := 0
		f.store.SetAfterGet(f.gvr, func(_, _ string) {
			reads++
			if reads == 1 {
				f.replaceAlice(t, "uid-2")
			}
		})
		if err := f.delete(ctx, f.revoker); !errors.Is(err, ErrUserChanged) {
			t.Fatalf("DeleteUser = %v, want ErrUserChanged", err)
		}
		if got := f.revokedUIDs(); !slices.Equal(got, []string{"user:uid-1"}) {
			t.Fatalf("revoked %v, want only the grant of uid-1", got)
		}
		if f.userUID(t) != "uid-2" {
			t.Fatal("the new account is gone")
		}
	})

	t.Run("a grant made during the delete holds the old UID and the owner check refuses it", func(t *testing.T) {
		f := newDeleteFixture(t)
		if err := f.delete(ctx, f.revoker); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		users := storeUsers{f.store}
		if _, err := identity.OwnerByUID(ctx, users, "varroa-system", "alice", "uid-1"); err == nil {
			t.Fatal("the owner check accepts the UID of the deleted user")
		}
		f.seedAlice("uid-2")
		if _, err := identity.OwnerByUID(ctx, users, "varroa-system", "alice", "uid-1"); err == nil {
			t.Fatal("the owner check accepts the old UID for a new account of the same name")
		}
	})
}
