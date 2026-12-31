package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestReasonTexts(t *testing.T) {
	const login = "The engine refuses the role for this build. "
	for _, c := range []struct {
		reason Reason
		change func(*Error)
		retry  bool
		text   string
	}{
		{ReasonEngineLocked, nil, true, "The secrets engine is locked. An administrator must unlock it."},
		{ReasonEngineUnreachable, nil, true, "The secrets engine does not answer."},
		{ReasonIdentityUnavailable, nil, true, "Varroa cannot sign the identity of this build now."},
		{ReasonIdentityRefused, nil, false, "Varroa refuses the identity. This cell does not run the build."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "fork" }, false, login + "The rule on fork does not match."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "aud" }, false, login + "The rule on aud does not match."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "iss" }, false, login + "The rule on iss does not match."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "time" }, false, login + "The clocks of Varroa and the engine do not agree."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "signature" }, false, login + "The engine does not have the present key of Varroa."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "role" }, false, login + "The engine has no role with this name."},
		{ReasonLoginRefused, nil, false, login + "The audit log of the engine gives the cause."},
		{ReasonLoginRefused, func(e *Error) { e.Claim = "not_in_the_list" }, false, login + "The audit log of the engine gives the cause."},
		{ReasonReadRefused, nil, false, "The engine refuses the path for this role."},
		{ReasonNotFound, nil, false, "The engine holds no secret at this path."},
		{ReasonFieldMissing, nil, false, "The secret lacks a field of the reference."},
		{ReasonFieldMissing, func(e *Error) { e.Field = "password" }, false, "The secret has no field password."},
		{ReasonLeaseUnsupported, nil, false, "The secret has a lease. This version reads only stored values."},
		{ReasonTooLarge, nil, false, "The secret is larger than 64 KiB."},
		{ReasonInvalidReference, nil, false, "The engine or the path is not in the configuration."},
		{ReasonHostRefused, func(e *Error) { e.Field, e.Host = "git", "git.example.org" }, false, "The credential git is not for this host."},
		{ReasonHostRefused, func(e *Error) { e.Field = "git" }, false, "The credential git is not for this host. Use ssh:// for this remote."},
	} {
		e := NewError(c.reason)
		if c.change != nil {
			c.change(e)
		}
		if e.Text() != c.text || e.Retry != c.retry {
			t.Errorf("%s: got %q and retry %v", c.reason, e.Text(), e.Retry)
		}
		if got, ok := ReasonOf(fmt.Errorf("outer: %w", e)); !ok || got != c.reason {
			t.Errorf("%s: ReasonOf gives %q, %v", c.reason, got, ok)
		}
	}
	if len(reasonTable) != 12 {
		t.Errorf("the table has %d reasons", len(reasonTable))
	}
	if _, ok := ReasonOf(errors.New("other")); ok {
		t.Error("another error has a reason")
	}
}

func TestErrorHoldsNoValue(t *testing.T) {
	provider := &fakeProvider{read: func(_ context.Context, _ string, _ []string) (Secret, error) {
		// The second field is missing, and the first one has its value.
		return Secret{Fields: map[string]Value{"user": NewValue([]byte(hiddenText))}}, nil
	}}
	out, err := newTestReader(provider).Read(context.Background(), subject("payments"), []Ref{testRef("r", "p", "user", "password")})
	if out != nil {
		t.Errorf("the read gives %d secrets", len(out))
	}
	if reason, _ := ReasonOf(err); reason != ReasonFieldMissing {
		t.Fatalf("got %v", err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		assertHidden(t, "the error", fmt.Sprintf(verb, err))
	}
	if !strings.Contains(err.Error(), "password") {
		t.Errorf("the error does not name the field: %v", err)
	}

	// The text of another error, for example of a network library, is not used.
	provider.read = func(context.Context, string, []string) (Secret, error) { return Secret{}, errors.New(hiddenText) }
	_, err = newTestReader(provider).Read(context.Background(), subject("payments"), []Ref{testRef("r", "p", "user")})
	if reason, _ := ReasonOf(err); reason != ReasonEngineUnreachable {
		t.Fatalf("got %v", err)
	}
	assertHidden(t, "the error of another library", fmt.Sprintf("%+v", err))
}
