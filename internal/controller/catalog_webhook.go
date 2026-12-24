package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// CatalogWebhookSecrets is the Secret access of the catalog webhook.
type CatalogWebhookSecrets interface {
	ReadSecretMeta(ctx context.Context, name, namespace string) (labels map[string]string, data map[string][]byte, found bool, err error)
	CreateOwnedSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte, owner metav1.OwnerReference) error
	PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error
	DeleteSecret(ctx context.Context, name, namespace string) error
}

const (
	webhookReadyCondition      = "WebhookReady"
	webhookReasonReady         = "WebhookReady"
	webhookReasonConflict      = "SecretConflict"
	webhookReasonWriteFailed   = "SecretWriteFailed"
	webhookReasonDisabled      = "WebhookDisabled"
	catalogWebhookTokenBytes   = 16
	catalogWebhookSigningBytes = 32
)

// reconcileWebhook brings the webhook Secret and the condition WebhookReady in
// line with the switch. A failure sets the condition and never stops the sync.
func (r *CatalogReconciler) reconcileWebhook(ctx context.Context, src *v1alpha1.CatalogSource) {
	if r.webhookSecrets == nil {
		return
	}
	old := findTemplateCatalogCondition(src.Status.Conditions, webhookReadyCondition)
	enabled := v1alpha1.CatalogWebhookEnabled(src)
	if !enabled && (old == nil || old.Reason == webhookReasonDisabled) {
		return
	}
	name := v1alpha1.CatalogWebhookSecretName(src.Name)
	next := v1alpha1.TemplateCatalogCondition{Type: webhookReadyCondition, Status: metav1.ConditionFalse}
	var err error
	if enabled {
		next.Reason, err = r.ensureWebhookSecret(ctx, src, name)
	} else {
		next.Reason, err = webhookReasonDisabled, r.dropWebhookSecret(ctx, src, name)
	}
	switch {
	case err != nil:
		next.Reason, next.Message = webhookReasonWriteFailed, fmt.Sprintf("Secret %s: %v", name, err)
	case next.Reason == webhookReasonReady:
		next.Status, next.Message = metav1.ConditionTrue, fmt.Sprintf("Secret %s holds the token and the signing secret", name)
	case next.Reason == webhookReasonConflict:
		next.Message = fmt.Sprintf("Secret %s belongs to another owner", name)
	default:
		next.Message = "spec.webhook.enabled is false"
	}
	if old != nil && old.Status == next.Status && old.Reason == next.Reason && old.Message == next.Message {
		return
	}
	src.Status.Conditions = setTemplateCatalogCondition(src.Status.Conditions, next)
	if err := crdstore.PatchStatus[v1alpha1.CatalogSource](ctx, r.store, src.Name, src.Namespace, &src.Status); err != nil {
		r.logger.Warn("failed to patch the webhook condition", "source", src.Name, "namespace", src.Namespace, "error", err)
	}
}

// ensureWebhookSecret makes the Secret hold both keys and answers the reason of
// the condition.
func (r *CatalogReconciler) ensureWebhookSecret(ctx context.Context, src *v1alpha1.CatalogSource, name string) (string, error) {
	labels, data, found, err := r.webhookSecrets.ReadSecretMeta(ctx, name, src.Namespace)
	if err != nil {
		return "", err
	}
	if found && !ownsWebhookSecret(labels, src) {
		return webhookReasonConflict, nil
	}
	missing := map[string][]byte{}
	for key, size := range map[string]int{
		v1alpha1.CatalogWebhookTokenKey:  catalogWebhookTokenBytes,
		v1alpha1.CatalogWebhookSecretKey: catalogWebhookSigningBytes,
	} {
		if len(data[key]) > 0 {
			continue
		}
		v, err := newHexSecret(size)
		if err != nil {
			return "", err
		}
		missing[key] = v
	}
	switch {
	case !found:
		err = r.webhookSecrets.CreateOwnedSecretExclusive(ctx, name, src.Namespace,
			map[string]string{v1alpha1.CatalogWebhookUIDLabel: string(src.UID)}, missing, ownerRef(src))
	case len(missing) > 0:
		err = r.webhookSecrets.PatchSecretData(ctx, name, src.Namespace, missing)
	}
	return webhookReasonReady, err
}

// dropWebhookSecret deletes the Secret of src. It leaves a Secret of another
// owner alone.
func (r *CatalogReconciler) dropWebhookSecret(ctx context.Context, src *v1alpha1.CatalogSource, name string) error {
	labels, _, found, err := r.webhookSecrets.ReadSecretMeta(ctx, name, src.Namespace)
	if err != nil || !found || !ownsWebhookSecret(labels, src) {
		return err
	}
	return r.webhookSecrets.DeleteSecret(ctx, name, src.Namespace)
}

// ownsWebhookSecret reports whether a Secret with these labels belongs to src.
func ownsWebhookSecret(labels map[string]string, src *v1alpha1.CatalogSource) bool {
	return src.UID != "" && labels[v1alpha1.CatalogWebhookUIDLabel] == string(src.UID)
}

func findTemplateCatalogCondition(conditions []v1alpha1.TemplateCatalogCondition, typ string) *v1alpha1.TemplateCatalogCondition {
	for i := range conditions {
		if conditions[i].Type == typ {
			c := conditions[i]
			return &c
		}
	}
	return nil
}

// newHexSecret returns n random bytes as hex text.
func newHexSecret(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("read random bytes: %w", err)
	}
	return []byte(hex.EncodeToString(b)), nil
}
