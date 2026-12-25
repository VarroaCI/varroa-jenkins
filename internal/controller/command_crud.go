package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// CommandCRUDClient is a narrow interface for the k8s client operations
// that CommandCRUD needs, allowing testability without *ClientsetClient.
type CommandCRUDClient interface {
	// ApplyControllerSpecSSAIfExists applies a sparse Controller spec via
	// server-side apply and never creates the object. A missing object
	// answers apierrors NotFound. See ClientsetClient.ApplyControllerSpecSSAIfExists.
	ApplyControllerSpecSSAIfExists(ctx context.Context, namespace, name string, specPatch map[string]any, fieldManager string, force bool) (*v1alpha1.Controller, []bus.UnappliedRemoval, error)
	// CreateControllerSpecSSA creates the Controller, which fences the name,
	// and claims its spec for fieldManager. See ClientsetClient.
	// CreateControllerSpecSSA.
	CreateControllerSpecSSA(ctx context.Context, namespace, name string, spec map[string]any, fieldManager string) (*v1alpha1.Controller, error)
	// GetControllerPod, DeleteControllerPod, and DeleteControllerPodUID
	// serve the restart of HandleDeletePod (restartControllerPod).
	GetControllerPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	DeleteControllerPod(ctx context.Context, namespace, name string) error
	DeleteControllerPodUID(ctx context.Context, namespace, podName string, uid types.UID, graceSeconds int64) (bool, error)
	// StreamPodLogs streams one container log of the named pod. HandleLogs reads it.
	StreamPodLogs(ctx context.Context, namespace, podName string, opts corev1.PodLogOptions) (io.ReadCloser, error)
	// SetHibernated writes status.hibernated and status.hibernatedAt from a
	// fresh read. HandleUpdate calls it to clear the flag when the
	// submitted patch writes spec.powerState.
	SetHibernated(ctx context.Context, name, namespace string, want bool) (bool, error)
}

// PreflightOptions holds the call-site configuration of a preflight run.
// preflight.Options is an alias of this type: preflight imports this
// package, so this package cannot import preflight.
type PreflightOptions struct {
	OperatorNamespace string
	ManagedNamespaces string // raw MANAGED_NAMESPACES value; "" means cluster-wide mode
	ForUpdate         bool   // the draft updates an existing controller
	PriorVersion      string // the stored spec.version; used only when ForUpdate
	// Prior is the stored Controller before the patch. The quota check
	// charges an update only for its growth over Prior.
	Prior *v1alpha1.Controller
	// PowerWrite is true when the patch writes spec.powerState. A power
	// write clears status.hibernated, so the draft pod runs.
	PowerWrite bool
}

// PreflightFunc is a function that runs preflight checks and returns bus checks.
// Set to a wrapper around preflight.Run in main().
type PreflightFunc func(ctx context.Context, deps PreflightDepsInterface, draft *v1alpha1.Controller, inlineBundle *v1alpha1.ComposedBundleSpec, opts PreflightOptions) []bus.Check

// PreflightDepsInterface is the narrow interface PreflightFunc needs from the
// k8s client. It mirrors preflight.Deps to avoid an import cycle.
type PreflightDepsInterface interface {
	crdstore.Backend
	ListResourceQuotas(ctx context.Context, namespace string) ([]corev1.ResourceQuota, error)
	ListIngressHosts(ctx context.Context) (map[string][]string, error)
	GetNamespace(ctx context.Context, name string) (*corev1.Namespace, error)
}

// LifecycleStateReader is the read interface for drain lifecycle state.
type LifecycleStateReader interface {
	State() LifecycleState
}

// CommandCRUD implements operator-side CRUD handlers for BFF-initiated
// controller operations received over the NATS bus. Each Handle* method
// unmarshals the request, validates against local k8s state, and returns a
// JSON-marshalled response (§3).
type CommandCRUD struct {
	Client            CommandCRUDClient
	Store             crdstore.Backend
	OperatorNamespace string
	ManagedNamespaces string // "" ⇒ cluster-wide mode
	Logger            *slog.Logger

	// Lifecycle is the drain lifecycle store. If nil, create-blocking is
	// skipped (safe in tests or pre-drain operators).
	Lifecycle LifecycleStateReader

	// PreflightCheck runs preflight validation. Must be set by the caller
	// (typically cmd/operator/main.go wraps preflight.Run to break the
	// import cycle). If nil, preflight is skipped.
	PreflightCheck PreflightFunc

	// Controllers reads Controller list pages for HandleList. The operator
	// passes its informer cache, so a page sends no apiserver list request.
	Controllers ListSource

	// Activity publishes the pod.replaced event of a HandleDeletePod
	// restart. A nil Activity publishes nothing.
	Activity *activity.Publisher
}

// --- Shared helpers ---

// crudReply marshals v to JSON for the bus response.
// Returns a JSON error envelope on marshal failure.
func (c *CommandCRUD) crudReply(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		c.Logger.Error("crud reply marshal failed", "error", err)
		errResp, _ := json.Marshal(map[string]string{"error": "internal marshal error", "code": bus.CodeInternal})
		return errResp
	}
	return data
}

// stripManagedFields removes the managedFields entry from metadata to reduce
// response payload size (the largest metadata noise source).
func stripManagedFields(cr *v1alpha1.Controller) {
	cr.ManagedFields = nil
}

// k8sErrToCode maps a k8s API error to a bus error code.
func k8sErrToCode(err error) string {
	if k8serrors.IsNotFound(err) {
		return bus.CodeNotFound
	}
	if k8serrors.IsConflict(err) || k8serrors.IsAlreadyExists(err) {
		return bus.CodeConflict
	}
	return bus.CodeInternal
}

// metaStampRetriable reports whether a metadata stamp failure is worth a
// bounded retry. Transient server-side blips (timeouts, 5xx, 429) and
// conflicts self-heal on retry; validation and not-found errors never will.
func metaStampRetriable(err error) bool {
	return k8serrors.IsConflict(err) ||
		k8serrors.IsTimeout(err) ||
		k8serrors.IsServerTimeout(err) ||
		k8serrors.IsTooManyRequests(err) ||
		k8serrors.IsInternalError(err) ||
		k8serrors.IsUnexpectedServerError(err) ||
		k8serrors.IsServiceUnavailable(err)
}

// preflightDeps returns a deps-like interface for preflight from the client.
func (c *CommandCRUD) preflightDeps() PreflightDepsInterface {
	if cc, ok := c.Client.(PreflightDepsInterface); ok {
		return cc
	}
	// In tests with a fake client, preflight is bypassed via PreflightCheck.
	// This should never be reached when PreflightCheck is nil.
	return nil
}

// --- Handle* methods ---

// HandleList handles operator.<cluster>.controllers.list.
//
// Rows sort by "namespace/name". A reply holds whole rows up to
// bus.ListPageBudget. pageList in list_page.go builds the page. Next names the
// last row of a full page, and the caller passes it back as After to read the
// following rows. Rows come from the operator's informer cache, not an
// apiserver list.
func (c *CommandCRUD) HandleList(data []byte) []byte {
	var req bus.ControllersListRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersListResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}
	if c.Controllers == nil {
		return c.crudReply(bus.ControllersListResponse{Code: bus.CodeInternal, Error: "controller list source not set"})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	items, err := c.Controllers.ListControllers(ctx, req.Namespace)
	if err != nil {
		c.Logger.Error("list controllers failed", "namespace", req.Namespace, "error", err)
		return c.crudReply(bus.ControllersListResponse{Error: err.Error(), Code: bus.CodeInternal})
	}
	rows, next, err := pageList(items, req.After, bus.ListPageBudget, func(cr *v1alpha1.Controller) (json.RawMessage, error) {
		stripManagedFields(cr)
		raw, err := json.Marshal(cr)
		if err != nil {
			c.Logger.Error("marshal controller failed", "name", cr.Name, "namespace", cr.Namespace, "error", err)
		}
		return raw, err
	})
	if err != nil {
		return c.crudReply(bus.ControllersListResponse{Code: bus.CodeInternal, Error: listPageErr(err)})
	}

	reply, err := json.Marshal(bus.ControllersListResponse{Items: rows, Next: next})
	if err != nil {
		c.Logger.Error("crud reply marshal failed", "error", err)
		return c.crudReply(bus.ControllersListResponse{Error: "marshal error", Code: bus.CodeInternal})
	}
	if len(reply) > bus.ListPageBudget {
		return c.crudReply(bus.ControllersListResponse{Code: bus.CodeInternal, Error: "list page too large"})
	}
	return reply
}

// HandleGet handles operator.<cluster>.controllers.get.
func (c *CommandCRUD) HandleGet(data []byte) []byte {
	var req bus.ControllersGetRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersGetResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cr, err := crdstore.Get[v1alpha1.Controller](ctx, c.Store, req.Name, req.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersGetResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		c.Logger.Error("get controller failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		return c.crudReply(bus.ControllersGetResponse{Error: err.Error(), Code: bus.CodeInternal})
	}

	stripManagedFields(cr)
	raw, err := json.Marshal(cr)
	if err != nil {
		return c.crudReply(bus.ControllersGetResponse{Error: "marshal error", Code: bus.CodeInternal})
	}

	return c.crudReply(bus.ControllersGetResponse{Item: raw})
}

// inlineBundleMatches reports whether the inline bundle previously created for
// this controller matches the replayed request's bundle. A replay is only
// idempotent if the WHOLE request matches: comparing the controller spec alone
// would report success for a replay whose inline bundle content differs (the
// ComposedBundleRef name is identical either way) or whose bundle has since
// been deleted, silently leaving the controller on stale or missing
// configuration. A create with no inline bundle trivially matches.
func (c *CommandCRUD) inlineBundleMatches(bundle *v1alpha1.ComposedBundleSpec, name, namespace string) bool {
	if bundle == nil {
		return true
	}
	existing, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), c.Store, inlineBundleName(name), namespace)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(existing.Spec, *bundle)
}

// HandleCreate handles operator.<cluster>.controllers.create.
func (c *CommandCRUD) HandleCreate(data []byte) []byte {
	var req bus.ControllersCreateRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersCreateResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}

	// Drain-block: reject creates (including dry-run) when the cluster is
	// draining or drained. This is the authoritative operator-side check.
	if c.Lifecycle != nil {
		if st := c.Lifecycle.State(); st.State != bus.ClusterStateActive {
			return c.crudReply(bus.ControllersCreateResponse{
				Code:  bus.CodeDraining,
				Error: fmt.Sprintf("cluster is %s: controller creation is blocked", st.State),
			})
		}
	}

	// Unmarshal the controller CR from the request.
	var cr v1alpha1.Controller
	if err := json.Unmarshal(req.Controller, &cr); err != nil {
		return c.crudReply(bus.ControllersCreateResponse{Error: "invalid controller JSON", Code: bus.CodeInvalid})
	}

	if cr.Name == "" {
		return c.crudReply(bus.ControllersCreateResponse{Error: "metadata.name is required", Code: bus.CodeInvalid})
	}

	// Set namespace/APIVersion/Kind.
	cr.Namespace = req.Namespace
	cr.APIVersion = "varroa.dev/v1alpha1"
	cr.Kind = "Controller"

	// Validate existing bundle reference with exact-namespace resolution.
	if cr.Spec.ComposedBundleRef != nil {
		lookupNS := cr.Spec.ComposedBundleRef.Namespace
		if lookupNS == "" {
			lookupNS = req.Namespace
		}
		if _, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), c.Store, cr.Spec.ComposedBundleRef.Name, lookupNS); err != nil {
			msg := fmt.Sprintf("composedBundle %q not found in namespace %q (set spec.composedBundleRef.namespace if it lives elsewhere)", cr.Spec.ComposedBundleRef.Name, lookupNS)
			return c.crudReply(bus.ControllersCreateResponse{Error: msg, Code: bus.CodeInvalid})
		}
	}

	// Unmarshal optional inline bundle.
	var bundle *v1alpha1.ComposedBundleSpec
	if req.Bundle != nil {
		bundle = &v1alpha1.ComposedBundleSpec{}
		if err := json.Unmarshal(req.Bundle, bundle); err != nil {
			return c.crudReply(bus.ControllersCreateResponse{Error: "invalid bundle spec", Code: bus.CodeInvalid})
		}
	}

	// Idempotent replay: a create whose first reply was lost (client timeout,
	// transport reconnect) arrives again after the controller already exists.
	// Create tools advertise idempotentHint=true — an identical repeat must
	// converge on the existing object, not fail the name-exists preflight,
	// which reads to the caller as "create failed" for a create that
	// succeeded. Only an identical spec converges; a different spec falls
	// through to preflight and keeps failing as a genuine name conflict.
	// Dry-run is exempt: it persists nothing, so the name-exists check is the
	// informative answer.
	if !req.DryRun {
		if existing, err := crdstore.Get[v1alpha1.Controller](context.Background(), c.Store, cr.Name, req.Namespace); err == nil {
			// Shallow copy is safe: only the ComposedBundleRef pointer is
			// reassigned on the copy, never mutated through.
			want := cr.Spec
			if bundle != nil {
				want.ComposedBundleRef = &v1alpha1.ComposedBundleRef{Name: inlineBundleName(cr.Name)}
			}
			if reflect.DeepEqual(existing.Spec, want) && c.inlineBundleMatches(bundle, cr.Name, req.Namespace) {
				out := existing.DeepCopy()
				stripManagedFields(out)
				raw, merr := json.Marshal(out)
				if merr != nil {
					return c.crudReply(bus.ControllersCreateResponse{Error: "marshal error", Code: bus.CodeInternal})
				}
				c.Logger.Info("controller create replay converged on existing object",
					"namespace", req.Namespace, "name", cr.Name)
				return c.crudReply(bus.ControllersCreateResponse{Item: raw})
			}
		}
	}

	// Run preflight checks (if configured).
	if c.PreflightCheck != nil {
		checks := c.PreflightCheck(context.Background(), c.preflightDeps(), &cr, bundle, PreflightOptions{
			OperatorNamespace: c.OperatorNamespace,
			ManagedNamespaces: c.ManagedNamespaces,
		})

		// Check for failures.
		var failing []bus.Check
		for _, ch := range checks {
			if ch.Status == "fail" {
				failing = append(failing, ch)
			}
		}
		if len(failing) > 0 {
			code := bus.CodeInvalid
			failingIDs := make([]string, len(failing))
			for i, ch := range failing {
				failingIDs[i] = ch.ID
				if ch.ID == "name" {
					code = bus.CodeConflict
				}
			}
			// Log operator-side: the failing checks travel back over the bus,
			// but remote preflight failures must also be debuggable from this
			// cluster's logs.
			c.Logger.Warn("controller create preflight failed",
				"namespace", req.Namespace, "name", cr.Name,
				"failingChecks", failingIDs, "dryRun", req.DryRun)
			return c.crudReply(bus.ControllersCreateResponse{
				Checks: checks,
				Error:  "preflight failed",
				Code:   code,
			})
		}

		// DryRun: reply with checks only, nothing persisted.
		if req.DryRun {
			return c.crudReply(bus.ControllersCreateResponse{Checks: checks})
		}
	} else if req.DryRun {
		// No preflight function configured; dry-run with no checks.
		return c.crudReply(bus.ControllersCreateResponse{Checks: []bus.Check{}})
	}

	// madeBundle is the inline bundle object that THIS invocation created, with
	// the UID and resourceVersion of the create. It is nil when the bundle
	// already existed with an equal spec, so a reused bundle is never marked
	// and never deleted on rollback.
	var madeBundle *v1alpha1.ComposedBundle

	// Inline bundle: create the ComposedBundle first.
	if req.Bundle != nil {
		bundleName := inlineBundleName(cr.Name)
		existing, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), c.Store, bundleName, req.Namespace)
		if err == nil {
			// Equal spec: reuse the existing bundle. This invocation did not
			// create it, so madeBundle stays nil and rollback leaves it.
			if !reflect.DeepEqual(existing.Spec, *bundle) {
				return c.crudReply(bus.ControllersCreateResponse{
					Error: "bundle " + bundleName + " exists with different spec",
					Code:  bus.CodeConflict,
				})
			}
		} else if k8serrors.IsNotFound(err) {
			cb := &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: bundleName, Namespace: req.Namespace},
				Spec:       *bundle,
			}
			cb.APIVersion = "varroa.dev/v1alpha1"
			cb.Kind = "ComposedBundle"
			if err := crdstore.Create[v1alpha1.ComposedBundle](context.Background(), c.Store, cb); err != nil {
				if k8serrors.IsAlreadyExists(err) {
					return c.crudReply(bus.ControllersCreateResponse{
						Error: "bundle " + bundleName + " exists",
						Code:  bus.CodeConflict,
					})
				}
				c.Logger.Error("create inline bundle failed", "bundle", bundleName, "error", err)
				return c.crudReply(bus.ControllersCreateResponse{Error: "failed to create bundle", Code: bus.CodeInternal})
			}
			madeBundle = cb
		} else {
			c.Logger.Error("get inline bundle failed", "bundle", bundleName, "error", err)
			return c.crudReply(bus.ControllersCreateResponse{Error: "failed to check existing bundle", Code: bus.CodeInternal})
		}
		cr.Spec.ComposedBundleRef = &v1alpha1.ComposedBundleRef{Name: bundleName}
	}

	// Create the Controller and claim its spec as the user-facing field
	// manager. Create hardcodes "varroa-ui": bus.ControllersCreateRequest
	// carries no FieldManager field (the req.FieldManager default in
	// HandleUpdate belongs to update, not create). The create is the
	// duplicate-name fence: a create over an existing object answers
	// AlreadyExists and writes nothing. The preflight name check above is an
	// early answer only, because two creates can both pass it.
	specJSON, err := json.Marshal(cr.Spec)
	if err != nil {
		return c.crudReply(bus.ControllersCreateResponse{Error: "marshal controller spec", Code: bus.CodeInternal})
	}
	var specMap map[string]any
	if err := json.Unmarshal(specJSON, &specMap); err != nil {
		return c.crudReply(bus.ControllersCreateResponse{Error: "unmarshal controller spec", Code: bus.CodeInternal})
	}
	applied, err := c.Client.CreateControllerSpecSSA(context.Background(), req.Namespace, cr.Name, specMap, "varroa-ui")
	if err != nil && errors.Is(err, ErrControllerSpecClaim) {
		// The object exists and this create made it, so the inline bundle
		// stays: the created Controller references it. The spec claim is
		// incomplete and the object keeps the create's Update entry until the
		// next varroa-ui spec write repairs it. Answer
		// success with the created object, as the label stamp below does.
		c.Logger.Error("create succeeded but spec ownership claim failed",
			"namespace", req.Namespace, "name", cr.Name, "error", err)
		if applied == nil {
			return c.crudReply(bus.ControllersCreateResponse{Error: fmt.Sprintf("controller %s was created but could not be read back", cr.Name), Code: bus.CodeInternal})
		}
		err = nil
	}
	if err != nil {
		// Best-effort cleanup of the inline bundle — only when this invocation
		// created it; a reused bundle is never deleted. A replaced Controller
		// may reference the bundle, so a replaced create keeps it.
		if madeBundle != nil && !errors.Is(err, errControllerReplaced) {
			if delErr := c.rollbackInlineBundle(context.Background(), cr.Name, madeBundle); delErr != nil {
				c.Logger.Warn("failed to clean up orphaned bundle", "bundle", madeBundle.Name, "error", delErr)
			}
		}
		if k8serrors.IsAlreadyExists(err) {
			c.Logger.Info("controller create refused an existing name",
				"namespace", req.Namespace, "name", cr.Name)
			return c.crudReply(bus.ControllersCreateResponse{
				Error: fmt.Sprintf("controller %s already exists in namespace %s", cr.Name, req.Namespace),
				Code:  bus.CodeConflict,
			})
		}
		c.Logger.Error("create controller failed", "namespace", req.Namespace, "name", cr.Name, "error", err)
		return c.crudReply(bus.ControllersCreateResponse{
			Error: fmt.Sprintf("failed to create controller: %s", err.Error()),
			Code:  k8sErrToCode(err),
		})
	}

	// Only a bundle that this call made gets the mark. A reused bundle can be
	// one that a person wrote.
	if madeBundle != nil {
		if merr := c.markInlineBundle(context.Background(), madeBundle, applied.UID); merr != nil {
			c.Logger.Warn("inline bundle not marked; it stays when the controller is deleted",
				"namespace", req.Namespace, "bundle", madeBundle.Name, "error", merr)
		}
	}

	// Request-supplied labels/annotations are written in a SEPARATE metadata
	// merge patch from the operator's client — never in the SSA manifest and
	// never under "varroa-ui". ownedLeaves reads only f:spec, and every SSA
	// manifest carries just metadata.name/namespace, so if varroa-ui owned the
	// labels the next varroa-ui spec apply that omitted them would DELETE them
	// and create-time labels would vanish on first edit. Finalizers stay
	// excluded: the operator adds those.
	//
	// The stamp is retried a bounded number of times so a transient API blip
	// self-heals and the labels/annotations actually land.
	//
	// stamped records whether the stamp actually ran AND succeeded. It gates the
	// post-stamp re-read below: when the stamp was skipped (no request
	// labels/annotations) or failed after the bounded retries, `applied` is
	// already the right reply body.
	stamped := false
	if len(cr.Labels) > 0 || len(cr.Annotations) > 0 {
		meta := map[string]any{}
		if len(cr.Labels) > 0 {
			meta["labels"] = cr.Labels
		}
		if len(cr.Annotations) > 0 {
			meta["annotations"] = cr.Annotations
		}
		if perr := retry.OnError(retry.DefaultRetry, metaStampRetriable, func() error {
			return c.Store.PatchObjectMeta(context.Background(), controllerGVR, req.Namespace, cr.Name, meta)
		}); perr != nil {
			// The create SUCCEEDED and the Controller exists: the SSA apply above
			// already persisted it. Only the request-supplied labels/annotations
			// did not land. The 201 body is the Controller CRD with no warning
			// channel, so this is log-only — the caller still receives the
			// successful create reply, and a caller that needs the metadata can
			// re-apply it. The missing metadata is non-destructive and
			// self-correctable, so it must not be turned into a destructive
			// rollback of a create that actually worked.
			c.Logger.Error("create succeeded but stamping metadata failed; labels/annotations not applied",
				"namespace", req.Namespace, "name", cr.Name, "error", perr)
		} else {
			stamped = true
		}
	}

	// Reply with the created CR. `applied` predates the metadata stamp (the SSA
	// apply above runs first), so when the stamp succeeded the body must be
	// re-read to carry the labels/annotations that actually landed. The re-read
	// is best-effort: a read-after-write blip must not turn a create that worked
	// into an error, so fall back to `applied` on failure.
	reply := applied
	if stamped {
		if live, err := crdstore.Get[v1alpha1.Controller](context.Background(), c.Store, cr.Name, req.Namespace); err == nil && live != nil {
			reply = live
		} else {
			c.Logger.Warn("create metadata stamp succeeded but re-read failed; replying with pre-stamp object",
				"namespace", req.Namespace, "name", cr.Name, "error", err)
		}
	}

	stripManagedFields(reply)
	raw, err := json.Marshal(reply)
	if err != nil {
		return c.crudReply(bus.ControllersCreateResponse{Error: "marshal error", Code: bus.CodeInternal})
	}

	return c.crudReply(bus.ControllersCreateResponse{Item: raw})
}

// HandleUpdate handles operator.<cluster>.controllers.update.
func (c *CommandCRUD) HandleUpdate(data []byte) []byte {
	var req bus.ControllersUpdateRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}

	ctx := context.Background()

	// Fetch existing CRD.
	existing, err := crdstore.Get[v1alpha1.Controller](ctx, c.Store, req.Name, req.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersUpdateResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		c.Logger.Error("get controller for update failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		return c.crudReply(bus.ControllersUpdateResponse{Error: err.Error(), Code: bus.CodeInternal})
	}

	// Decode the patch.
	var patch map[string]interface{}
	if err := json.Unmarshal(req.Patch, &patch); err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "invalid patch JSON", Code: bus.CodeInvalid})
	}

	// Defense-in-depth: only spec/apiVersion/kind top-level keys allowed.
	for k := range patch {
		if k != "spec" && k != "apiVersion" && k != "kind" {
			return c.crudReply(bus.ControllersUpdateResponse{
				Error: fmt.Sprintf("patch may only contain spec, apiVersion, or kind; got %q", k),
				Code:  bus.CodeInvalid,
			})
		}
	}

	// Merge-patch (RFC 7386) on the raw JSON: one marshal of the existing CR
	// and one unmarshal of the merged result, instead of the previous
	// marshal→map→merge→marshal→unmarshal round-trip of the whole CR.
	existingJSON, err := json.Marshal(existing)
	if err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "json marshal failed", Code: bus.CodeInternal})
	}
	mergedJSON, err := jsonpatch.MergePatch(existingJSON, req.Patch)
	if err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "invalid patch JSON", Code: bus.CodeInvalid})
	}

	var updated v1alpha1.Controller
	if err := json.Unmarshal(mergedJSON, &updated); err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "json unmarshal failed", Code: bus.CodeInternal})
	}

	// Validate cell role immutability. A cell has an emptyDir home and
	// a different StatefulSet shape, so the role never changes in place.
	if v1alpha1.IsCell(existing) != v1alpha1.IsCell(&updated) {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "cell.enabled is immutable", Code: bus.CodeInvalid})
	}

	// Validate ingress mode immutability. A missing block counts as subdomain,
	// the same as the CRD rule on ControllerSpec.
	if existing.Spec.IngressSpec.RoutingMode() != updated.Spec.IngressSpec.RoutingMode() {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "ingressSpec.mode is immutable", Code: bus.CodeInvalid})
	}

	// Validate ingress mode enum.
	if updated.Spec.IngressSpec != nil {
		mode := updated.Spec.IngressSpec.Mode
		if mode != "" && mode != "subdomain" && mode != "path" {
			return c.crudReply(bus.ControllersUpdateResponse{
				Error: "ingressSpec.mode must be \"subdomain\" or \"path\"",
				Code:  bus.CodeInvalid,
			})
		}
		if err := ValidateIngressAnnotations(updated.Spec.IngressSpec.Annotations); err != nil {
			return c.crudReply(bus.ControllersUpdateResponse{Error: err.Error(), Code: bus.CodeInvalid})
		}
	}

	// Validate that composedBundleRef (if set) names an existing ComposedBundle.
	if updated.Spec.ComposedBundleRef != nil {
		lookupNS := updated.Spec.ComposedBundleRef.Namespace
		if lookupNS == "" {
			lookupNS = req.Namespace
		}
		if _, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, c.Store, updated.Spec.ComposedBundleRef.Name, lookupNS); err != nil {
			return c.crudReply(bus.ControllersUpdateResponse{
				Error: fmt.Sprintf("composedBundle %q not found in namespace %q (set spec.composedBundleRef.namespace if it lives elsewhere)", updated.Spec.ComposedBundleRef.Name, lookupNS),
				Code:  bus.CodeInvalid,
			})
		}
	}

	// A power write clears status.hibernated after the apply.
	powerWrite := false
	if spec, ok := patch["spec"].(map[string]interface{}); ok {
		_, powerWrite = spec["powerState"]
	}

	// Run preflight on the updated spec (if configured).
	if c.PreflightCheck != nil {
		checks := c.PreflightCheck(ctx, c.preflightDeps(), &updated, nil, PreflightOptions{
			OperatorNamespace: c.OperatorNamespace,
			ManagedNamespaces: c.ManagedNamespaces,
			ForUpdate:         true,
			PriorVersion:      existing.Spec.Version,
			Prior:             existing,
			PowerWrite:        powerWrite,
		})

		var failing []bus.Check
		for _, ch := range checks {
			if ch.Status == "fail" {
				failing = append(failing, ch)
			}
		}
		if len(failing) > 0 {
			return c.crudReply(bus.ControllersUpdateResponse{
				Checks: checks,
				Error:  "preflight failed",
				Code:   bus.CodeInvalid,
			})
		}
	}

	// Build the sparse spec map (fields-to-own) from req.Patch's "spec" key.
	// The map is passed to ApplyControllerSpecSSAIfExists, which completes it with the
	// leaves this manager already owns (read from metadata.managedFields) and
	// translates nulls to removals. No typed round-trip, so zero-valued
	// non-omitempty fields are never serialized unless the user explicitly
	// included them in the patch.
	var specPatch map[string]any
	if specRaw, ok := patch["spec"]; ok {
		specJSON, err := json.Marshal(specRaw)
		if err != nil {
			return c.crudReply(bus.ControllersUpdateResponse{Error: "invalid spec JSON", Code: bus.CodeInvalid})
		}
		if err := json.Unmarshal(specJSON, &specPatch); err != nil {
			return c.crudReply(bus.ControllersUpdateResponse{Error: "invalid spec JSON", Code: bus.CodeInvalid})
		}
	}

	// Apply via server-side apply.
	fieldManager := req.FieldManager
	if fieldManager == "" {
		fieldManager = "varroa-ui" // defense-in-depth: never apply with empty manager
	}
	result, unapplied, err := c.Client.ApplyControllerSpecSSAIfExists(ctx, req.Namespace, req.Name, specPatch, fieldManager, req.Force)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersUpdateResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		if errors.Is(err, ErrNullInList) {
			return c.crudReply(bus.ControllersUpdateResponse{Error: err.Error(), Code: bus.CodeInvalid})
		}
		if conflicts := SSAConflicts(err); conflicts != nil {
			busConflicts := make([]bus.FieldConflict, len(conflicts))
			for i, fc := range conflicts {
				busConflicts[i] = bus.FieldConflict{Field: fc.Field, Manager: fc.Manager, Message: fc.Message}
			}
			return c.crudReply(bus.ControllersUpdateResponse{
				Error: "field conflict", Code: bus.CodeConflict, Conflicts: busConflicts,
			})
		}
		c.Logger.Error("update controller failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		return c.crudReply(bus.ControllersUpdateResponse{
			Error: fmt.Sprintf("failed to update controller: %s", err.Error()),
			Code:  k8sErrToCode(err),
		})
	}

	// A power write clears hibernation. This is the UI/MCP/CLI power path
	// (setPowerState → PATCH → HandleUpdate → ApplyControllerSpecSSAIfExists), and the
	// frozen design requires the flag cleared at EVERY power write, not just
	// brood's — a coalesced Stop→Start through the dashboard leaves
	// Running + hibernated=true otherwise, and the controller re-hibernates.
	// The clear goes through SetHibernated (a status write): assigning
	// cr.Status.Hibernated=false here would be dropped, because the flag is
	// excluded from the end-of-reconcile status patch.
	//
	// Trigger on KEY PRESENCE, not on a non-empty string value: clearing
	// powerState back to "" (the default Running) and writing an explicit JSON
	// null are both power writes too, and the frozen spec says ANY write that
	// changes spec.powerState clears status.hibernated.
	if _, ok := specPatch["powerState"]; ok {
		if _, herr := c.Client.SetHibernated(ctx, req.Name, req.Namespace, false); herr != nil {
			c.Logger.Error("clear hibernation on power write failed", "namespace", req.Namespace, "name", req.Name, "error", herr)
			return c.crudReply(bus.ControllersUpdateResponse{
				Error: fmt.Sprintf("failed to clear hibernation after power write: %s", herr.Error()),
				Code:  bus.CodeInternal,
			})
		}
	}

	// 6.2: report requested removals (explicit nulls) that did not take effect.
	// The seam computed unapplied against the applied object's UNSTRUCTURED
	// spec — the same computation the BFF's local route gets from its own
	// ApplyControllerSpecSSAIfExists call, so the two routes are identical by
	// construction. Ownership is deliberately NOT reported: stripManagedFields
	// below removes metadata.managedFields before the NATS reply, so it could
	// not survive the hop on this route.
	stripManagedFields(result)
	raw, err := json.Marshal(result)
	if err != nil {
		return c.crudReply(bus.ControllersUpdateResponse{Error: "marshal error", Code: bus.CodeInternal})
	}

	return c.crudReply(bus.ControllersUpdateResponse{Item: raw, UnappliedRemovals: unapplied})
}

// HandleDelete handles operator.<cluster>.controllers.delete.
func (c *CommandCRUD) HandleDelete(data []byte) []byte {
	var req bus.ControllersDeleteRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersDeleteResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := crdstore.DeleteExisting[v1alpha1.Controller](ctx, c.Store, req.Name, req.Namespace); err != nil {
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersDeleteResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		return c.crudReply(bus.ControllersDeleteResponse{
			Error: fmt.Sprintf("failed to delete controller: %s", err.Error()),
			Code:  k8sErrToCode(err),
		})
	}

	return c.crudReply(bus.ControllersDeleteResponse{})
}

// HandleDeletePod handles operator.<cluster>.controllers.deletepod.
func (c *CommandCRUD) HandleDeletePod(data []byte) []byte {
	var req bus.ControllersDeletePodRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersDeleteResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	e, err := restartControllerPod(ctx, c.Client, req.Namespace, req.Name, v1alpha1.ReasonRestartRequested,
		"deleted the pod for a restart request")
	if err != nil {
		return c.crudReply(bus.ControllersDeleteResponse{
			Error: fmt.Sprintf("failed to delete pod: %s", err.Error()),
			Code:  k8sErrToCode(err),
		})
	}
	if e != nil && c.Activity != nil {
		c.Activity.Publish(*e)
	}

	return c.crudReply(bus.ControllersDeleteResponse{})
}

// splitManagedNamespaces splits a space- and/or comma-separated string into a
// non-nil string slice, dropping empty entries. Returns nil if the input is
// empty or contains only separators (cluster-wide mode). Exact tokenization
// matches the BFF's parseManagedNamespaces (internal/api/handlers_namespaces.go).
func splitManagedNamespaces(raw string) []string {
	if raw == "" {
		return nil
	}
	f := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ' ' || r == ','
	})
	if len(f) == 0 {
		return nil
	}
	return f
}

// HandleNamespacesList serves operator.<cluster>.namespaces.list: the target
// cluster's raw deployable-namespace discovery inputs (F4). No caller claims
// are involved — the ACL'd bus is the trust boundary; the core BFF applies
// caller-scope assembly.
func (c *CommandCRUD) HandleNamespacesList(data []byte) []byte {
	// Request body is an empty object; tolerate any bytes (no fields to decode).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	defaults, err := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, c.Store, provisioningDefaultsName, "")
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			c.Logger.Error("namespaces.list: provisioning defaults read failed", "error", err)
			return c.crudReply(bus.NamespacesListResponse{Error: "failed to read provisioning defaults", Code: bus.CodeInternal})
		}
		defaults = &v1alpha1.ProvisioningDefaults{}
	}

	curatedDefault := defaults.Spec.DefaultNamespace
	if curatedDefault == "" {
		curatedDefault = "varroa"
	}
	curated := []string{curatedDefault}
	for _, ns := range defaults.Spec.Namespaces {
		if ns != curatedDefault {
			curated = append(curated, ns)
		}
	}

	return c.crudReply(bus.NamespacesListResponse{
		ManagedNamespaces: splitManagedNamespaces(c.ManagedNamespaces),
		CuratedNamespaces: curated,
		CuratedDefault:    curatedDefault,
	})
}

// MergeMap recursively merges src into dst. Arrays and scalars from src overwrite dst.
// Exported so both internal/api/handlers.go and internal/controller/command_crud.go use one copy.
func MergeMap(dst, src map[string]interface{}) {
	for k, v := range src {
		if dstMap, ok := dst[k].(map[string]interface{}); ok {
			if srcMap, ok := v.(map[string]interface{}); ok {
				MergeMap(dstMap, srcMap)
				continue
			}
		}
		dst[k] = v
	}
}

// ValidateIngressAnnotations rejects annotation keys that aren't valid Kubernetes
// qualified names.
func ValidateIngressAnnotations(annotations map[string]string) error {
	for k := range annotations {
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return fmt.Errorf("ingressSpec.annotations key %q invalid: %s", k, strings.Join(errs, "; "))
		}
	}
	return nil
}
