package oauthserver

import (
	"context"
	"errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// ownerCheck is the one owner check of a grant. The callback, the code
// redemption, the refresh gate, and the verifier call it. users must read the
// API server, never an informer cache, so two replicas that read after one
// delete get the same answer. A grant of a User object passes while the
// object of its userRef exists with its userUID, and gives that object. An
// ldap grant with no userUID passes with no read and gives no object. Each
// other grant gives store.ErrOwnerGone. A read that cannot complete gives
// store.ErrOwnerRead, so the caller never treats a store fault as a deleted
// account.
func ownerCheck(ctx context.Context, users identity.UserReader, ns string, g *store.GrantRecord) (*v1alpha1.User, error) {
	switch {
	case g.OwnerKind == "user":
		u, err := identity.OwnerByUID(ctx, users, ns, g.UserRef, g.UserUID)
		switch {
		case err == nil:
			return u, nil
		case errors.Is(err, identity.ErrNoOwner):
			return nil, store.ErrOwnerGone
		default:
			return nil, store.ErrOwnerRead
		}
	case g.OwnerKind == "ldap" && g.UserUID == "":
		return nil, nil
	default:
		return nil, store.ErrOwnerGone
	}
}
