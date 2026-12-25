package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// inlineBundleName is the name of the ComposedBundle that a create with an
// inline bundle makes. A person can write a bundle with the same name, so the
// name is never proof of the origin.
func inlineBundleName(controllerName string) string {
	return controllerName + "-bundle"
}

// AttachInlineBundle points cr at its inline bundle and returns the bundle
// object. It replaces a reference that cr has. The create and the YAML render
// both call it, so the downloaded file and the created objects agree. cr needs
// its name and its namespace.
func AttachInlineBundle(cr *v1alpha1.Controller, spec v1alpha1.ComposedBundleSpec) *v1alpha1.ComposedBundle {
	name := inlineBundleName(cr.Name)
	cr.Spec.ComposedBundleRef = &v1alpha1.ComposedBundleRef{Name: name}
	return &v1alpha1.ComposedBundle{
		TypeMeta:   metav1.TypeMeta{APIVersion: "varroa.dev/v1alpha1", Kind: "ComposedBundle"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cr.Namespace},
		Spec:       spec,
	}
}

// markInlineBundle records on the inline bundle the UID of the Controller that
// Varroa made it for. The UID exists only after the Controller create, so the
// mark is a second write. The write reaches only the object of made, never a
// bundle that replaced it. A failed mark is safe: the bundle then stays when
// the Controller is deleted.
func (c *CommandCRUD) markInlineBundle(ctx context.Context, made *v1alpha1.ComposedBundle, controllerUID types.UID) error {
	meta := map[string]any{"annotations": map[string]any{v1alpha1.AnnotationInlineBundleControllerUID: string(controllerUID)}}
	return retry.OnError(retry.DefaultRetry, metaStampRetriable, func() error {
		live, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, c.Store, made.Name, made.Namespace)
		if err != nil {
			return err
		}
		if live.UID != made.UID {
			return fmt.Errorf("another bundle replaced %s/%s", made.Namespace, made.Name)
		}
		_, err = crdstore.PatchMetaAt[v1alpha1.ComposedBundle](ctx, c.Store, live.Name, live.Namespace, live.ResourceVersion, meta)
		return err
	})
}

// rollbackInlineBundle deletes made after a failed Controller create, only
// while it has the UID of that create. The catalog reconciler writes the status
// of a new bundle, so its resourceVersion can move. An error of the create does
// not prove that the Controller is absent, because the answer of a stored write
// can be lost, and an equal create can reuse the bundle. So a stored Controller
// that uses the bundle keeps it, and so does a failed read.
func (c *CommandCRUD) rollbackInlineBundle(ctx context.Context, controllerName string, made *v1alpha1.ComposedBundle) error {
	stored, err := crdstore.Get[v1alpha1.Controller](ctx, c.Store, controllerName, made.Namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		if name, ns := v1alpha1.EffectiveBundleRef(stored, c.OperatorNamespace); name == made.Name && ns == made.Namespace {
			return nil
		}
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, c.Store, made.Name, made.Namespace)
		if apierrors.IsNotFound(err) || (err == nil && live.UID != made.UID) {
			return nil
		}
		if err != nil {
			return err
		}
		return crdstore.DeleteIfUnchanged[v1alpha1.ComposedBundle](ctx, c.Store, live.Name, live.Namespace, string(live.UID), live.ResourceVersion)
	})
}

// deleteInlineBundle deletes the bundle of cr only when Varroa made it for this
// Controller object and no other object uses it. Every read error is returned,
// because a failed list is not an empty list. The Controller, the bundle, and
// its users are read again after each conflict. The reference comes from that
// read, because cr is a copy from the start of the pass.
func (r *Reconciler) deleteInlineBundle(ctx context.Context, cr *v1alpha1.Controller) error {
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, cr.Name, cr.Namespace)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		ref := r.effectiveBundleRef(live)
		if live.UID != cr.UID || ref.Name != inlineBundleName(cr.Name) || ref.Namespace != cr.Namespace {
			return nil
		}
		cb, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, r.store, ref.Name, ref.Namespace)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if cr.UID == "" || cb.Annotations[v1alpha1.AnnotationInlineBundleControllerUID] != string(cr.UID) {
			logger.Info("bundle kept: it was not made for this controller", "bundle", ref.Name)
			return nil
		}
		user, err := r.otherBundleUser(ctx, cr, ref)
		if err != nil {
			return err
		}
		if user != "" {
			logger.Info("inline bundle kept: another object uses it", "bundle", ref.Name, "user", user)
			return nil
		}
		return crdstore.DeleteIfUnchanged[v1alpha1.ComposedBundle](ctx, r.store, cb.Name, cb.Namespace, string(cb.UID), cb.ResourceVersion)
	})
}

// otherBundleUser names one object other than cr that uses the bundle, or "".
// Controller and Tenant are the only kinds with a reference to a
// ComposedBundle, and both can name another namespace. A Controller in deletion
// needs no bundle. A Tenant in deletion still reads its bundle while its cell
// drains, so it counts.
func (r *Reconciler) otherBundleUser(ctx context.Context, cr *v1alpha1.Controller, ref bundleIdentity) (string, error) {
	controllers, err := crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
	if err != nil {
		return "", fmt.Errorf("list controllers: %w", err)
	}
	for _, other := range controllers {
		if other.Namespace == cr.Namespace && other.Name == cr.Name {
			continue
		}
		if other.DeletionTimestamp.IsZero() && r.effectiveBundleRef(other) == ref {
			return "Controller " + other.Namespace + "/" + other.Name, nil
		}
	}
	tenants, err := crdstore.List[v1alpha1.Tenant](ctx, r.store, "", "")
	if err != nil {
		return "", fmt.Errorf("list tenants: %w", err)
	}
	for _, tenant := range tenants {
		if tenant.Spec.Pipelines == nil || tenant.Spec.Pipelines.ComposedBundleRef == nil {
			continue
		}
		used := tenant.Spec.Pipelines.ComposedBundleRef
		if used.Name == ref.Name && used.Namespace == ref.Namespace {
			return "Tenant " + tenant.Name, nil
		}
	}
	return "", nil
}
