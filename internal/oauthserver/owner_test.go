package oauthserver

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// fakeUsers holds User objects by name. err, when set, answers each read.
// calls counts the reads.
type fakeUsers struct {
	users map[string]*v1alpha1.User
	err   error
	calls int
}

func (f *fakeUsers) GetUserCRD(_ context.Context, name, _ string) (*v1alpha1.User, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	u, ok := f.users[name]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
	}
	return u, nil
}

func (f *fakeUsers) ListGroupCRDs(context.Context) ([]*v1alpha1.Group, error) { return nil, nil }

// newFakeUsers holds one User object: alice with the UID uid-1.
func newFakeUsers() *fakeUsers {
	return &fakeUsers{users: map[string]*v1alpha1.User{
		"alice": {ObjectMeta: metav1.ObjectMeta{Name: "alice", UID: types.UID("uid-1")}},
	}}
}

func TestOwnerCheck(t *testing.T) {
	ctx := context.Background()
	userGrant := func(ref, uid string) *store.GrantRecord {
		return &store.GrantRecord{OwnerKind: "user", UserRef: ref, UserUID: uid}
	}

	t.Run("same UID answers the object", func(t *testing.T) {
		users := newFakeUsers()
		u, err := ownerCheck(ctx, users, "ns", userGrant("alice", "uid-1"))
		if err != nil || u == nil || u.Name != "alice" {
			t.Fatalf("ownerCheck = %v, %v", u, err)
		}
	})

	gone := []struct {
		name string
		g    *store.GrantRecord
	}{
		{"another UID", userGrant("alice", "uid-2")},
		{"missing object", userGrant("bob", "uid-1")},
		{"no UID", userGrant("alice", "")},
		{"ldap grant with a UID", &store.GrantRecord{OwnerKind: "ldap", UserUID: "uid-1"}},
		{"unknown kind", &store.GrantRecord{OwnerKind: "group", UserRef: "alice", UserUID: "uid-1"}},
		{"empty kind", &store.GrantRecord{UserRef: "alice", UserUID: "uid-1"}},
	}
	for _, tt := range gone {
		t.Run(tt.name, func(t *testing.T) {
			u, err := ownerCheck(ctx, newFakeUsers(), "ns", tt.g)
			if !errors.Is(err, store.ErrOwnerGone) || u != nil {
				t.Fatalf("ownerCheck = %v, %v, want ErrOwnerGone", u, err)
			}
		})
	}

	t.Run("store error", func(t *testing.T) {
		users := newFakeUsers()
		users.err = errors.New("api server down")
		u, err := ownerCheck(ctx, users, "ns", userGrant("alice", "uid-1"))
		if !errors.Is(err, store.ErrOwnerRead) || u != nil {
			t.Fatalf("ownerCheck = %v, %v, want ErrOwnerRead", u, err)
		}
	})

	t.Run("ldap grant makes no read", func(t *testing.T) {
		users := newFakeUsers()
		u, err := ownerCheck(ctx, users, "ns", &store.GrantRecord{OwnerKind: "ldap", Owner: "alice"})
		if err != nil || u != nil {
			t.Fatalf("ownerCheck = %v, %v, want nil, nil", u, err)
		}
		if users.calls != 0 {
			t.Fatalf("reads = %d, want 0", users.calls)
		}
	})
}
