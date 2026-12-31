package controller

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// SetupWithManager registers this reconciler with a controller-runtime Manager.
// It watches Controller CRDs and enqueues reconcile requests on changes.
// The existing phase state machine (Pending→Provisioning→Running→Connected→Failed)
// becomes the Reconcile body.
func (r *Reconciler) SetupWithManager(mgr manager.Manager) error {
	b := builder.ControllerManagedBy(mgr).
		For(&v1alpha1.Controller{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.maxConcurrentReconciles,
			NeedLeaderElection:      ptr.To(false),
		}).
		WithEventFilter(predicate.Funcs{
			// Skip periodic status-only updates to avoid tight loops.
			UpdateFunc: func(e event.UpdateEvent) bool {
				if e.ObjectNew == nil || e.ObjectOld == nil {
					return true
				}
				// Only reconcile on spec or metadata changes; status-only
				// updates are triggered by our own patches and should not
				// cause a re-reconcile.
				oldCtrl, _ := e.ObjectOld.(*v1alpha1.Controller)
				newCtrl, _ := e.ObjectNew.(*v1alpha1.Controller)
				if oldCtrl == nil || newCtrl == nil {
					return true
				}
				if oldCtrl.Generation != newCtrl.Generation {
					return true
				}
				return annotationBumped(oldCtrl, newCtrl, annotationWakeRequested) ||
					annotationBumped(oldCtrl, newCtrl, annotationForceReprovision)
			},
		}).
		// On-demand reconcile triggers (BFF "reconcile"/"reprovision"/wake
		// relayed over NATS) enqueue events on this channel. The predicate above
		// only fires on generation changes, so without this an explicit reconcile
		// with no spec change would never run.
		WatchesRawSource(source.Channel(r.reconcileEvents, &handler.EnqueueRequestForObject{})).
		// React immediately when RBAC CRDs change: enqueue all Controllers so
		// the updated JenkinsRole/JenkinsRoleBinding is pushed live rather than
		// waiting for the next periodic tick.
		Watches(&v1alpha1.JenkinsRoleBinding{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllControllers)).
		Watches(&v1alpha1.JenkinsRole{}, handler.EnqueueRequestsFromMapFunc(r.enqueueAllControllers)).
		// React immediately when a ControllerClass changes: re-enqueue only
		// Controllers referencing that class so class edits converge without
		// waiting for the next periodic tick.
		Watches(&v1alpha1.ControllerClass{}, handler.EnqueueRequestsFromMapFunc(r.enqueueControllersForClass))
	for _, w := range r.featureWatches() {
		b = b.Watches(w.object, handler.EnqueueRequestsFromMapFunc(w.enqueue), builder.WithPredicates(w.filter))
	}
	return b.Complete(r)
}

// featureWatch is a watch that exists only with its feature on.
type featureWatch struct {
	object  client.Object
	enqueue handler.MapFunc
	filter  predicate.Predicate
}

// featureWatches answers the watches of the features that are on.
func (r *Reconciler) featureWatches() []featureWatch {
	if r.secretsState == nil {
		return nil
	}
	// The check of the engine writes its status each 30 seconds. Only a change
	// of the spec starts a pass.
	return []featureWatch{
		{&v1alpha1.SecretsEngine{}, r.enqueueCells, predicate.GenerationChangedPredicate{}},
		{&v1alpha1.Tenant{}, r.enqueueCellsOfTenant, declarationsChanged()},
	}
}

// enqueueCells returns a request for each cell.
func (r *Reconciler) enqueueCells(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.cellRequests(ctx, func(*v1alpha1.Controller) bool { return true })
}

// enqueueCellsOfTenant returns a request for each cell that lists the Tenant obj
// in its status. SecretsStateSender takes the tenants from the same list.
func (r *Reconciler) enqueueCellsOfTenant(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.cellRequests(ctx, func(cr *v1alpha1.Controller) bool {
		return cr.Status.Cell != nil && slices.Contains(cr.Status.Cell.Tenants, obj.GetName())
	})
}

// cellRequests returns a request for each cell that keep accepts.
func (r *Reconciler) cellRequests(ctx context.Context, keep func(*v1alpha1.Controller) bool) []reconcile.Request {
	controllers, err := crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
	if err != nil {
		r.Logger.Error("list the cells for a watch", "error", err)
		return nil
	}
	var reqs []reconcile.Request
	for _, cr := range controllers {
		if v1alpha1.IsCell(cr) && keep(cr) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}})
		}
	}
	return reqs
}

// enqueueAllControllers returns a reconcile.Request for every Controller CR
// in the cluster. Used as the watch handler for JenkinsRole/JenkinsRoleBinding
// so that any RBAC CRD change immediately triggers reconciliation of all
// controllers rather than waiting for the periodic tick.
func (r *Reconciler) enqueueAllControllers(ctx context.Context, _ client.Object) []reconcile.Request {
	controllers, err := crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
	if err != nil {
		r.Logger.Error("enqueueAllControllers: list failed", "error", err)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(controllers))
	for _, cr := range controllers {
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace},
		})
	}
	return reqs
}

// enqueueControllersForClass re-enqueues only Controllers whose
// spec.className matches the changed ControllerClass's name — narrower
// than enqueueAllControllers (used for JenkinsRole, which affects every
// Controller) since most Controllers won't reference any given class.
func (r *Reconciler) enqueueControllersForClass(ctx context.Context, obj client.Object) []reconcile.Request {
	class, ok := obj.(*v1alpha1.ControllerClass)
	if !ok {
		return nil
	}
	controllers, err := crdstore.List[v1alpha1.Controller](ctx, r.store, "", "")
	if err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, c := range controllers {
		if c.Spec.ClassName == class.Name {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: c.Namespace, Name: c.Name}})
		}
	}
	return reqs
}

// Reconcile implements the controller-runtime reconcile.Reconciler interface.
// It drives the phase state machine: Pending→Provisioning→Running→Connected→Failed.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	// Shard-ownership gate: if we don't own this controller, drop the request
	// requeue-free — the owning replica maintains the periodic cycle. A shard
	// release waits for the tick, and cancels ctx when that wait ends.
	ctx, leave, owned := r.enterShard(ctx, req.Namespace, req.Name)
	if !owned {
		return reconcile.Result{}, nil
	}
	defer leave()

	// A conflict of a tick write cancels this context, so the tick sends no
	// further write of any kind. See fenceTick.
	ctx, cancelTick := context.WithCancelCause(ctx)
	defer cancelTick(nil)
	ctx = context.WithValue(ctx, tickFenceKey{}, cancelTick)

	// The tick writes status from the read below. An approve that wrote in
	// between would be lost, so the approve methods take the same lock.
	lockKey := req.Namespace + "/" + req.Name
	if err := r.controllerLocks.Lock(ctx, lockKey); err != nil {
		return reconcile.Result{}, err
	}
	defer r.controllerLocks.Unlock(lockKey)

	// Fetch the controller CRD.
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, req.Name, req.Namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The deletion branch forgets the mite too. This call covers a
			// controller whose finalizer was removed without that branch.
			r.forgetMite(req.Namespace, req.Name)
			return reconcile.Result{}, nil
		}
		r.Logger.Error("get controller failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		return reconcile.Result{}, err
	}

	// Before each step that can fail or wait, so a turn-off reaches the cell.
	r.offerAgentTasksState(cr)

	// One-shot force-reprovision: consume the annotation up front so no
	// early-return path in the phase machine can leave it armed (an armed
	// annotation re-forces pushes and checksum-gate bypasses every tick).
	// Clear-before-act: if the clear PATCH fails, requeue instead of acting —
	// the annotation survives and the rate-limited retry consumes it exactly
	// once. The in-memory copy on cr still carries the request through this
	// pass for the downstream readers, so do not delete it here. The same PATCH
	// records the request for the mite, so no later failure of this pass loses
	// the configuration write. No tick write
	// stores cr.Annotations. Only the phases that honor the request
	// (Provisioning's checksum-gate bypass, Connected's forced re-push and
	// StatefulSet write) consume it; in any other phase it stays armed so the
	// request fires when the controller reaches an honoring phase.
	honorsForceReprovision := cr.Status.Phase == v1alpha1.ControllerPhaseProvisioning ||
		cr.Status.Phase == v1alpha1.ControllerPhaseConnected
	if cr.Annotations[annotationForceReprovision] != "" && honorsForceReprovision {
		request := nextReprovisionRequest(cr.Annotations[annotationReprovisionRequest], time.Now())
		if err := r.patchTickMeta(ctx, cr, map[string]any{"annotations": map[string]any{
			annotationForceReprovision:   nil,
			annotationReprovisionRequest: request,
		}}); err != nil {
			if res, fenced := r.tickFenced(ctx, cr); fenced {
				return res, nil
			}
			r.Logger.Warn("failed to consume force-reprovision annotation, requeueing",
				"namespace", req.Namespace, "name", req.Name, "error", err)
			return reconcile.Result{}, err
		}
		cr.Annotations[annotationReprovisionRequest] = request
	}

	// Run the phase state machine.
	beingDeleted := !cr.DeletionTimestamp.IsZero()
	err = r.reconcileController(ctx, cr)
	if res, fenced := r.tickFenced(ctx, cr); fenced {
		return res, nil
	}
	if err != nil {
		r.Logger.Error("reconcile failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		// Return the error so controller-runtime applies rate-limited
		// retries. Do not patch status on failed reconciles.
		return reconcile.Result{}, err
	}

	// A shard release cancels ctx when the tick runs past its wait. Another
	// replica can then own the controller, so the end writes must not land.
	if err := ctx.Err(); err != nil {
		return reconcile.Result{}, err
	}

	// Patch finalizers if modified. When a controller is being deleted,
	// we must always patch — reconcileController removes the varroa
	// finalizer, and if it was the last one, the slice is empty and
	// would be skipped by the len > 0 check. A missing finalizer patch
	// leaves the CR stuck in Terminating.
	if len(cr.Finalizers) > 0 || (beingDeleted && len(cr.Finalizers) == 0) {
		if err := r.patchTickMeta(ctx, cr, map[string]any{"finalizers": cr.Finalizers}); err != nil {
			if res, fenced := r.tickFenced(ctx, cr); fenced {
				return res, nil
			}
			r.Logger.Error("patch finalizers failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		}
	}

	// Stamped on every successful pass, not only Connected ones, so a healthy
	// Provisioning controller does not look frozen. Error paths persist their
	// diagnostics without this stamp: BroodVerbReconcile treats a fresh stamp
	// as proof the pass succeeded.
	now := metav1Now()
	cr.Status.LastReconciledAt = &now

	// Patch status on every successful reconcile. reconcileController mutates
	// many status fields (MiteStatus, Conditions, hashes, timestamps, pending
	// restart) in addition to Phase. The controller-runtime generation filter
	// already prevents re-reconcile loops from status-only updates.
	if err := r.writeTickStatus(ctx, cr); err != nil {
		if res, fenced := r.tickFenced(ctx, cr); fenced {
			return res, nil
		}
		r.Logger.Error("patch status failed", "namespace", req.Namespace, "name", req.Name, "error", err)
		return reconcile.Result{}, err
	}

	// Requeue based on phase (with backoff + jitter).
	requeueAfter := r.nextRequeueDuration(cr)
	return reconcile.Result{RequeueAfter: requeueAfter}, nil
}

// tickConflictRequeue is the requeue delay after a tick write conflicts.
const tickConflictRequeue = 1 * time.Second

// tickConflictReadTimeout limits the read of the current resourceVersion
// for the conflict log line.
const tickConflictReadTimeout = 1 * time.Second

// tickFenceKey is the context key of the cancel function of one tick.
type tickFenceKey struct{}

// tickConflictError is the cancel cause of a tick whose write conflicted.
type tickConflictError struct {
	write   string
	staleRV string
}

func (e *tickConflictError) Error() string {
	return "tick " + e.write + " write conflicts at resourceVersion " + e.staleRV
}

// fenceTick cancels the tick of ctx when err is a conflict of a tick write.
// Another writer changed the Controller since the tick read it. That writer
// can be a replica that now owns the shard. So the tick must send no further
// write of any kind, also no write that reads the Controller fresh, such as
// SetHibernated. A context that no tick created is left as it is.
func fenceTick(ctx context.Context, err error, write, staleRV string) {
	if !apierrors.IsConflict(err) {
		return
	}
	if cancel, ok := ctx.Value(tickFenceKey{}).(context.CancelCauseFunc); ok {
		cancel(&tickConflictError{write: write, staleRV: staleRV})
	}
}

// tickFenced reports whether a write of the tick conflicted. When it did,
// it logs one Info line and returns the requeue. The next tick reads the
// Controller again. A conflict is not a reconcile error, so the requeue does
// not grow the rate-limited backoff.
func (r *Reconciler) tickFenced(ctx context.Context, cr *v1alpha1.Controller) (reconcile.Result, bool) {
	var conflict *tickConflictError
	if !errors.As(context.Cause(ctx), &conflict) {
		return reconcile.Result{}, false
	}
	// The tick context is cancelled, so the read for the log line gets its
	// own short deadline. It must not hold the controller lock past the
	// drain wait of a shard release.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tickConflictReadTimeout)
	defer cancel()
	current := ""
	live, err := crdstore.Get[v1alpha1.Controller](readCtx, r.store, cr.Name, cr.Namespace)
	if err == nil {
		current = live.ResourceVersion
	}
	r.Logger.Info("tick write conflicts with a newer write, requeueing",
		"controller", cr.Namespace+"/"+cr.Name, "write", conflict.write,
		"staleResourceVersion", conflict.staleRV, "currentResourceVersion", current)
	return reconcile.Result{RequeueAfter: tickConflictRequeue}, true
}

// streamLostRequeue is the requeue base for a Running controller whose mite
// stream is lost.
const streamLostRequeue = 15 * time.Second

// nextRequeueDuration returns the duration before the next reconciliation,
// based on the controller's phase. Unlike the legacy nextSleepDuration, this
// never returns 0 — active phases get a minimum backoff with jitter.
//
// A Running controller that lost its mite stream requeues at
// streamLostRequeue. Its pod is unchanged, so each tick repeats the same
// reads; the value bounds how late the operator sees a reconnect.
func (r *Reconciler) nextRequeueDuration(cr *v1alpha1.Controller) time.Duration {
	const minBackoff = 1 * time.Second

	var base time.Duration
	switch cr.Status.Phase {
	case v1alpha1.ControllerPhaseFailed:
		base = 5 * time.Minute
	case v1alpha1.ControllerPhaseConnected:
		if cr.Status.FirstConnectedAt != nil {
			base = r.effectiveInterval(cr)
			if r.pluginWaits(cr, r.pluginNow()) {
				base = min(base, pluginWaitInterval)
			}
		} else {
			base = minBackoff
		}
	case v1alpha1.ControllerPhaseHibernated, v1alpha1.ControllerPhaseStopped:
		// An idle controller wakes on an annotation bump or a spec change,
		// never on this tick. The tick only refreshes the wake
		// EndpointSlice, so it runs at the regular interval.
		base = r.effectiveInterval(cr)
	case v1alpha1.ControllerPhaseRunning:
		base = minBackoff
		if isStreamLost(cr) {
			base = streamLostRequeue
		}
	default:
		// Pending, Provisioning: backoff instead of tight loop.
		base = minBackoff
	}

	// Add random jitter (±20%) to prevent thundering herd.
	jitterRange := time.Duration(int64(base) * 20 / 100)
	if jitterRange == 0 {
		jitterRange = 100 * time.Millisecond
	}
	jitter := time.Duration(rand.Int64N(int64(jitterRange)))
	return base + jitter
}

// Ensure Reconcile satisfies the controller-runtime interface.
var _ reconcile.Reconciler = (*Reconciler)(nil)

// annotationBumped returns true if the annotation value changed from one value
// to another non-empty value (or was set from empty to non-empty).
func annotationBumped(oldC, newC *v1alpha1.Controller, key string) bool {
	nv := newC.GetAnnotations()[key]
	return nv != "" && nv != oldC.GetAnnotations()[key]
}

// ---------------------------------------------------------------------------
// UpdateCenterReconciler registration
// ---------------------------------------------------------------------------

// ucTickerRunnable is a minimal manager.Runnable that periodically calls
// the UpdateCenterReconciler for the singleton UpdateCenter CR.
type ucTickerRunnable struct {
	rec      *UpdateCenterReconciler
	interval time.Duration
	logger   *slog.Logger
}

func (t *ucTickerRunnable) NeedLeaderElection() bool { return true }

func (t *ucTickerRunnable) Start(ctx context.Context) error {
	t.logger.Info("update-center reconciler started", "interval", t.interval)
	// Run immediately, then on tick.
	t.tick(ctx)
	timer := time.NewTimer(t.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			t.logger.Info("update-center reconciler stopped")
			return nil
		case <-timer.C:
			t.tick(ctx)
			timer.Reset(t.interval)
		}
	}
}

func (t *ucTickerRunnable) tick(ctx context.Context) {
	req := reconcile.Request{
		NamespacedName: types.NamespacedName{Name: updateCenterSingletonName},
	}
	if _, err := t.rec.Reconcile(ctx, req); err != nil {
		t.logger.Warn("update-center reconcile failed", "error", err)
	}
}

// SetupWithManager registers the UpdateCenterReconciler as a periodic
// ticker-based reconciler on the given manager. It mirrors the ticker
// pattern used by JenkinsVersionProfileReconciler.
func (r *UpdateCenterReconciler) SetupWithManager(mgr manager.Manager) error {
	return mgr.Add(&ucTickerRunnable{
		rec:      r,
		interval: 30 * time.Second,
		logger:   r.logger,
	})
}
