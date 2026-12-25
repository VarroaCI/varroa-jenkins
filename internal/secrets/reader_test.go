package secrets

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// fakeProvider notes each call in order. A nil function gives a good answer.
type fakeProvider struct {
	mu       sync.Mutex
	calls    []string
	validate func(role, path string) error
	login    func(ctx context.Context, role string) error
	read     func(ctx context.Context, path string, fields []string) (Secret, error)
}

func (p *fakeProvider) note(call string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
}

func (p *fakeProvider) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func (p *fakeProvider) Check(context.Context) error { return nil }

func (p *fakeProvider) Validate(role, path string) error {
	if p.validate != nil {
		return p.validate(role, path)
	}
	return nil
}

func (p *fakeProvider) Login(ctx context.Context, _ Token, role string) (Session, error) {
	p.note("login " + role)
	if p.login != nil {
		if err := p.login(ctx, role); err != nil {
			return nil, err
		}
	}
	return &fakeSession{p, role}, nil
}

type fakeSession struct {
	p    *fakeProvider
	role string
}

func (s *fakeSession) Read(ctx context.Context, path string, fields []string) (Secret, error) {
	s.p.note("read " + path)
	if s.p.read != nil {
		return s.p.read(ctx, path, fields)
	}
	out := Secret{Fields: map[string]Value{}}
	for _, f := range fields {
		out.Fields[f] = NewValue([]byte(path + "/" + f))
	}
	return out, nil
}

func (s *fakeSession) Close() { s.p.note("close " + s.role) }

type tokenFunc func(ctx context.Context) (Token, error)

func (f tokenFunc) Token(ctx context.Context, _ Subject, _ string) (Token, error) { return f(ctx) }

func goodToken(context.Context) (Token, error) {
	return identity.NewToken("signed", time.Time{}), nil
}

func newTestReader(p Provider) Reader {
	return NewReader(map[string]Provider{"main": p}, tokenFunc(goodToken))
}

func subject(tenant string) Subject {
	return Subject{Purpose: identity.PurposeProject, Tenant: tenant, Job: "deploy"}
}

func testRef(role, path string, fields ...string) Ref {
	return Ref{Engine: "main", Role: role, Path: path, Fields: fields}
}

func wantReason(t *testing.T, err error, want Reason) {
	t.Helper()
	if got, _ := ReasonOf(err); got != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func TestOneLoginForEachRole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeProvider{}
		tokens := 0
		r := NewReader(map[string]Provider{"main": p}, tokenFunc(func(ctx context.Context) (Token, error) {
			tokens++
			return goodToken(ctx)
		}))
		out, err := r.Read(t.Context(), subject("payments"), []Ref{testRef("r1", "a", "f"), testRef("r1", "b", "f")})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got, want := p.seen(), []string{"login r1", "read a", "read b", "close r1"}; !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
		if string(out[0].Fields["f"].Reveal()) != "a/f" || string(out[1].Fields["f"].Reveal()) != "b/f" {
			t.Error("the answers are not in the order of the references")
		}
		if tokens != 1 {
			t.Errorf("one read uses %d identities", tokens)
		}

		// Two roles, and two references to one path.
		p.calls = nil
		out, err = r.Read(t.Context(), subject("payments"), []Ref{testRef("r1", "a", "f"), testRef("r2", "a", "f"), testRef("r1", "a", "g")})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		calls := p.seen()
		if got, want := calls[:4], []string{"login r1", "login r2", "read a", "read a"}; !reflect.DeepEqual(got, want) || len(calls) != 6 {
			t.Errorf("got %v", calls)
		}
		if len(out[0].Fields) != 1 || len(out[2].Fields) != 1 || string(out[2].Fields["g"].Reveal()) != "a/g" {
			t.Error("a reference does not get only its own fields")
		}
	})
}

func TestOneRefusalGivesNoValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeProvider{}
		p.read = func(_ context.Context, path string, _ []string) (Secret, error) {
			if path == "b" {
				return Secret{}, NewError(ReasonReadRefused)
			}
			return Secret{Fields: map[string]Value{"f": NewValue([]byte("x"))}}, nil
		}
		out, err := newTestReader(p).Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f"), testRef("r", "b", "f")})
		wantReason(t, err, ReasonReadRefused)
		if out != nil {
			t.Errorf("the read gives %d secrets", len(out))
		}
		synctest.Wait()
		if calls := p.seen(); calls[len(calls)-1] != "close r" {
			t.Errorf("the session stays open: %v", calls)
		}
	})
}

func TestReferenceIsCheckedFirst(t *testing.T) {
	p := &fakeProvider{validate: func(_, path string) error {
		if path == "bad" {
			return NewError(ReasonInvalidReference)
		}
		return nil
	}}
	r := NewReader(map[string]Provider{"main": p, "second": p}, tokenFunc(func(context.Context) (Token, error) {
		t.Error("a bad reference gets an identity")
		return Token{}, nil
	}))
	many := make([]Ref, MaxReadPaths+1)
	for i := range many {
		many[i] = testRef("r", fmt.Sprintf("p%d", i), "f")
	}
	for name, refs := range map[string][]Ref{
		"unknown engine": {{Engine: "none", Role: "r", Path: "a", Fields: []string{"f"}}},
		"two engines":    {testRef("r", "a", "f"), {Engine: "second", Role: "r", Path: "a", Fields: []string{"f"}}},
		"bad path":       {testRef("r", "a", "f"), testRef("r", "bad", "f")},
		"no field":       {testRef("r", "a")},
		"33 paths":       many,
		"257 fields":     {testRef("r", "a", slices.Repeat([]string{"f"}, MaxReadFields+1)...)},
		"long names":     {testRef("r", strings.Repeat("p", MaxReadNames/2), "f", "f")},
	} {
		_, err := r.Read(t.Context(), subject("payments"), refs)
		if got, _ := ReasonOf(err); got != ReasonInvalidReference {
			t.Errorf("%s: %v", name, err)
		}
	}
	if calls := p.seen(); len(calls) != 0 {
		t.Errorf("a bad reference reaches the engine: %v", calls)
	}
	if out, err := r.Read(t.Context(), subject("payments"), nil); err != nil || len(out) != 0 {
		t.Errorf("a read of nothing: %v", err)
	}
	if _, err := newTestReader(p).Read(t.Context(), subject("payments"), many[:MaxReadPaths]); err != nil {
		t.Errorf("32 paths: %v", err)
	}
}

func TestAnswerLimit(t *testing.T) {
	size := MaxFieldBytes
	p := &fakeProvider{read: func(context.Context, string, []string) (Secret, error) {
		return Secret{Fields: map[string]Value{"f": NewValue(make([]byte, size))}}, nil
	}}
	refs := []Ref{testRef("r", "a", "f"), testRef("r", "b", "f"), testRef("r", "c", "f"), testRef("r", "d", "f")}
	if _, err := newTestReader(p).Read(t.Context(), subject("payments"), refs); err != nil {
		t.Errorf("256 KiB: %v", err)
	}
	_, err := newTestReader(p).Read(t.Context(), subject("payments"), append(refs, testRef("r", "e", "f")))
	wantReason(t, err, ReasonTooLarge)
	size++
	_, err = newTestReader(p).Read(t.Context(), subject("payments"), refs[:1])
	wantReason(t, err, ReasonTooLarge)
}

func TestSilentEngineEndsInTime(t *testing.T) {
	silent := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := newTestReader(&fakeProvider{login: func(ctx context.Context, _ string) error { return silent(ctx) }}).
			Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")})
		wantReason(t, err, ReasonEngineUnreachable)
		if got := time.Since(start); got != DefaultLimits.EngineCall {
			t.Errorf("a silent login ends after %s", got)
		}

		// Each path uses almost the whole time of a call.
		start = time.Now()
		slow := &fakeProvider{read: func(ctx context.Context, _ string, fields []string) (Secret, error) {
			select {
			case <-ctx.Done():
				return Secret{}, ctx.Err()
			case <-time.After(2900 * time.Millisecond):
				return Secret{Fields: map[string]Value{fields[0]: NewValue(nil)}}, nil
			}
		}}
		_, err = newTestReader(slow).Read(t.Context(), subject("payments"),
			[]Ref{testRef("r", "a", "f"), testRef("r", "b", "f"), testRef("r", "c", "f"), testRef("r", "d", "f")})
		wantReason(t, err, ReasonEngineUnreachable)
		if got := time.Since(start); got != 8*time.Second {
			t.Errorf("the calls to the engine end after %s", got)
		}

		start = time.Now()
		r := NewReader(map[string]Provider{"main": &fakeProvider{}}, tokenFunc(func(ctx context.Context) (Token, error) {
			return Token{}, silent(ctx)
		}))
		_, err = r.Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")})
		wantReason(t, err, ReasonIdentityUnavailable)
		if got := time.Since(start); got != 4*time.Second {
			t.Errorf("the identity ends after %s", got)
		}
	})
}

func TestRefusedIdentityHasItsReason(t *testing.T) {
	requests := 0
	r := NewReader(map[string]Provider{"main": &fakeProvider{}}, tokenFunc(func(context.Context) (Token, error) {
		requests++
		return Token{}, identity.ErrRefused
	}))
	_, err := r.Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")})
	wantReason(t, err, ReasonIdentityRefused)
	if requests != 1 {
		t.Errorf("%d requests, want 1", requests)
	}
}

func TestOneRetryOfAFailedConnection(t *testing.T) {
	failed := fmt.Errorf("%w (%w)", NewError(ReasonEngineUnreachable), ErrNoAnswer)
	synctest.Test(t, func(t *testing.T) {
		for _, c := range []struct {
			name   string
			errs   []error
			logins int
			want   Reason
		}{
			{"one failure", []error{failed, nil}, 2, ""},
			{"two failures", []error{failed, failed, nil}, 2, ReasonEngineUnreachable},
			{"an answer", []error{NewError(ReasonEngineUnreachable), nil}, 1, ReasonEngineUnreachable},
			{"a lock", []error{NewError(ReasonEngineLocked), nil}, 1, ReasonEngineLocked},
		} {
			logins := 0
			p := &fakeProvider{login: func(context.Context, string) error {
				logins++
				return c.errs[logins-1]
			}}
			start := time.Now()
			_, err := newTestReader(p).Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")})
			if got, _ := ReasonOf(err); got != c.want || logins != c.logins {
				t.Errorf("%s: %d logins, %v", c.name, logins, err)
			}
			if errors.Is(err, ErrNoAnswer) {
				t.Errorf("%s: the mark of the provider reaches the consumer", c.name)
			}
			if got, want := time.Since(start), time.Duration(c.logins-1)*retryDelay; got != want {
				t.Errorf("%s: the wait is %s", c.name, got)
			}
		}

		tokens := 0
		r := NewReader(map[string]Provider{"main": &fakeProvider{}}, tokenFunc(func(ctx context.Context) (Token, error) {
			if tokens++; tokens == 1 {
				return Token{}, ErrNoAnswer
			}
			return goodToken(ctx)
		}))
		if _, err := r.Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")}); err != nil || tokens != 2 {
			t.Errorf("the identity: %d requests, %v", tokens, err)
		}
	})
}

// TestRepeatedFieldsCount pins that a field counts for each reference to it, because
// the consumer copies it for each.
func TestRepeatedFieldsCount(t *testing.T) {
	p := &fakeProvider{read: func(context.Context, string, []string) (Secret, error) {
		return Secret{Fields: map[string]Value{"f": NewValue(make([]byte, MaxFieldBytes))}}, nil
	}}
	for name, refs := range map[string][]Ref{
		"in one reference":  {testRef("r", "a", "f", "f", "f", "f", "f")},
		"in two references": {testRef("r", "a", "f", "f", "f"), testRef("r", "a", "f", "f")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newTestReader(p).Read(t.Context(), subject("payments"), refs)
			wantReason(t, err, ReasonTooLarge)
		})
	}
	if _, err := newTestReader(p).Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f", "f"), testRef("r", "a", "f", "f")}); err != nil {
		t.Errorf("four references to 64 KiB: %v", err)
	}
}
