// Package v2 holds the sandbox contract of the agent runtime. A runtime runs
// one image for one run id, with egress only to the rules of the spec. The
// contract names a token audience and never carries a credential value. A
// change that breaks a runtime outside this repository goes into a new
// version beside this one, so this package never changes its exported shape.
package v2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Runtime starts and stops sandboxes. One run id names at most one sandbox.
type Runtime interface {
	// Name returns the name of the runtime.
	Name() string
	// Status reports whether the runtime can start a sandbox now.
	Status(ctx context.Context) (Status, error)
	// Start starts the sandbox of spec.RunID. A second call with the same spec
	// returns nil and makes no second sandbox. A failed call can leave a part
	// of the sandbox: call Start again with the identical spec to complete it,
	// or Stop to remove it. When the existing part comes from another spec,
	// Start returns ErrSpecMismatch and starts nothing. A sandbox that crashed
	// at its start returns a CrashError, and no later call can start it. A spec
	// that the runtime refuses returns ErrInvalidSpec, also on each later call.
	// The runtime keeps no record of a stopped run, so the caller must not start
	// a run id again after Stop.
	Start(ctx context.Context, spec Spec) error
	// Get returns the state of the sandbox of a run id.
	Get(ctx context.Context, runID string) (State, error)
	// Stop removes the sandbox of a run id. A run id with no sandbox returns
	// nil.
	Stop(ctx context.Context, runID string) error
	// BaseCommit returns the base commit that Start recorded for a run id. It is
	// empty for a run with no workspace. found is false only when no record
	// exists. An error says nothing about the record.
	BaseCommit(ctx context.Context, runID string) (commit string, found bool, err error)
}

// Status is the readiness of a runtime.
type Status struct {
	Ready bool
	// Reason is one CamelCase word. It is empty when Ready is true.
	Reason string
	// Message is the detail for a person.
	Message string
}

// Phase is the phase of one sandbox.
type Phase string

// The phases of a sandbox.
const (
	PhaseRunning Phase = "Running"
	PhaseGone    Phase = "Gone"
	PhaseCrashed Phase = "Crashed"
)

// State is the state of one sandbox. An exit of the command does not change
// the phase, because the command reports its own exit.
type State struct {
	Phase Phase
	// Message holds the cause of PhaseCrashed.
	Message string
}

// Spec describes the sandbox of one run.
type Spec struct {
	// RunID names the sandbox. It is a lower-case DNS label.
	RunID string
	// Image is the container image, pinned by digest.
	Image string
	// Command is the command and its arguments.
	Command []string
	// Env holds plain values. Validate refuses a value that looks like a
	// credential.
	Env map[string]string
	// Workspace names the repository of the run. Nil means no repository.
	Workspace *Workspace
	// Rules lists the only destinations that the sandbox can reach. An empty
	// list means no egress.
	Rules []Rule
	// Limits bounds the CPU and the memory.
	Limits Limits
	// Deadline is the end of the run. The runtime tells it to the sandbox and
	// does not enforce it.
	Deadline time.Time
}

// Workspace names a repository and the commit that the run starts from.
type Workspace struct {
	Repository string
	BaseCommit string
}

// Limits bounds one sandbox.
type Limits struct {
	CPUMillis   int64
	MemoryBytes int64
}

// Rule names one egress destination.
type Rule struct {
	// Host is a lower-case DNS name. A first label "*" matches one label. The
	// name "*" alone matches every host, so Validate refuses it.
	Host string
	// Port is the destination port, from 1 to 65535. Zero means 80 for the
	// scheme http with no passthrough, and 443 for each other rule.
	Port int
	// Scheme is "https" or "http". Empty means "https".
	Scheme string
	// Passthrough forwards TLS with no decryption, so it excludes Inject.
	Passthrough bool
	// Inject replaces one request header with a token. Nil means no change.
	Inject *Injection
}

// Injection names the token that replaces a request header. It names an
// audience and never holds a credential value.
type Injection struct {
	Audience string
	Header   string
	Prefix   string
}

// ErrUnsupported is returned by a runtime that does not start sandboxes.
var ErrUnsupported = errors.New("sandbox: runtime does not start sandboxes")

// ErrNoWorker is returned by Start when no worker of the pool can take the
// sandbox now.
var ErrNoWorker = errors.New("sandbox: no worker can take the sandbox now")

// ErrWorkerTooSmall is returned by Start when the limits of the spec are larger
// than each worker of the pool, also an empty one. It wraps ErrNoWorker.
var ErrWorkerTooSmall = fmt.Errorf("%w: the limits are larger than each worker", ErrNoWorker)

// ErrSpecMismatch is returned by Start when a part of the sandbox of the run id
// exists and comes from another spec.
var ErrSpecMismatch = errors.New("sandbox: the sandbox of this run id has another spec")

// CrashError is returned by Start when the sandbox crashed. It is final for the
// run id. Message is the raw text of the runtime, so clean it before a person
// reads it.
type CrashError struct{ Message string }

func (e *CrashError) Error() string { return "sandbox: the sandbox crashed: " + e.Message }

// ErrInvalidSpec is the parent of every Validate refusal. Start also returns it
// for a spec that the runtime refuses.
var ErrInvalidSpec = errors.New("sandbox: invalid spec")

// ErrEmptyImage refuses a spec with no image.
var ErrEmptyImage = fmt.Errorf("%w: image is empty", ErrInvalidSpec)

// ErrCredentialEnv refuses a plain env value that looks like a credential.
var ErrCredentialEnv = fmt.Errorf("%w: env value looks like a credential", ErrInvalidSpec)

// ErrRuleTarget refuses an egress rule with no host.
var ErrRuleTarget = fmt.Errorf("%w: egress rule names no host", ErrInvalidSpec)

// Validate refuses a spec that the contract never allows. It checks the
// image, every env value, and every egress rule. An error names the env entry
// and never holds its value. The credential check reads only the env values: it
// does not read Command or Injection.Prefix, so the caller must put no
// credential there.
func (s Spec) Validate() error {
	if trimmedEmpty(s.Image) {
		return ErrEmptyImage
	}
	for name, v := range s.Env {
		if LooksLikeCredential(v) {
			return fmt.Errorf("%w: entry %q", ErrCredentialEnv, name)
		}
	}
	for _, r := range s.Rules {
		if err := r.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (r Rule) validate() error {
	if trimmedEmpty(r.Host) {
		return ErrRuleTarget
	}
	if name := strings.TrimPrefix(r.Host, "*."); name == "" || strings.Contains(name, "*") {
		return fmt.Errorf("%w: host %q has a wildcard that is not one first label", ErrInvalidSpec, r.Host)
	}
	if r.Port < 0 || r.Port > 65535 {
		return fmt.Errorf("%w: port %d of host %q is out of range", ErrInvalidSpec, r.Port, r.Host)
	}
	if r.Scheme != "" && r.Scheme != "http" && r.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q of host %q is not http or https", ErrInvalidSpec, r.Scheme, r.Host)
	}
	if r.Passthrough && r.Inject != nil {
		return fmt.Errorf("%w: passthrough rule for host %q has an injection", ErrInvalidSpec, r.Host)
	}
	return nil
}

func trimmedEmpty(s string) bool {
	for _, r := range s {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}

// credentialPrefixes lists the prefixes of token shapes that a plain env
// value must not carry.
var credentialPrefixes = []string{
	"ghp_", "gho_", "ghs_", "github_pat_", "glpat-", "sk-", "xoxb-", "xoxp-",
	"-----BEGIN ", "Bearer ",
}

// LooksLikeCredential reports whether a value has the shape of a token. The
// check is a shape test. It does not prove that a value is a secret.
func LooksLikeCredential(value string) bool {
	for _, p := range credentialPrefixes {
		if len(value) >= len(p) && value[:len(p)] == p {
			return true
		}
	}
	if len(value) >= 20 && value[:4] == "AKIA" && allUpperAlnum(value[4:20]) {
		return true
	}
	if len(value) >= 3 && value[:3] == "eyJ" && countDots(value) == 2 {
		return true
	}
	return false
}

func allUpperAlnum(s string) bool {
	for _, r := range s {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func countDots(s string) int {
	n := 0
	for _, r := range s {
		if r == '.' {
			n++
		}
	}
	return n
}
