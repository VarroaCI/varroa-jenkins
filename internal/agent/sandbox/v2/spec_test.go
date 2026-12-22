package v2

import (
	"errors"
	"strings"
	"testing"
)

// TestValidateRejections walks the refusals of Validate.
func TestValidateRejections(t *testing.T) {
	t.Parallel()

	rule := func(r Rule) Spec { return Spec{Image: "x", Rules: []Rule{r}} }
	env := func(v string) Spec { return Spec{Image: "x", Env: map[string]string{"A": v}} }
	cases := []struct {
		name string
		spec Spec
		want error
	}{
		{"empty image", Spec{}, ErrEmptyImage},
		{"blank image", Spec{Image: "  "}, ErrEmptyImage},
		{"github token", env("gh" + "p_" + "aaaaaaaaaaaaaaaaaaaaaaaa"), ErrCredentialEnv},
		{"provider key", env("sk" + "-" + "aaaaaaaaaaaaaaaaaaaaaaaa"), ErrCredentialEnv},
		{"aws key", env("AKIA" + "ABCDEFGHIJKLMNOP"), ErrCredentialEnv},
		{"pem block", env("-----BEGIN " + "RSA PRIVATE KEY-----"), ErrCredentialEnv},
		{"jwt", env("eyJ" + "hbGciOi.payload.sig"), ErrCredentialEnv},
		{"bearer", env("Bearer " + "abc"), ErrCredentialEnv},
		{"rule without host", Spec{Image: "x", Rules: []Rule{{Port: 443}}}, ErrRuleTarget},
		{"rule with a blank host", Spec{Image: "x", Rules: []Rule{{Host: " "}}}, ErrRuleTarget},
		{"bare wildcard", rule(Rule{Host: "*"}), ErrInvalidSpec},
		{"wildcard with no name", rule(Rule{Host: "*."}), ErrInvalidSpec},
		{"two wildcards", rule(Rule{Host: "*.*.invalid"}), ErrInvalidSpec},
		{"inner wildcard", rule(Rule{Host: "a.*.invalid"}), ErrInvalidSpec},
		{"part of a label", rule(Rule{Host: "a*.invalid"}), ErrInvalidSpec},
		{"wildcard with no dot", rule(Rule{Host: "*a.invalid"}), ErrInvalidSpec},
		{"negative port", rule(Rule{Host: "a.invalid", Port: -1}), ErrInvalidSpec},
		{"port above the range", rule(Rule{Host: "a.invalid", Port: 65536}), ErrInvalidSpec},
		{"other scheme", rule(Rule{Host: "a.invalid", Scheme: "ftp"}), ErrInvalidSpec},
		{"upper-case scheme", rule(Rule{Host: "a.invalid", Scheme: "HTTP"}), ErrInvalidSpec},
		{
			"passthrough with an injection",
			Spec{Image: "x", Rules: []Rule{{Host: "a.invalid", Passthrough: true, Inject: &Injection{Audience: "a"}}}},
			ErrInvalidSpec,
		},
	}
	for _, c := range cases {
		err := c.spec.Validate()
		if !errors.Is(err, c.want) || !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: Validate = %v, want %v", c.name, err, c.want)
		}
	}

	ok := Spec{
		Image: "x",
		Env:   map[string]string{"MODE": "fast"},
		Rules: []Rule{
			{Host: "a.invalid", Port: 443, Inject: &Injection{Audience: "reach/0", Header: "Authorization", Prefix: "Bearer "}},
			{Host: "b.invalid", Passthrough: true},
			{Host: "*.c.invalid", Port: 65535, Scheme: "https"},
			{Host: "d.invalid", Port: 1, Scheme: "http"},
		},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
}

// TestValidateNamesTheEntryAndHidesTheValue checks that the error of a
// credential-shaped value names the entry and does not repeat the value.
func TestValidateNamesTheEntryAndHidesTheValue(t *testing.T) {
	t.Parallel()

	value := "sk" + "-" + "aaaaaaaaaaaaaaaaaaaaaaaa"
	err := Spec{Image: "x", Env: map[string]string{"MODEL_KEY": value}}.Validate()
	if err == nil || !strings.Contains(err.Error(), "MODEL_KEY") {
		t.Fatalf("Validate = %v, want an error that names MODEL_KEY", err)
	}
	if strings.Contains(err.Error(), value) {
		t.Fatal("the error holds the env value")
	}
}

// TestLooksLikeCredentialAcceptsPlainValues checks that short and plain values
// pass.
func TestLooksLikeCredentialAcceptsPlainValues(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "AKIA", "eyJ", "fast", "placeholder", "https://a.invalid/v1", "2026-01-02T03:04:05Z"} {
		if LooksLikeCredential(v) {
			t.Errorf("LooksLikeCredential(%q) = true, want false", v)
		}
	}
}
