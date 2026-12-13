package local

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func newTestDirectory(t *testing.T) (Directory, cache.Indexer, cache.Indexer) {
	t.Helper()
	users := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	groups := cache.NewIndexer(cache.MetaNamespaceKeyFunc, GroupIndexers())
	return NewCacheDirectory(users, groups, "varroa-system"), users, groups
}

func TestCacheDirectory_User(t *testing.T) {
	dir, users, _ := newTestDirectory(t)
	alice := &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "varroa-system", UID: "uid-alice"}}
	other := &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "elsewhere", UID: "uid-bob"}}
	for _, u := range []*v1alpha1.User{alice, other} {
		if err := users.Add(u); err != nil {
			t.Fatal(err)
		}
	}

	got, err := dir.User("alice")
	if err != nil || got == nil || got.UID != "uid-alice" {
		t.Fatalf("User(alice) = %v, %v; want uid-alice", got, err)
	}
	if got, err := dir.User("bob"); err != nil || got != nil {
		t.Errorf("User(bob) in another namespace = %v, %v; want nil", got, err)
	}
	if err := users.Delete(alice); err != nil {
		t.Fatal(err)
	}
	if got, err := dir.User("alice"); err != nil || got != nil {
		t.Errorf("User(alice) after delete = %v, %v; want nil", got, err)
	}
}

func TestCacheDirectory_GroupsOf(t *testing.T) {
	dir, _, groups := newTestDirectory(t)
	add := func(name string, members ...string) *v1alpha1.Group {
		g := &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GroupSpec{Members: members}}
		if err := groups.Add(g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	add("viewers", "alice", "bob")
	admins := add("admins", "alice", "alice")
	add("ops", "bob")

	got, err := dir.GroupsOf("alice")
	if err != nil || !slices.Equal(got, []string{"admins", "viewers"}) {
		t.Fatalf("GroupsOf(alice) = %v, %v; want [admins viewers]", got, err)
	}
	if got, err := dir.GroupsOf("carol"); err != nil || len(got) != 0 {
		t.Errorf("GroupsOf(carol) = %v, %v; want none", got, err)
	}

	edited := admins.DeepCopy()
	edited.Spec.Members = []string{"bob"}
	if err := groups.Update(edited); err != nil {
		t.Fatal(err)
	}
	if got, err := dir.GroupsOf("alice"); err != nil || !slices.Equal(got, []string{"viewers"}) {
		t.Errorf("GroupsOf(alice) after removal = %v, %v; want [viewers]", got, err)
	}
}
