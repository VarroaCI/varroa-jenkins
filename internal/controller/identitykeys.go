package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const (
	// identityKeySecretName is the Secret with the keys that sign the identities.
	// It stays when the feature turns off.
	identityKeySecretName = "varroa-identity-keys"
	// annotationHandledRotation holds the last value of the rotation annotation
	// that the operator handled. It is on the key Secret, so one write holds both
	// the new keys and the handled value.
	annotationHandledRotation = "varroa.dev/handled-identity-key-rotation"
	// minRotationInterval is the shortest time between two rotations. In this
	// time, each cached key set and each mounted key file changes.
	minRotationInterval = 10 * time.Minute
)

// IdentityKeyReconciler makes and rotates the keys of the identities. Only the
// leader of the core operator calls it. No answer and no error holds a private
// key.
type IdentityKeyReconciler struct {
	Client    kubernetes.Interface
	Namespace string
	Now       func() time.Time
}

// Ensure makes the key Secret when it does not exist, and returns the public
// keys. rotate is the value of the rotation annotation: a value that is not empty
// and that no pass handled starts one rotation. A rotation in the ten minutes
// after another one waits. A Secret that is not usable gives an
// *identity.FileError, and Ensure never changes it.
func (r *IdentityKeyReconciler) Ensure(ctx context.Context, rotate string) ([]identity.PublicKey, error) {
	secrets := r.Client.CoreV1().Secrets(r.Namespace)
	secret, err := secrets.Get(ctx, identityKeySecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return r.create(ctx, rotate)
	}
	if err != nil {
		return nil, fmt.Errorf("read the key Secret: %w", err)
	}
	keys, err := identity.PublicKeysOf(secret.Data)
	if err != nil {
		return nil, err
	}
	// Each file set has one rotated-at time, so each key gives it. New keys that
	// handled no value have no rotation before them, and need no wait.
	handled := secret.Annotations[annotationHandledRotation]
	wait := handled != "" && r.Now().Before(keys[0].Since.Add(minRotationInterval))
	if rotate == "" || rotate == handled || wait {
		return keys, nil
	}
	data, err := identity.RotateKeys(secret.Data, r.Now())
	if err != nil {
		return nil, err
	}
	// The write has the resource version of the read, so two passes never rotate
	// for one value.
	changed := secret.DeepCopy()
	changed.Data = data
	metav1.SetMetaDataAnnotation(&changed.ObjectMeta, annotationHandledRotation, rotate)
	if _, err := secrets.Update(ctx, changed, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("write the rotated keys: %w", err)
	}
	return identity.PublicKeysOf(data)
}

// create makes the keys. They are new, so the present value of the annotation
// needs no rotation.
func (r *IdentityKeyReconciler) create(ctx context.Context, rotate string) ([]identity.PublicKey, error) {
	data, err := identity.MintKeys(r.Now())
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      identityKeySecretName,
			Namespace: r.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "varroa-operator",
				"app.kubernetes.io/component":  "secrets-engine",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if rotate != "" {
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, annotationHandledRotation, rotate)
	}
	if _, err := r.Client.CoreV1().Secrets(r.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create the key Secret: %w", err)
	}
	return identity.PublicKeysOf(data)
}
