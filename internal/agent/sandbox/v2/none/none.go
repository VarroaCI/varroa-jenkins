// Package none holds the runtime that starts no sandbox. A deployment without
// a sandbox runtime uses it, so a sandbox start is refused with a clear error.
package none

import (
	"context"

	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

// Runtime is the runtime that starts no sandbox.
type Runtime struct{}

var _ v2.Runtime = Runtime{}

// New returns the runtime that starts no sandbox.
func New() Runtime { return Runtime{} }

// Name returns the runtime name.
func (Runtime) Name() string { return "none" }

// Status returns not ready with the reason SubstrateNotInstalled.
func (Runtime) Status(context.Context) (v2.Status, error) {
	return v2.Status{Reason: "SubstrateNotInstalled", Message: "no sandbox runtime is configured"}, nil
}

// Start validates the spec, then returns ErrUnsupported.
func (Runtime) Start(_ context.Context, spec v2.Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	return v2.ErrUnsupported
}

// Get returns PhaseGone, because no sandbox exists.
func (Runtime) Get(context.Context, string) (v2.State, error) {
	return v2.State{Phase: v2.PhaseGone}, nil
}

// Stop returns nil, because no sandbox exists.
func (Runtime) Stop(context.Context, string) error { return nil }

// BaseCommit returns not found, because no sandbox exists.
func (Runtime) BaseCommit(context.Context, string) (string, bool, error) { return "", false, nil }
