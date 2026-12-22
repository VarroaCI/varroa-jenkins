package none

import (
	"context"
	"errors"
	"testing"

	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2/conformance"
)

// TestNoneConformance runs the shared contract checks against the none runtime.
func TestNoneConformance(t *testing.T) {
	t.Parallel()
	conformance.Run(t, func() v2.Runtime { return New() }, conformance.Options{Unsupported: true})
}

// TestStatusIsNotReady checks the readiness answer of the none runtime.
func TestStatusIsNotReady(t *testing.T) {
	t.Parallel()

	st, err := New().Status(context.Background())
	if err != nil || st.Ready || st.Reason != "SubstrateNotInstalled" {
		t.Fatalf("Status = (%+v, %v), want not ready with SubstrateNotInstalled", st, err)
	}
}

// TestStartReturnsUnsupported checks that a valid spec gets ErrUnsupported and
// that an invalid spec is refused before that.
func TestStartReturnsUnsupported(t *testing.T) {
	t.Parallel()

	if err := New().Start(context.Background(), v2.Spec{RunID: "run-1", Image: "x"}); !errors.Is(err, v2.ErrUnsupported) {
		t.Fatalf("Start = %v, want ErrUnsupported", err)
	}
	if err := New().Start(context.Background(), v2.Spec{}); !errors.Is(err, v2.ErrInvalidSpec) {
		t.Fatalf("empty image Start = %v, want ErrInvalidSpec", err)
	}
}
