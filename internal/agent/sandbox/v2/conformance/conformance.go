// Package conformance holds the checks that every sandbox runtime must pass.
// A runtime package runs Run from its own test.
package conformance

import (
	"context"
	"errors"
	"testing"

	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

// The run ids and the image of the checks. The image has a digest, because a
// runtime can refuse an image without one.
const (
	runID        = "conformance-run-1"
	unknownRunID = "conformance-run-unknown"
	image        = "registry.invalid/conformance@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	allowedHost  = "allowed.invalid"
	otherHost    = "other.invalid"
	baseCommit   = "0123456789abcdef0123456789abcdef01234567"
)

// Options tells Run how to look at the sandboxes of the runtime under test.
// Each function gets the runtime that the factory returned for the check.
type Options struct {
	// Unsupported marks a runtime that starts no sandbox. Run then checks that
	// Start returns ErrUnsupported and skips the checks that need a sandbox.
	Unsupported bool
	// Sandboxes returns the number of sandboxes that exist. It is required
	// unless Unsupported is true.
	Sandboxes func(rt v2.Runtime) int
	// Allows reports whether the sandbox of a run id can reach a host and
	// port. It is required unless Unsupported is true.
	Allows func(rt v2.Runtime, runID, host string, port int) bool
}

// Run checks the contract of the runtime that factory returns. The factory is
// called once for each check, so each check starts from a fresh runtime.
func Run(t *testing.T, factory func() v2.Runtime, opts Options) {
	t.Helper()

	if !opts.Unsupported && (opts.Sandboxes == nil || opts.Allows == nil) {
		t.Fatal("Options.Sandboxes and Options.Allows are required for a runtime that starts sandboxes")
	}

	t.Run("name", func(t *testing.T) {
		if factory().Name() == "" {
			t.Fatal("runtime name is empty")
		}
	})
	t.Run("invalid spec starts nothing", func(t *testing.T) { checkInvalid(t, factory, opts) })
	t.Run("stop of an unknown run", func(t *testing.T) {
		if err := factory().Stop(context.Background(), unknownRunID); err != nil {
			t.Fatalf("Stop of an unknown run: %v", err)
		}
	})
	t.Run("get of an unknown run", func(t *testing.T) { wantPhase(t, factory(), unknownRunID, v2.PhaseGone) })
	t.Run("base commit of an unknown run", func(t *testing.T) { wantBaseCommit(t, factory(), unknownRunID, "", false) })

	if opts.Unsupported {
		t.Run("start is unsupported", func(t *testing.T) {
			rt := factory()
			if err := rt.Start(context.Background(), validSpec()); !errors.Is(err, v2.ErrUnsupported) {
				t.Fatalf("Start = %v, want ErrUnsupported", err)
			}
			wantPhase(t, rt, runID, v2.PhaseGone)
		})
		return
	}
	t.Run("start is idempotent", func(t *testing.T) { checkStart(t, factory(), opts) })
	t.Run("stop is idempotent", func(t *testing.T) { checkStop(t, factory(), opts) })
	t.Run("base commit is recorded", func(t *testing.T) { checkBaseCommit(t, factory()) })
	t.Run("egress is only the rules", func(t *testing.T) { checkEgress(t, factory(), opts) })
}

func validSpec() v2.Spec {
	return v2.Spec{
		RunID:   runID,
		Image:   image,
		Command: []string{"true"},
		Rules:   []v2.Rule{{Host: allowedHost, Port: 443, Scheme: "https"}},
		Limits:  v2.Limits{CPUMillis: 500, MemoryBytes: 256 << 20},
	}
}

func checkInvalid(t *testing.T, factory func() v2.Runtime, opts Options) {
	bad := map[string]func(*v2.Spec){
		"empty image":    func(s *v2.Spec) { s.Image = "   " },
		"credential env": func(s *v2.Spec) { s.Env = map[string]string{"TOKEN": "gh" + "p_" + "aaaaaaaaaaaaaaaaaaaaaaaa"} },
		"rule with no host": func(s *v2.Spec) {
			s.Rules = []v2.Rule{{Port: 443}}
		},
		"bare wildcard host": func(s *v2.Spec) { s.Rules = []v2.Rule{{Host: "*", Port: 443}} },
		"inner wildcard":     func(s *v2.Spec) { s.Rules = []v2.Rule{{Host: "a.*.invalid", Port: 443}} },
		"port out of range":  func(s *v2.Spec) { s.Rules = []v2.Rule{{Host: allowedHost, Port: 65536}} },
		"unknown scheme":     func(s *v2.Spec) { s.Rules = []v2.Rule{{Host: allowedHost, Scheme: "ftp"}} },
		"passthrough with an injection": func(s *v2.Spec) {
			s.Rules = []v2.Rule{{Host: allowedHost, Passthrough: true, Inject: &v2.Injection{Audience: "a", Header: "Authorization"}}}
		},
	}
	for name, change := range bad {
		spec := validSpec()
		change(&spec)
		rt := factory()
		if err := rt.Start(context.Background(), spec); !errors.Is(err, v2.ErrInvalidSpec) {
			t.Errorf("%s: Start = %v, want ErrInvalidSpec", name, err)
		}
		if opts.Unsupported {
			continue
		}
		if n := opts.Sandboxes(rt); n != 0 {
			t.Errorf("%s: %d sandboxes exist, want 0", name, n)
		}
	}
}

func checkStart(t *testing.T, rt v2.Runtime, opts Options) {
	for i := 1; i <= 2; i++ {
		if err := rt.Start(context.Background(), validSpec()); err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		if n := opts.Sandboxes(rt); n != 1 {
			t.Fatalf("after Start %d: %d sandboxes exist, want 1", i, n)
		}
	}
	wantPhase(t, rt, runID, v2.PhaseRunning)
}

func checkStop(t *testing.T, rt v2.Runtime, opts Options) {
	if err := rt.Start(context.Background(), validSpec()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i := 1; i <= 2; i++ {
		if err := rt.Stop(context.Background(), runID); err != nil {
			t.Fatalf("Stop %d: %v", i, err)
		}
		if n := opts.Sandboxes(rt); n != 0 {
			t.Fatalf("after Stop %d: %d sandboxes exist, want 0", i, n)
		}
		wantPhase(t, rt, runID, v2.PhaseGone)
	}
}

func checkBaseCommit(t *testing.T, rt v2.Runtime) {
	spec := validSpec()
	spec.Workspace = &v2.Workspace{Repository: "https://forge.invalid/a/b", BaseCommit: baseCommit}
	if err := rt.Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	wantBaseCommit(t, rt, runID, baseCommit, true)
	if err := rt.Stop(context.Background(), runID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	wantBaseCommit(t, rt, runID, "", false)
}

func checkEgress(t *testing.T, rt v2.Runtime, opts Options) {
	if err := rt.Start(context.Background(), validSpec()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !opts.Allows(rt, runID, allowedHost, 443) {
		t.Error("a destination of the rules is refused")
	}
	if opts.Allows(rt, runID, otherHost, 443) {
		t.Error("a host outside the rules is allowed")
	}
	if opts.Allows(rt, runID, allowedHost, 8443) {
		t.Error("a port outside the rules is allowed")
	}
}

func wantPhase(t *testing.T, rt v2.Runtime, id string, want v2.Phase) {
	t.Helper()
	st, err := rt.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if st.Phase != want {
		t.Fatalf("Get(%s) = %q, want %q", id, st.Phase, want)
	}
}

func wantBaseCommit(t *testing.T, rt v2.Runtime, id, want string, wantFound bool) {
	t.Helper()
	commit, found, err := rt.BaseCommit(context.Background(), id)
	if err != nil {
		t.Fatalf("BaseCommit(%s): %v", id, err)
	}
	if commit != want || found != wantFound {
		t.Fatalf("BaseCommit(%s) = %q, %v; want %q, %v", id, commit, found, want, wantFound)
	}
}
