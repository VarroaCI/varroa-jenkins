package secretread

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestSortsTheErrors pins which errors leave a credential out and which ones
// stop the decision. No cause holds the name of the Secret.
func TestSortsTheErrors(t *testing.T) {
	const name = "payments-key"
	secrets := schema.GroupResource{Resource: "secrets"}
	for _, tc := range []struct {
		err    error
		answer bool
		cause  string
	}{
		{apierrors.NewNotFound(secrets, name), true, "NotFound"},
		{apierrors.NewForbidden(secrets, name, errors.New("no rule")), true, "Forbidden"},
		{apierrors.NewInvalid(schema.GroupKind{Kind: "Secret"}, name, nil), true, "Invalid"},
		{apierrors.NewUnauthorized(name), false, "Unauthorized"},
		{apierrors.NewServerTimeout(secrets, name, 1), false, "ServerTimeout"},
		{apierrors.NewTimeoutError(name, 1), false, "Timeout"},
		{apierrors.NewTooManyRequests(name, 1), false, "TooManyRequests"},
		{apierrors.NewInternalError(errors.New(name)), false, "InternalError"},
		{apierrors.NewServiceUnavailable(name), false, "ServiceUnavailable"},
		{apierrors.NewConflict(secrets, name, errors.New("changed")), false, "Conflict"},
		{&url.Error{Op: "Get", URL: "https://api/secrets/" + name, Err: errors.New("connection refused")}, false, "the API server gave no usable answer"},
		{&url.Error{Op: "Get", URL: "https://api/secrets/" + name, Err: context.DeadlineExceeded}, false, "Timeout"},
	} {
		err := fmt.Errorf("read: %w", tc.err)
		if got := IsAnswer(err); got != tc.answer {
			t.Errorf("IsAnswer(%v) = %v, want %v", err, got, tc.answer)
		}
		if got := Cause(err); got != tc.cause || strings.Contains(got, name) {
			t.Errorf("Cause(%v) = %q, want %q", err, got, tc.cause)
		}
	}
}
