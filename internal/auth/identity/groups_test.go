package identity

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// fakeUsers is a UserReader over a map. A name with an error in errs answers
// that error.
type fakeUsers struct {
	users   map[string]*v1alpha1.User
	groups  []*v1alpha1.Group
	errs    map[string]error
	listErr error
}

func (f *fakeUsers) GetUserCRD(_ context.Context, name, _ string) (*v1alpha1.User, error) {
	if err := f.errs[name]; err != nil {
		return nil, err
	}
	u, ok := f.users[name]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
	}
	return u, nil
}

func (f *fakeUsers) ListGroupCRDs(context.Context) ([]*v1alpha1.Group, error) {
	return f.groups, f.listErr
}

func user(name, uid string, created time.Time) *v1alpha1.User {
	return &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), CreationTimestamp: metav1.NewTime(created)},
	}
}

// TestResolveGroups checks the owner lookup and the group ladder of D11.
func TestResolveGroups(t *testing.T) {
	old := time.Unix(1_000, 0)
	newer := time.Unix(2_000, 0)

	t.Run("owner by UID", func(t *testing.T) {
		f := &fakeUsers{users: map[string]*v1alpha1.User{"alice": user("alice", "uid-a", old)}}
		u, err := OwnerByUID(context.Background(), f, "ns", "alice", "uid-a")
		if err != nil || u.Name != "alice" {
			t.Fatalf("same UID: %v, %v", u, err)
		}
		if _, err := OwnerByUID(context.Background(), f, "ns", "alice", "uid-b"); !errors.Is(err, ErrNoOwner) {
			t.Fatalf("another UID: %v, want ErrNoOwner", err)
		}
		if _, err := OwnerByUID(context.Background(), f, "ns", "ghost", "uid-a"); !errors.Is(err, ErrNoOwner) {
			t.Fatalf("missing object: %v, want ErrNoOwner", err)
		}
		if _, err := OwnerByUID(context.Background(), f, "ns", "alice", ""); !errors.Is(err, ErrNoOwner) {
			t.Fatalf("empty UID: %v, want ErrNoOwner", err)
		}
		store := &fakeUsers{errs: map[string]error{"alice": errors.New("boom")}}
		if _, err := OwnerByUID(context.Background(), store, "ns", "alice", "uid-a"); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("store error: %v, want auth.ErrUnavailable", err)
		}
	})

	t.Run("owner by names", func(t *testing.T) {
		f := &fakeUsers{users: map[string]*v1alpha1.User{
			"second": user("second", "uid-2", old),
			"newer":  user("newer", "uid-3", newer),
		}}
		// The first name is missing, so the second one answers.
		u, err := OwnerByNames(context.Background(), f, "ns", []string{"first", "second"}, "", old.Add(time.Hour))
		if err != nil || u.Name != "second" {
			t.Fatalf("missing first name: %v, %v", u, err)
		}
		// A newer object than the credential is skipped, so the order holds.
		u, err = OwnerByNames(context.Background(), f, "ns", []string{"newer", "second"}, "", old)
		if err != nil || u.Name != "second" {
			t.Fatalf("newer object: %v, %v", u, err)
		}
		if _, err := OwnerByNames(context.Background(), f, "ns", []string{"missing"}, "", old); !errors.Is(err, ErrNoOwner) {
			t.Fatalf("no name left: %v, want ErrNoOwner", err)
		}
	})

	t.Run("owner groups", func(t *testing.T) {
		local := user("local-alice", "uid-l", old)
		local.Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal}
		f := &fakeUsers{groups: []*v1alpha1.Group{
			{ObjectMeta: metav1.ObjectMeta{Name: "devs"}, Spec: v1alpha1.GroupSpec{Members: []string{"alice"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "ops"}, Spec: v1alpha1.GroupSpec{Members: []string{"bob"}}},
		}}
		got, err := OwnerGroups(context.Background(), f, local, auth.LocalSubjectPrefix+"alice")
		if err != nil || !reflect.DeepEqual(got, []string{"devs"}) {
			t.Fatalf("local object: %v, %v", got, err)
		}
		f.listErr = errors.New("list down")
		if _, err := OwnerGroups(context.Background(), f, local, auth.LocalSubjectPrefix+"alice"); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("list error: %v, want auth.ErrUnavailable", err)
		}

		idp := user("idp-alice", "uid-i", old)
		idp.Status.ObservedGroups = []string{"team-a"}
		got, err = OwnerGroups(context.Background(), &fakeUsers{}, idp, "oidc:alice")
		if err != nil || !reflect.DeepEqual(got, []string{"team-a"}) {
			t.Fatalf("IdP object: %v, %v", got, err)
		}
		got, err = OwnerGroups(context.Background(), &fakeUsers{}, user("idp-bob", "uid-b", old), "oidc:bob")
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("IdP object with no groups: %v, %v", got, err)
		}
	})
}
