package conformance

import (
	"context"
	"testing"

	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

// fakeRuntime keeps the spec of each started run in a map.
type fakeRuntime struct{ runs map[string]v2.Spec }

func (*fakeRuntime) Name() string { return "fake" }

func (*fakeRuntime) Status(context.Context) (v2.Status, error) { return v2.Status{Ready: true}, nil }

func (f *fakeRuntime) Start(_ context.Context, spec v2.Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	f.runs[spec.RunID] = spec
	return nil
}

func (f *fakeRuntime) Get(_ context.Context, runID string) (v2.State, error) {
	if _, ok := f.runs[runID]; !ok {
		return v2.State{Phase: v2.PhaseGone}, nil
	}
	return v2.State{Phase: v2.PhaseRunning}, nil
}

func (f *fakeRuntime) Stop(_ context.Context, runID string) error {
	delete(f.runs, runID)
	return nil
}

func (f *fakeRuntime) BaseCommit(_ context.Context, runID string) (string, bool, error) {
	spec, ok := f.runs[runID]
	if !ok || spec.Workspace == nil {
		return "", ok, nil
	}
	return spec.Workspace.BaseCommit, true, nil
}

// TestRunAcceptsStartingRuntime runs the checks against a runtime that starts
// sandboxes and honours the contract.
func TestRunAcceptsStartingRuntime(t *testing.T) {
	t.Parallel()
	Run(t, func() v2.Runtime { return &fakeRuntime{runs: map[string]v2.Spec{}} }, Options{
		Sandboxes: func(rt v2.Runtime) int { return len(rt.(*fakeRuntime).runs) },
		Allows: func(rt v2.Runtime, runID, host string, port int) bool {
			for _, r := range rt.(*fakeRuntime).runs[runID].Rules {
				if r.Host == host && r.Port == port {
					return true
				}
			}
			return false
		},
	})
}
