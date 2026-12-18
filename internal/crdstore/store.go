// Package crdstore provides a generic typed store for varroa.dev CRDs,
// replacing per-kind CRUD fanout on ResourceClient.
package crdstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
)

// Backend is the unstructured-level storage seam. Implemented by
// controller.ClientsetClient (real) and Fake (tests).
type Backend interface {
	// GetObject returns a single object by gvr, namespace, and name.
	// Errors are returned unwrapped so apierrors.IsNotFound works at call sites.
	GetObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)

	// ListObjects lists all objects of gvr. namespace "" means all namespaces
	// (or cluster-scoped kinds). labelSelector "" means no selector.
	ListObjects(ctx context.Context, gvr schema.GroupVersionResource, namespace, labelSelector string) ([]unstructured.Unstructured, error)

	// CreateObject creates an object. The returned object carries the
	// server-assigned resourceVersion and uid.
	CreateObject(ctx context.Context, gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error)

	// UpdateObject updates an object. The caller must set resourceVersion on obj.
	UpdateObject(ctx context.Context, gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error)

	// UpdateObjectStatus replaces the /status subresource. The caller must set
	// resourceVersion on obj; a concurrent write since that resourceVersion was
	// read surfaces as apierrors.IsConflict. Required for any kind registered
	// with `subresources: {status: {}}`, whose .status a plain UpdateObject
	// silently leaves unchanged.
	UpdateObjectStatus(ctx context.Context, gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error)

	// DeleteObject deletes an object. A missing object is not an error.
	DeleteObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error

	// DeleteObjectIfUnchanged deletes an object only while it still carries
	// uid and resourceVersion. Any write since that read makes the apiserver
	// answer Conflict instead of deleting, so a caller that decided from an
	// earlier read cannot act on a stale view. A missing object is not an
	// error. An empty uid or resourceVersion drops that half of the
	// precondition.
	DeleteObjectIfUnchanged(ctx context.Context, gvr schema.GroupVersionResource, namespace, name, uid, resourceVersion string) error

	// PatchObjectStatus merge-patches the /status subresource with
	// {"status": status}. The status value is marshalled to JSON as part of
	// the patch body.
	PatchObjectStatus(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, status any) error

	// PatchObjectMeta merge-patches {"metadata": meta} on the main resource
	// (no subresource). meta is the raw map for the metadata field.
	PatchObjectMeta(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, meta map[string]any) error

	// PatchObjectMetaAt merge-patches {"metadata": meta} on the main
	// resource only while the object still carries resourceVersion. Any
	// write since that version surfaces as apierrors.IsConflict. It returns
	// the resourceVersion after the patch.
	PatchObjectMetaAt(ctx context.Context, gvr schema.GroupVersionResource, namespace, name, resourceVersion string, meta map[string]any) (string, error)
}

// ---------------------------------------------------------------------------
// Typed generic helpers
// ---------------------------------------------------------------------------

// Get retrieves a typed CRD by name and namespace. namespace "" for
// cluster-scoped kinds. Returns the backend error unwrapped.
func Get[T any](ctx context.Context, b Backend, name, namespace string) (*T, error) {
	info, err := gvrInfo[T]()
	if err != nil {
		return nil, err
	}
	u, err := b.GetObject(ctx, info.gvr, namespace, name)
	if err != nil {
		return nil, err // unwrapped — callers check apierrors.IsNotFound
	}
	return fromUnstructured[T](u)
}

// List retrieves all typed CRDs, optionally filtered by namespace and
// labelSelector. namespace "" returns objects across all namespaces (or
// cluster-scoped). labelSelector "" means no selector.
func List[T any](ctx context.Context, b Backend, namespace, labelSelector string) ([]*T, error) {
	info, err := gvrInfo[T]()
	if err != nil {
		return nil, err
	}
	items, err := b.ListObjects(ctx, info.gvr, namespace, labelSelector)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", info.gvr.Resource, err)
	}
	result := make([]*T, 0, len(items))
	for i := range items {
		t, convErr := fromUnstructured[T](&items[i])
		if convErr != nil {
			return nil, fmt.Errorf("convert %s %s: %w", info.gvr.Resource, items[i].GetName(), convErr)
		}
		result = append(result, t)
	}
	return result, nil
}

// Create persists a typed CRD. The object's resourceVersion is cleared before
// creation (the server assigns one). On success the server-assigned metadata
// is written back into obj via mergeCreateResult.
func Create[T any](ctx context.Context, b Backend, obj *T) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	u.SetResourceVersion("")

	ns := namespaceFromObj(u, info)
	created, err := b.CreateObject(ctx, info.gvr, ns, u)
	if err != nil {
		return fmt.Errorf("create %s: %w", info.gvr.Resource, err)
	}
	// Write back server-assigned metadata so caller sees it.
	mergeCreateResult(obj, created)
	return nil
}

// Update persists a typed CRD at the resourceVersion the caller read. An obj
// without a resourceVersion is an error: a read-modify-write sends the read's
// version, or uses Mutate or ApplyAt.
func Update[T any](ctx context.Context, b Backend, obj *T) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	if u.GetResourceVersion() == "" {
		return fmt.Errorf("update %s %q: resourceVersion is required; use Mutate or ApplyAt for a write without a read", info.gvr.Resource, u.GetName())
	}
	created, err := b.UpdateObject(ctx, info.gvr, ns, u)
	if err != nil {
		return fmt.Errorf("update %s: %w", info.gvr.Resource, err)
	}
	mergeCreateResult(obj, created)
	return nil
}

// UpdateStatus persists a typed CRD's Status via the /status subresource,
// resourceVersion-scoped: unlike Update, obj must already carry a valid
// resourceVersion (as returned by Get) — there is no live-fetch fallback,
// since every caller needing this on a status-subresource kind is racing a
// concurrent writer and wants a stale resourceVersion to surface as a
// conflict rather than be silently papered over.
func UpdateStatus[T any](ctx context.Context, b Backend, obj *T) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	updated, err := b.UpdateObjectStatus(ctx, info.gvr, ns, u)
	if err != nil {
		return fmt.Errorf("update status %s: %w", info.gvr.Resource, err)
	}
	mergeCreateResult(obj, updated)
	return nil
}

// MutateStatus is a compare-and-swap on the /status subresource. It reads
// the live object, calls mutate on it, and writes the status back with the
// read resourceVersion. A concurrent write since the read makes the write
// conflict, and MutateStatus then reads again and calls mutate again, up to
// retry.DefaultRetry attempts. So mutate must derive every change from the
// object it receives and must have no side effects. When mutate reports no
// change, MutateStatus writes nothing and returns false.
//
// The write sends the whole status from the fresh read, so it keeps every
// field that mutate does not touch. A blind merge patch from an earlier read
// would put back stale values of those fields.
func MutateStatus[T any](ctx context.Context, b Backend, name, namespace string, mutate func(obj *T) (bool, error)) (bool, error) {
	var changed bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed = false
		obj, err := Get[T](ctx, b, name, namespace)
		if err != nil {
			return err
		}
		c, err := mutate(obj)
		if err != nil || !c {
			return err
		}
		if err := UpdateStatus(ctx, b, obj); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// Mutate is a compare-and-swap on the main resource. It reads the live
// object, calls mutate on it, and writes it back with the read
// resourceVersion. A write since the read makes the write conflict. Mutate
// then reads again and calls mutate again, up to retry.DefaultRetry
// attempts. So mutate must derive every change from the object it receives
// and must have no side effects. When mutate reports no change, Mutate
// writes nothing and returns false.
//
// The write keeps every field that mutate does not touch. The apiserver
// ignores status on this write; use MutateStatus for status.
//
// Mutate calls Backend.UpdateObject with the read version. It does not call
// Update, whose live-version fallback would skip the precondition.
func Mutate[T any](ctx context.Context, b Backend, name, namespace string, mutate func(obj *T) (bool, error)) (bool, error) {
	var changed bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed = false
		obj, err := Get[T](ctx, b, name, namespace)
		if err != nil {
			return err
		}
		c, err := mutate(obj)
		if err != nil || !c {
			return err
		}
		info, err := gvrInfo[T]()
		if err != nil {
			return err
		}
		u, err := toUnstructured(obj, info)
		if err != nil {
			return err
		}
		updated, err := b.UpdateObject(ctx, info.gvr, namespaceFromObj(u, info), u)
		if err != nil {
			return fmt.Errorf("update %s: %w", info.gvr.Resource, err)
		}
		mergeCreateResult(obj, updated)
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// CreateOrMutate creates obj, or calls Mutate with mutate on the live object
// when the name exists. A delete between the create and the update makes
// Mutate answer NotFound; CreateOrMutate then creates obj again. It makes at
// most two rounds and returns the last error wrapped with %w.
func CreateOrMutate[T any](ctx context.Context, b Backend, obj *T, mutate func(live *T) (bool, error)) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	name := u.GetName()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		c := u.DeepCopy()
		c.SetResourceVersion("")
		created, err := b.CreateObject(ctx, info.gvr, ns, c)
		if err == nil {
			mergeCreateResult(obj, created)
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %s: %w", info.gvr.Resource, err)
		}
		_, err = Mutate[T](ctx, b, name, ns, mutate)
		if err == nil {
			return nil
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("mutate %s %q: %w", info.gvr.Resource, name, err)
		}
		lastErr = err
	}
	return fmt.Errorf("create or mutate %s %q: %w", info.gvr.Resource, name, lastErr)
}

// ErrNotOwned is returned by ApplyOwned when the live object exists and the
// caller's ownership predicate rejects it.
var ErrNotOwned = errors.New("crdstore: object is owned by another writer")

// ApplyOwned creates obj, or updates it only when owned reports true for the
// live object.
//
// It exists because Apply cannot carry this guard. Apply clears
// resourceVersion, calls CreateObject, and on IsAlreadyExists re-Gets purely to
// obtain a resourceVersion before a full-object replace — so a check performed
// before calling Apply is not sufficient: Apply's own internal Get happens
// later and never consults ownership, and an object created in between is still
// clobbered. Apply's contract is unchanged; many call sites depend on it.
//
// Semantics: Get; not found -> Create, looping back to Get on AlreadyExists
// rather than blindly Updating; found and !owned -> ErrNotOwned; found and
// owned -> Update carrying the LIVE resourceVersion, so a concurrent write
// loses with a conflict instead of being silently replaced. One retry from Get
// on conflict.
func ApplyOwned[T any](ctx context.Context, b Backend, obj *T, owned func(live *unstructured.Unstructured) bool) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	name := u.GetName()

	// Two attempts: the second covers a conflict or a create/delete race.
	for attempt := 0; attempt < 2; attempt++ {
		live, getErr := b.GetObject(ctx, info.gvr, ns, name)
		if apierrors.IsNotFound(getErr) {
			u.SetResourceVersion("")
			created, createErr := b.CreateObject(ctx, info.gvr, ns, u)
			if createErr == nil {
				mergeCreateResult(obj, created)
				return nil
			}
			if apierrors.IsAlreadyExists(createErr) {
				// Someone created it between the Get and the Create. Loop back
				// to Get so the ownership check runs against what is really
				// there, rather than replacing it sight unseen.
				continue
			}
			return fmt.Errorf("create %s: %w", info.gvr.Resource, createErr)
		}
		if getErr != nil {
			return fmt.Errorf("get %s: %w", info.gvr.Resource, getErr)
		}
		if owned != nil && !owned(live) {
			return fmt.Errorf("%s %q: %w", info.gvr.Resource, name, ErrNotOwned)
		}
		u.SetResourceVersion(live.GetResourceVersion())
		updated, updErr := b.UpdateObject(ctx, info.gvr, ns, u)
		if updErr == nil {
			mergeCreateResult(obj, updated)
			return nil
		}
		if apierrors.IsConflict(updErr) {
			continue
		}
		return fmt.Errorf("update %s: %w", info.gvr.Resource, updErr)
	}
	return fmt.Errorf("apply %s %q: exhausted retries", info.gvr.Resource, name)
}

// Apply creates or updates a typed CRD. On create, resourceVersion is cleared
// before the call. On IsAlreadyExists, the live object is fetched for its
// resourceVersion, that version is stamped on the object, and Update is
// attempted. A NotFound from that Get or from that Update means a delete ran
// in between; Apply then creates again. It makes at most two rounds. A
// Conflict is returned and not retried.
func Apply[T any](ctx context.Context, b Backend, obj *T) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	name := u.GetName()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		u.SetResourceVersion("")
		created, err := b.CreateObject(ctx, info.gvr, ns, u)
		if err == nil {
			mergeCreateResult(obj, created)
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %s: %w", info.gvr.Resource, err)
		}
		existing, getErr := b.GetObject(ctx, info.gvr, ns, name)
		if apierrors.IsNotFound(getErr) {
			lastErr = getErr
			continue
		}
		if getErr != nil {
			return fmt.Errorf("get existing %s for update: %w", info.gvr.Resource, getErr)
		}
		u.SetResourceVersion(existing.GetResourceVersion())
		created, updErr := b.UpdateObject(ctx, info.gvr, ns, u)
		if updErr == nil {
			mergeCreateResult(obj, created)
			return nil
		}
		if apierrors.IsNotFound(updErr) {
			lastErr = updErr
			continue
		}
		return fmt.Errorf("update %s: %w", info.gvr.Resource, updErr)
	}
	return fmt.Errorf("apply %s %q: %w", info.gvr.Resource, name, lastErr)
}

// ApplyAt writes obj with the caller's read as a precondition. An obj without a
// resourceVersion means the caller read no object: ApplyAt creates it, and an
// existing object answers Conflict. An obj with a resourceVersion updates only
// that version of the live object: a stale version answers Conflict, and an
// object that a delete removed after the read answers Conflict too. ApplyAt
// never retries a Conflict, never replaces an object the caller did not read,
// and never creates an object for a caller that read one.
func ApplyAt[T any](ctx context.Context, b Backend, obj *T) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	u, err := toUnstructured(obj, info)
	if err != nil {
		return err
	}
	ns := namespaceFromObj(u, info)
	gr := schema.GroupResource{Group: info.gvr.Group, Resource: info.gvr.Resource}
	if u.GetResourceVersion() == "" {
		created, err := b.CreateObject(ctx, info.gvr, ns, u)
		if apierrors.IsAlreadyExists(err) {
			err = apierrors.NewConflict(gr, u.GetName(), errors.New("the object was created after it was read"))
		}
		if err != nil {
			return fmt.Errorf("create %s: %w", info.gvr.Resource, err)
		}
		mergeCreateResult(obj, created)
		return nil
	}
	updated, err := b.UpdateObject(ctx, info.gvr, ns, u)
	if apierrors.IsNotFound(err) {
		err = apierrors.NewConflict(gr, u.GetName(), errors.New("the object was deleted after it was read"))
	}
	if err != nil {
		return fmt.Errorf("update %s: %w", info.gvr.Resource, err)
	}
	mergeCreateResult(obj, updated)
	return nil
}

// ApplyAtConflictMessage is the conflict text of a write through ApplyAt.
// createOnly is true when the object carried no resourceVersion. The BFF
// returns the text in a 409 body. The operator returns it in a conflict reply.
func ApplyAtConflictMessage(kind, name string, createOnly bool) string {
	if createOnly {
		return fmt.Sprintf("%s %q exists: read it, then send its metadata.resourceVersion", kind, name)
	}
	return fmt.Sprintf("%s %q changed or was deleted after it was read: read it again and retry. If the read answers 404, create it without metadata.resourceVersion", kind, name)
}

// Delete deletes a typed CRD by name and namespace. namespace "" for
// cluster-scoped kinds. A missing object is not an error. A request surface
// that must report a missing name calls DeleteExisting.
func Delete[T any](ctx context.Context, b Backend, name, namespace string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	if err := b.DeleteObject(ctx, info.gvr, namespace, name); err != nil {
		return fmt.Errorf("delete %s: %w", info.gvr.Resource, err)
	}
	return nil
}

// DeleteExisting deletes a typed CRD by name and namespace. A missing object
// is an error: the function reads the object first and returns the NotFound
// error of that read, wrapped with %w, so apierrors.IsNotFound reads it. A
// request surface calls it, so a delete of a missing name answers not found
// and records no event. A reconciler or a cleanup path calls Delete. A delete
// by another writer between the read and the delete answers nil.
func DeleteExisting[T any](ctx context.Context, b Backend, name, namespace string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	if _, err := b.GetObject(ctx, info.gvr, namespace, name); err != nil {
		return fmt.Errorf("get %s: %w", info.gvr.Resource, err)
	}
	if err := b.DeleteObject(ctx, info.gvr, namespace, name); err != nil {
		return fmt.Errorf("delete %s: %w", info.gvr.Resource, err)
	}
	return nil
}

// DeleteIfUnchanged deletes a typed CRD only while it still carries uid and
// resourceVersion. A write since that read answers Conflict, which the caller
// treats as "the object changed, decide again" rather than as a failure. The
// error is wrapped with %w, so apierrors.IsConflict still reads it.
func DeleteIfUnchanged[T any](ctx context.Context, b Backend, name, namespace, uid, resourceVersion string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	if err := b.DeleteObjectIfUnchanged(ctx, info.gvr, namespace, name, uid, resourceVersion); err != nil {
		return fmt.Errorf("delete %s: %w", info.gvr.Resource, err)
	}
	return nil
}

// PatchStatus merge-patches the /status subresource.
func PatchStatus[T any](ctx context.Context, b Backend, name, namespace string, status any) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	if err := b.PatchObjectStatus(ctx, info.gvr, namespace, name, status); err != nil {
		return fmt.Errorf("patch %s status: %w", info.gvr.Resource, err)
	}
	return nil
}

// PatchAnnotations merge-patches metadata.annotations. A nil *string value
// deletes the key (JSON merge-patch null semantics).
func PatchAnnotations[T any](ctx context.Context, b Backend, name, namespace string, ann map[string]*string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	annMap := make(map[string]any, len(ann))
	for k, v := range ann {
		if v == nil {
			annMap[k] = nil
		} else {
			annMap[k] = *v
		}
	}
	meta := map[string]any{"annotations": annMap}
	if err := b.PatchObjectMeta(ctx, info.gvr, namespace, name, meta); err != nil {
		return fmt.Errorf("patch %s annotations: %w", info.gvr.Resource, err)
	}
	return nil
}

// PatchLabels merge-patches metadata.labels. A nil *string value deletes the
// key (JSON merge-patch null semantics), matching PatchAnnotations.
func PatchLabels[T any](ctx context.Context, b Backend, name, namespace string, labels map[string]*string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	labelMap := make(map[string]any, len(labels))
	for k, v := range labels {
		if v == nil {
			labelMap[k] = nil
		} else {
			labelMap[k] = *v
		}
	}
	meta := map[string]any{"labels": labelMap}
	if err := b.PatchObjectMeta(ctx, info.gvr, namespace, name, meta); err != nil {
		return fmt.Errorf("patch %s labels: %w", info.gvr.Resource, err)
	}
	return nil
}

// PatchMetaAt merge-patches metadata only while the object still carries
// resourceVersion, and returns the resourceVersion after the patch. A nil
// value in meta deletes its key. A write since that version makes the patch
// fail with a conflict, which apierrors.IsConflict reads through the %w wrap.
// A caller that chains its writes from one read moves its own
// resourceVersion forward with the result.
func PatchMetaAt[T any](ctx context.Context, b Backend, name, namespace, resourceVersion string, meta map[string]any) (string, error) {
	info, err := gvrInfo[T]()
	if err != nil {
		return "", err
	}
	rv, err := b.PatchObjectMetaAt(ctx, info.gvr, namespace, name, resourceVersion, meta)
	if err != nil {
		return "", fmt.Errorf("patch %s metadata: %w", info.gvr.Resource, err)
	}
	return rv, nil
}

// PatchFinalizers patches metadata.finalizers.
func PatchFinalizers[T any](ctx context.Context, b Backend, name, namespace string, finalizers []string) error {
	info, err := gvrInfo[T]()
	if err != nil {
		return err
	}
	meta := map[string]any{"finalizers": finalizers}
	if err := b.PatchObjectMeta(ctx, info.gvr, namespace, name, meta); err != nil {
		return fmt.Errorf("patch %s finalizers: %w", info.gvr.Resource, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// toUnstructured converts a typed CRD to *unstructured.Unstructured.
func toUnstructured[T any](obj *T, info kindInfo) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("convert %s to unstructured: %w", info.gvr.Resource, err)
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetAPIVersion("varroa.dev/v1alpha1")
	u.SetKind(info.kind)
	return u, nil
}

// fromUnstructured converts an *unstructured.Unstructured to a typed CRD,
// restoring DeletionTimestamp (which FromUnstructured drops).
func fromUnstructured[T any](u *unstructured.Unstructured) (*T, error) {
	var obj T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &obj); err != nil {
		return nil, err
	}
	// FromUnstructured does not properly deserialize metav1.Time fields.
	if dt := u.GetDeletionTimestamp(); dt != nil {
		setDeletionTimestamp(&obj, dt)
	}
	return &obj, nil
}

// mergeCreateResult replaces the ObjectMeta of obj with the metadata of the
// stored object. It does not change spec or status. A fresh ObjectMeta value
// replaces the old one, so obj shares no memory with the stored object.
func mergeCreateResult(obj any, created *unstructured.Unstructured) {
	if created == nil {
		return
	}
	raw, ok := created.Object["metadata"]
	if !ok {
		return
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return
	}
	var meta metav1.ObjectMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return
	}
	om := reflect.ValueOf(obj).Elem().FieldByName("ObjectMeta")
	if !om.IsValid() || !om.CanSet() {
		return
	}
	om.Set(reflect.ValueOf(meta))
}

// namespaceFromObj extracts the namespace from an unstructured object.
// For cluster-scoped kinds (namespaced=false), returns "".
func namespaceFromObj(u *unstructured.Unstructured, info kindInfo) string {
	if !info.namespaced {
		return ""
	}
	return u.GetNamespace()
}
