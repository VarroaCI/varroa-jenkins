package local

import (
	"fmt"
	"slices"

	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// GroupMemberIndex is the Group informer index from a member name to the
// groups that list it.
const GroupMemberIndex = "varroa.dev/group-member"

// GroupIndexers answers the indexers that the Group informer of
// NewCacheDirectory needs. The informer must hold *v1alpha1.Group objects.
func GroupIndexers() cache.Indexers {
	return cache.Indexers{GroupMemberIndex: groupMembers}
}

func groupMembers(obj any) ([]string, error) {
	g, ok := obj.(*v1alpha1.Group)
	if !ok {
		return nil, nil
	}
	return g.Spec.Members, nil
}

// cacheDirectory reads User and Group objects from informer caches.
type cacheDirectory struct {
	users  cache.Indexer
	groups cache.Indexer
	ns     string
}

// NewCacheDirectory answers a Directory over a User informer cache of
// namespace ns and a Group informer cache with GroupIndexers. Both caches
// must hold typed objects (*v1alpha1.User, *v1alpha1.Group).
func NewCacheDirectory(users, groups cache.Indexer, ns string) Directory {
	return cacheDirectory{users: users, groups: groups, ns: ns}
}

func (d cacheDirectory) User(name string) (*v1alpha1.User, error) {
	obj, ok, err := d.users.GetByKey(d.ns + "/" + name)
	if err != nil || !ok {
		return nil, err
	}
	u, ok := obj.(*v1alpha1.User)
	if !ok {
		return nil, fmt.Errorf("user cache holds %T", obj)
	}
	return u, nil
}

func (d cacheDirectory) GroupsOf(member string) ([]string, error) {
	objs, err := d.groups.ByIndex(GroupMemberIndex, member)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, obj := range objs {
		g, ok := obj.(*v1alpha1.Group)
		if !ok {
			return nil, fmt.Errorf("group cache holds %T", obj)
		}
		names = append(names, g.Name)
	}
	slices.Sort(names)
	return names, nil
}
