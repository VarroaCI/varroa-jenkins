package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// ErrUnavailable is auth.ErrUnavailable.
var ErrUnavailable = auth.ErrUnavailable

// ErrNoOwner reports that no User object owns the credential.
var ErrNoOwner = errors.New("the account has no User object")

// UserReader reads User and Group objects.
type UserReader interface {
	GetUserCRD(ctx context.Context, name, namespace string) (*v1alpha1.User, error)
	ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error)
}

// OwnerByNames answers the owner.
func OwnerByNames(ctx context.Context, users UserReader, ns string, names []string, uid string, created time.Time) (*v1alpha1.User, error) {
	for _, name := range names {
		u, err := users.GetUserCRD(ctx, name, ns)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("%w: get user CRD: %v", ErrUnavailable, err)
		}
		if u == nil {
			continue
		}
		if uid != "" {
			if string(u.UID) != uid {
				return nil, fmt.Errorf("%w: %s has another UID", ErrNoOwner, u.Name)
			}
			return u, nil
		}
		if u.CreationTimestamp.After(created) {
			continue
		}
		return u, nil
	}
	return nil, ErrNoOwner
}

// OwnerByUID answers the object name when it carries uid.
func OwnerByUID(ctx context.Context, users UserReader, ns, name, uid string) (*v1alpha1.User, error) {
	if uid == "" {
		return nil, ErrNoOwner
	}
	return OwnerByNames(ctx, users, ns, []string{name}, uid, time.Time{})
}

// OwnerGroups answers the groups.
func OwnerGroups(ctx context.Context, users UserReader, user *v1alpha1.User, identityName string) ([]string, error) {
	if user.Labels[v1alpha1.LabelManagedBy] == v1alpha1.ManagedByLocal {
		memberName := strings.TrimPrefix(identityName, auth.LocalSubjectPrefix)
		all, err := users.ListGroupCRDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: list groups: %v", ErrUnavailable, err)
		}
		groups := []string{}
		for _, g := range all {
			for _, m := range g.Spec.Members {
				if m == memberName {
					groups = append(groups, g.Name)
					break
				}
			}
		}
		return groups, nil
	}
	groups := user.Status.ObservedGroups
	if groups == nil {
		groups = []string{}
	}
	return groups, nil
}
