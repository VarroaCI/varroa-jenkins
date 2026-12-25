package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// engineEgressPolicyName is the policy that opens the path from the operator to
// the secrets engine.
const engineEgressPolicyName = "varroa-secrets-engine-egress"

// EngineReconciler checks the secrets engine and writes the Ready condition of
// each SecretsEngine object. It also applies the egress policy of the operator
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
	Now           func() time.Time
	Logger        *slog.Logger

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

// ignoreNotFound drops the error of an object that a person deleted during the
// pass.
func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
