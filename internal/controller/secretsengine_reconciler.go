package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// engineEgressPolicyName is the policy that opens the path from the operator to
// the secrets engine.
const engineEgressPolicyName = "varroa-secrets-engine-egress"

// CoreIdentity asks the recorder of the core cluster for the issuer, the
// audience, and the public keys. identity.Relay is the only one outside the tests.
type CoreIdentity interface {
	PublicKeys(ctx context.Context) (identity.Reply, error)
}

// EngineReconciler checks the secrets engine and writes the Ready condition of
// each SecretsEngine object. On the core cluster, it also keeps the identity keys
// and publishes their public part. On a member, it publishes the public part that
// the core cluster gives. It applies the egress policy of the operator
// pod. It runs on the leader, and one Tick runs at a time. A check sends no
// identity and reads no secret.
type EngineReconciler struct {
	Store   crdstore.Backend
	Network EngineNetworkStore
	// Open returns the provider of a spec. Its error names the wrong setting.
	Open      func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error)
	Egress    *EngineEgress
	Namespace string
	// PolicyEnabled mirrors VARROA_NETWORKPOLICY_ENABLED.
	PolicyEnabled bool
	// Keys keeps the identity keys. Nil on a member cluster, which makes no key.
	Keys *IdentityKeyReconciler
	// Core gives a member cluster the public keys. Nil on the core cluster.
	Core CoreIdentity
	// Issuer is the iss claim of each identity.
	Issuer string
	Now    func() time.Time
	Logger *slog.Logger

	// opened keeps one provider for each object until its spec changes.
	opened map[types.UID]openedEngine
}

type openedEngine struct {
	generation int64
	provider   secrets.Provider
	err        error
}

// Tick runs one pass.
func (r *EngineReconciler) Tick(ctx context.Context) error {
	engines, err := crdstore.List[v1alpha1.SecretsEngine](ctx, r.Store, "", "")
	if err != nil {
		return err
	}
	r.open(engines)

	var errs []error
	for _, obj := range engines {
		if meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.SecretsEngineCondReady) == nil {
			errs = append(errs, r.writeReady(ctx, obj, metav1.ConditionUnknown,
				v1alpha1.SecretsEngineReasonNotChecked, "The operator has not checked the engine.", nil))
		}
	}
	// The keys do not need the engine, so a slow check does not delay them.
	errs = append(errs, r.publishIdentity(ctx, engines))
	// The policy comes before the checks, because a check needs its rule.
	problems, err := r.applyPolicy(ctx, engines)
	errs = append(errs, err)
	for _, obj := range engines {
		status, reason, message := r.check(ctx, r.opened[obj.UID])
		if ctx.Err() != nil {
			// The operator stops. A check that it interrupts says nothing about
			// the engine.
			return ctx.Err()
		}
		if p := problems[obj.UID]; p != "" {
			message += " The network policy has no complete rule to the engine: " + p + "."
		}
		now := metav1.NewTime(r.Now())
		errs = append(errs, r.writeReady(ctx, obj, status, reason, message, &now))
	}
	return errors.Join(errs...)
}

// open makes a provider for each new or changed object, and drops the others.
func (r *EngineReconciler) open(engines []*v1alpha1.SecretsEngine) {
	opened := make(map[types.UID]openedEngine, len(engines))
	for _, obj := range engines {
		o, ok := r.opened[obj.UID]
		if !ok || o.generation != obj.Generation {
			o = openedEngine{generation: obj.Generation}
			o.provider, o.err = r.Open(obj.Spec)
		}
		opened[obj.UID] = o
	}
	r.opened = opened
}

// check asks the engine for its health and answers the Ready condition.
func (r *EngineReconciler) check(ctx context.Context, o openedEngine) (status metav1.ConditionStatus, reason, message string) {
	if o.err != nil {
		return metav1.ConditionFalse, v1alpha1.SecretsEngineReasonSpecInvalid,
			"The settings of the engine are not usable: " + o.err.Error() + "."
	}
	ctx, cancel := context.WithTimeout(ctx, secrets.DefaultLimits.EngineCall)
	defer cancel()
	err := o.provider.Check(ctx)
	if err == nil {
		return metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable,
			"The operator reaches the engine, and the engine is unlocked."
	}
	reason = v1alpha1.SecretsEngineReasonEngineUnreachable
	message = secrets.NewError(secrets.ReasonEngineUnreachable).Text()
	var failure *secrets.CheckError
	if errors.As(err, &failure) {
		message = failure.Err.Text() + " " + failure.Cause
		switch {
		case failure.TLS:
			reason = v1alpha1.SecretsEngineReasonTLSFailed
		case failure.Err.Reason == secrets.ReasonEngineLocked:
			reason = v1alpha1.SecretsEngineReasonEngineLocked
		}
	}
	return metav1.ConditionFalse, reason, message
}

// applyPolicy writes the egress policy of the operator pod. It answers, for each
// object, the part of the rules that is absent. When the operator cannot read a
// Service and has no earlier answer, the present policy stays.
func (r *EngineReconciler) applyPolicy(ctx context.Context, engines []*v1alpha1.SecretsEngine) (map[types.UID]string, error) {
	if !r.PolicyEnabled {
		return nil, DeleteEnginePolicy(ctx, r.Network, r.Namespace)
	}
	problems := map[types.UID]string{}
	var rules []networkingv1.NetworkPolicyEgressRule
	complete := true
	for _, obj := range engines {
		add, problem, known := r.Egress.Rules(ctx, obj.Spec)
		if !known {
			complete = false
			continue
		}
		rules = append(rules, add...)
		problems[obj.UID] = problem
	}
	switch {
	case !complete:
		return problems, nil
	case len(rules) == 0:
		return problems, DeleteEnginePolicy(ctx, r.Network, r.Namespace)
	}
	err := r.Network.ApplyNetworkPolicy(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      engineEgressPolicyName,
			Namespace: r.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "varroa-operator",
				"app.kubernetes.io/component":  "secrets-engine",
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{"app.kubernetes.io/component": "varroa-operator"},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	})
	if err != nil {
		return problems, fmt.Errorf("apply the network policy of the secrets engine: %w", err)
	}
	return problems, nil
}

// DeleteEnginePolicy removes the egress policy to the secrets engine. The
// operator calls it one time at its start when the feature is off.
func DeleteEnginePolicy(ctx context.Context, network EngineNetworkStore, namespace string) error {
	if err := network.DeleteNetworkPolicy(ctx, engineEgressPolicyName, namespace); err != nil {
		return fmt.Errorf("delete the network policy of the secrets engine: %w", err)
	}
	return nil
}

// writeReady writes the Ready condition. When the condition does not change, the
// write holds only the time of the check. A changed condition goes through a
// compare-and-swap, because another writer owns IdentityReady in the same list.
func (r *EngineReconciler) writeReady(ctx context.Context, obj *v1alpha1.SecretsEngine, status metav1.ConditionStatus, reason, message string, checked *metav1.Time) error {
	ready := metav1.Condition{
		Type: v1alpha1.SecretsEngineCondReady, Status: status, Reason: reason,
		Message: strings.TrimSpace(message), ObservedGeneration: obj.Generation,
		LastTransitionTime: metav1.NewTime(r.Now()),
	}
	last := meta.FindStatusCondition(obj.Status.Conditions, ready.Type)
	if checked != nil && last != nil && last.Status == ready.Status && last.Reason == ready.Reason &&
		last.Message == ready.Message && last.ObservedGeneration == ready.ObservedGeneration &&
		obj.Status.ObservedGeneration == obj.Generation {
		return ignoreNotFound(crdstore.PatchStatus[v1alpha1.SecretsEngine](ctx, r.Store, obj.Name, "",
			v1alpha1.SecretsEngineStatus{LastCheckTime: checked}))
	}
	if r.Logger != nil && (last == nil || last.Reason != reason) {
		r.Logger.Info("secrets engine", "name", obj.Name, "ready", string(status), "reason", reason)
	}
	_, err := crdstore.MutateStatus(ctx, r.Store, obj.Name, "", func(live *v1alpha1.SecretsEngine) (bool, error) {
		if live.UID != obj.UID {
			return false, nil
		}
		meta.SetStatusCondition(&live.Status.Conditions, ready)
		if checked != nil {
			live.Status.LastCheckTime = checked
			live.Status.ObservedGeneration = obj.Generation
		}
		return true, nil
	})
	return ignoreNotFound(err)
}

// publishIdentity keeps the identity keys, and writes the issuer, the public keys,
// and the IdentityReady condition to each object.
func (r *EngineReconciler) publishIdentity(ctx context.Context, engines []*v1alpha1.SecretsEngine) error {
	switch {
	case len(engines) == 0:
		return nil
	case r.Keys == nil && r.Core == nil:
		return nil
	case r.Keys == nil:
		return r.publishCore(ctx, engines)
	}
	ready := metav1.Condition{
		Type: v1alpha1.SecretsEngineCondIdentityReady, Status: metav1.ConditionTrue,
		Reason: v1alpha1.SecretsEngineReasonKeysPublished, Message: "The status holds the issuer and the public keys.",
	}
	issuer := r.Issuer
	if err := identity.ValidateIssuer(issuer); err != nil {
		issuer = ""
		ready.Status, ready.Reason = metav1.ConditionFalse, v1alpha1.SecretsEngineReasonIssuerInvalid
		ready.Message = "The value secretsEngine.identity.issuer is not usable: " + err.Error() + "."
	}
	public, err := r.Keys.Ensure(ctx, rotationRequest(engines))
	var file *identity.FileError
	switch {
	case errors.As(err, &file):
		ready.Status, ready.Reason = metav1.ConditionFalse, v1alpha1.SecretsEngineReasonKeySecretInvalid
		ready.Message = "The Secret " + identityKeySecretName + " is not usable: " + file.Error() + "."
	case err != nil:
		// A failed call says nothing about the keys, so the status stays.
		return fmt.Errorf("identity keys: %w", err)
	}
	keys := make([]v1alpha1.IdentityKey, 0, len(public))
	for _, k := range public {
		since := metav1.NewTime(k.Since)
		keys = append(keys, v1alpha1.IdentityKey{KID: k.KID, State: k.State, PublicKeyPEM: k.PEM, Since: &since})
	}
	var errs []error
	for _, obj := range engines {
		errs = append(errs, r.writeIdentity(ctx, obj, issuer, keys, ready))
	}
	return errors.Join(errs...)
}

// publishCore writes the issuer and the public keys of the core cluster to each
// object of a member. With no answer, the last keys stay in the status. An object
// with another audience gets a warning, because the core signs for its own.
func (r *EngineReconciler) publishCore(ctx context.Context, engines []*v1alpha1.SecretsEngine) error {
	reply, err := r.Core.PublicKeys(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	keys := make([]v1alpha1.IdentityKey, 0, len(reply.Keys))
	for _, k := range reply.Keys {
		since := metav1.NewTime(k.Since)
		keys = append(keys, v1alpha1.IdentityKey{KID: k.KID, State: k.State, PublicKeyPEM: k.PEM, Since: &since})
	}
	var errs []error
	for _, obj := range engines {
		ready := metav1.Condition{
			Type: v1alpha1.SecretsEngineCondIdentityReady, Status: metav1.ConditionTrue,
			Reason: v1alpha1.SecretsEngineReasonKeysPublished, Message: "The status holds the issuer and the public keys of the core cluster.",
		}
		issuer := reply.Issuer
		switch {
		case err != nil:
			ready.Status, ready.Reason = metav1.ConditionFalse, v1alpha1.SecretsEngineReasonCoreUnavailable
			ready.Message = "The core cluster gives no identity key. Make sure that secretsEngine.enabled is true on the core cluster, and that its recorder runs."
			if obj.Status.Identity != nil {
				issuer = obj.Status.Identity.Issuer
			}
		case obj.Spec.Audience != reply.Audience:
			ready.Message += fmt.Sprintf(" Warning: the audience of this object is %q, but the core cluster signs for %q.", obj.Spec.Audience, reply.Audience)
		}
		errs = append(errs, r.writeIdentity(ctx, obj, issuer, keys, ready))
	}
	return errors.Join(errs...)
}

// rotationRequest returns the rotation annotation of the oldest object. All
// objects share one key set, so the values of two objects must not take turns.
func rotationRequest(engines []*v1alpha1.SecretsEngine) string {
	oldest := slices.MinFunc(engines, func(a, b *v1alpha1.SecretsEngine) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), strings.Compare(a.Name, b.Name))
	})
	return oldest.Annotations[v1alpha1.AnnotationRotateIdentityKey]
}

// writeIdentity writes the identity block and the IdentityReady condition when
// one of them changes. With no usable key, the published keys stay, because the
// signer continues with its last good key.
func (r *EngineReconciler) writeIdentity(ctx context.Context, obj *v1alpha1.SecretsEngine, issuer string, keys []v1alpha1.IdentityKey, ready metav1.Condition) error {
	ready.ObservedGeneration = obj.Generation
	ready.LastTransitionTime = metav1.NewTime(r.Now())
	mutate := func(live *v1alpha1.SecretsEngine) (bool, error) {
		if live.UID != obj.UID {
			return false, nil
		}
		want := &v1alpha1.SecretsEngineIdentity{Issuer: issuer, Keys: keys}
		if len(keys) == 0 && live.Status.Identity != nil {
			want.Keys = live.Status.Identity.Keys
		}
		changed := meta.SetStatusCondition(&live.Status.Conditions, ready)
		if !equality.Semantic.DeepEqual(live.Status.Identity, want) {
			live.Status.Identity, changed = want, true
		}
		return changed, nil
	}
	// The copy of this pass answers most passes with no read and no write.
	if changed, _ := mutate(obj.DeepCopy()); !changed {
		return nil
	}
	changed, err := crdstore.MutateStatus(ctx, r.Store, obj.Name, "", mutate)
	if changed && r.Logger != nil {
		kid := ""
		if len(keys) > 0 {
			kid = keys[0].KID
		}
		r.Logger.Info("identity keys", "name", obj.Name, "identityReady", string(ready.Status), "reason", ready.Reason, "current", kid)
	}
	return ignoreNotFound(err)
}

// ignoreNotFound drops the error of an object that a person deleted during the
// pass.
func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
