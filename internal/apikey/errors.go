package apikey

import (
	"errors"
	"fmt"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// RotateError is returned when rotation partially completes (new key created
// but old key could not be deleted). The caller receives the new token and
// must separately revoke the old prefix.
type RotateError struct {
	NewToken string
	Err      error
}

func (e *RotateError) Error() string {
	return fmt.Sprintf("rotate partial: %v", e.Err)
}

func (e *RotateError) Unwrap() error {
	return e.Err
}

// ErrNoOwner reports that a key has no owner: the User object of the owner
// is missing, carries another UID, or is newer than a key that holds no UID.
// A check refuses such a key, and a create refuses to make one.
var ErrNoOwner = errors.New("the account has no User object")

// ErrUnavailable is returned when verification cannot proceed due to an
// infrastructure failure (e.g., Kubernetes API error). It is distinct from
// credential errors so callers can distinguish "try again later" from
// "definitively rejected".
var ErrUnavailable = auth.ErrUnavailable
