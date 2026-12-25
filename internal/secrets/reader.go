package secrets

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// retryDelay is the wait before the one repeat of a failed connection.
const retryDelay = 250 * time.Millisecond

// Limits are the times of one read.
type Limits struct {
	// Identity is the time for the signed identity.
	Identity time.Duration
	// EngineCall is the time for one call to the engine.
	EngineCall time.Duration
	// Engine is the time for all calls to the engine.
	Engine time.Duration
	// Read is the time for the whole read.
	Read time.Duration
}

// DefaultLimits are the times of each reader but the one of an agent task.
var DefaultLimits = Limits{
	Identity:   4 * time.Second,
	EngineCall: 3 * time.Second,
	Engine:     8 * time.Second,
	Read:       15 * time.Second,
}

type reader struct {
	engines map[string]Provider
	tokens  TokenSource
	limits  Limits
}

// NewReader returns a Reader with DefaultLimits. engines maps the name of an
// engine to its provider. A change of the engine settings needs a new Reader,
// so a read keeps the settings that it started with.
func NewReader(engines map[string]Provider, tokens TokenSource) Reader {
	return NewReaderWithLimits(engines, tokens, DefaultLimits)
}

// NewReaderWithLimits is NewReader with other times.
func NewReaderWithLimits(engines map[string]Provider, tokens TokenSource, limits Limits) Reader {
	return &reader{engines: maps.Clone(engines), tokens: tokens, limits: limits}
}

// target is one path of a read, with the fields of each Ref that names it.
type target struct {
	role, path string
	fields     []string
	// uses counts the references to each field.
	uses map[string]int
}

type targetKey struct{ role, path string }

func (r *reader) Read(ctx context.Context, by Subject, refs []Ref) ([]Secret, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	provider, targets, err := r.plan(refs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.limits.Read)
	defer cancel()

	token, err := r.token(ctx, by, refs[0].Engine)
	if err != nil {
		return nil, asError(err, ReasonIdentityUnavailable)
	}
	found, err := r.readTargets(ctx, provider, token, targets)
	if err != nil {
		return nil, asError(err, ReasonEngineUnreachable)
	}
	return split(refs, found), nil
}

// plan tests each reference with no network call. Two references to one path
// become one target, so all their fields come from one version of the secret.
func (r *reader) plan(refs []Ref) (Provider, []*target, error) {
	engine := refs[0].Engine
	provider, ok := r.engines[engine]
	if !ok {
		return nil, nil, NewError(ReasonInvalidReference)
	}
	if !namesFit(refs) {
		return nil, nil, NewError(ReasonInvalidReference)
	}
	var targets []*target
	byKey := map[targetKey]*target{}
	for _, ref := range refs {
		// One identity is for one engine, so a read cannot name two.
		if ref.Engine != engine || len(ref.Fields) == 0 || slices.Contains(ref.Fields, "") {
			return nil, nil, NewError(ReasonInvalidReference)
		}
		if err := provider.Validate(ref.Role, ref.Path); err != nil {
			return nil, nil, asError(err, ReasonInvalidReference)
		}
		key := targetKey{ref.Role, ref.Path}
		t := byKey[key]
		if t == nil {
			t = &target{role: ref.Role, path: ref.Path, uses: map[string]int{}}
			byKey[key] = t
			targets = append(targets, t)
		}
		for _, f := range ref.Fields {
			if t.uses[f] == 0 {
				t.fields = append(t.fields, f)
			}
			t.uses[f]++
		}
	}
	if len(targets) > MaxReadPaths {
		return nil, nil, NewError(ReasonInvalidReference)
	}
	return provider, targets, nil
}

// namesFit tests the number of the fields and the size of the names before any
// work, because the consumer copies the value and the names for each reference.
func namesFit(refs []Ref) bool {
	fields, names := 0, 0
	for _, ref := range refs {
		fields += len(ref.Fields)
		if fields > MaxReadFields {
			return false
		}
		for _, f := range ref.Fields {
			names += len(ref.Path) + len(f)
		}
		if names > MaxReadNames {
			return false
		}
	}
	return true
}

func (r *reader) token(ctx context.Context, by Subject, engine string) (Token, error) {
	ctx, cancel := context.WithTimeout(ctx, r.limits.Identity)
	defer cancel()
	token, err := retryOnce(ctx, func() (Token, error) { return r.tokens.Token(ctx, by, engine) })
	if errors.Is(err, identity.ErrRefused) {
		return Token{}, NewError(ReasonIdentityRefused)
	}
	return token, err
}

func (r *reader) readTargets(ctx context.Context, provider Provider, token Token, targets []*target) (map[targetKey]Secret, error) {
	ctx, cancel := context.WithTimeout(ctx, r.limits.Engine)
	defer cancel()

	sessions := map[string]Session{}
	// A close has its own limit of time, and nobody waits for it.
	defer func() {
		for _, s := range sessions {
			go s.Close()
		}
	}()
	for _, t := range targets {
		if sessions[t.role] != nil {
			continue
		}
		s, err := engineCall(ctx, r.limits.EngineCall, func(ctx context.Context) (Session, error) {
			return provider.Login(ctx, token, t.role)
		})
		if err != nil {
			return nil, err
		}
		sessions[t.role] = s
	}
	found := make(map[targetKey]Secret, len(targets))
	total := 0
	for _, t := range targets {
		secret, err := engineCall(ctx, r.limits.EngineCall, func(ctx context.Context) (Secret, error) {
			return sessions[t.role].Read(ctx, t.path, t.fields)
		})
		if err != nil {
			return nil, err
		}
		for _, f := range t.fields {
			v, ok := secret.Fields[f]
			if !ok {
				missing := NewError(ReasonFieldMissing)
				missing.Field = f
				return nil, missing
			}
			total += v.Len() * t.uses[f]
			if v.Len() > MaxFieldBytes || total > MaxAnswerBytes {
				return nil, NewError(ReasonTooLarge)
			}
		}
		found[targetKey{t.role, t.path}] = secret
	}
	return found, nil
}

// engineCall gives each try its own time inside the time of all calls.
func engineCall[T any](ctx context.Context, limit time.Duration, call func(context.Context) (T, error)) (T, error) {
	return retryOnce(ctx, func() (T, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return call(ctx)
	})
}

// retryOnce repeats a call one time when its connection failed before an answer.
func retryOnce[T any](ctx context.Context, call func() (T, error)) (T, error) {
	out, err := call()
	if err == nil || !errors.Is(err, ErrNoAnswer) {
		return out, err
	}
	select {
	case <-ctx.Done():
		return out, err
	case <-time.After(retryDelay):
	}
	return call()
}

// split gives each reference only the fields that it names.
func split(refs []Ref, found map[targetKey]Secret) []Secret {
	out := make([]Secret, len(refs))
	for i, ref := range refs {
		fields := make(map[string]Value, len(ref.Fields))
		for _, f := range ref.Fields {
			fields[f] = found[targetKey{ref.Role, ref.Path}].Fields[f]
		}
		out[i] = Secret{Fields: fields}
	}
	return out
}

// asError returns the *Error of err alone. The text of another error does not
// reach a consumer.
func asError(err error, fallback Reason) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return NewError(fallback)
}
