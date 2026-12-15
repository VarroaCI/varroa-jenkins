package oauthserver

import (
	"context"
	"log/slog"
	"time"

	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// defaultUserDeleteTimeout bounds one run of the User delete handler.
const defaultUserDeleteTimeout = 30 * time.Second

// UserDeleteHandler revokes the OAuth grants of a User object that is gone,
// on each BFF replica, for a delete through any path, kubectl included. A
// delete, also from a DeletedFinalStateUnknown tombstone, revokes the grants
// of the deleted object. An update whose old and new objects carry other
// UIDs is a delete and a create of one name after a watch gap, so it
// revokes the grants of the old object. The revocation has the reason
// user-deleted and no actor. A failure logs one Warn line and stops: the
// owner check still refuses each grant of the gone object.
func (s *Server) UserDeleteHandler(logger *slog.Logger) cache.ResourceEventHandlerFuncs {
	if logger == nil {
		logger = s.log
	}
	return cache.ResourceEventHandlerFuncs{
		DeleteFunc: func(obj any) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if user, ok := obj.(*v1alpha1.User); ok {
				s.revokeDeletedUser(logger, user)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			before, ok := oldObj.(*v1alpha1.User)
			if !ok {
				return
			}
			after, ok := newObj.(*v1alpha1.User)
			if !ok || before.UID == after.UID {
				return
			}
			s.revokeDeletedUser(logger, before)
		},
	}
}

// revokeDeletedUser revokes the grants of user within the handler timeout.
// Each scan, leader read, and write takes the context of that timeout.
func (s *Server) revokeDeletedUser(logger *slog.Logger, user *v1alpha1.User) {
	timeout := s.userDeleteTimeout
	if timeout <= 0 {
		timeout = defaultUserDeleteTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.RevokeUser(ctx, user, "user-deleted", ""); err != nil {
		logger.Warn("oauth grants of a deleted user not revoked", "user", user.Name, "uid", string(user.UID), "error", err)
	}
}
