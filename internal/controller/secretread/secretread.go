// Package secretread sorts the errors of a Secret read for the assembly of the
// desired state of a cell.
package secretread

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// IsAnswer reports whether err is an answer of the API server about the
// Secret: it does not exist, or the operator may not read it. The same read
// gives the same answer until a person changes the cluster, so a caller leaves
// the credential out. Each other error is a fault of the read and says nothing
// about the Secret: a caller stops its decision and keeps the present state.
//
// Unauthorized is a fault. It refuses the operator and not one namespace, and
// the API server also gives it while it cannot check a token.
func IsAnswer(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err)
}

// Cause names the class of err. It holds no text of err, because that text can
// hold the name of a Secret, for example in the URL of a transport error.
func Cause(err error) string {
	if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
		return string(reason)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return string(metav1.StatusReasonTimeout)
	}
	return "the API server gave no usable answer"
}
