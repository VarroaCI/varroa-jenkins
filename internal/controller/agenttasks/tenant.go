package agenttasks

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// SameTenant reports whether the present Tenant object of a name has the UID
// that a run recorded at its start. A Tenant that is gone and an empty UID are
// not the same. Read err first: an error is no refusal, and the caller tries
// again.
func SameTenant(ctx context.Context, client crdstore.Backend, name string, uid types.UID) (same bool, err error) {
	if uid == "" {
		return false, nil
	}
	t, err := crdstore.Get[v1alpha1.Tenant](ctx, client, name, "")
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return t.UID == uid, nil
}
