package secretstest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// memoryLeeway is the difference of the clocks that Memory accepts.
const memoryLeeway = 60 * time.Second

// Memory is an engine in the memory of a test. It is a secrets.Provider, and its
// other methods are the administrator of the engine.
type Memory struct {
	now func() time.Time

	mu      sync.Mutex
	locked  bool
	secrets map[string]map[string]string
	rules   map[string]Rule
	logins  int
	reads   int
	closes  int
}

var _ secrets.Provider = (*Memory)(nil)

// NewMemory returns an empty engine. now is its clock.
func NewMemory(now func() time.Time) *Memory {
	return &Memory{now: now, secrets: map[string]map[string]string{}, rules: map[string]Rule{}}
}

// Format prints no secret, because Memory holds the values of the test.
func (m *Memory) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "memory engine") }

// Fixture returns the fixture of the conformance suite.
func (m *Memory) Fixture() Fixture {
	return Fixture{
		Provider: m,
		Write:    func(_ *testing.T, path string, data map[string]any) { m.Write(path, data) },
		Delete:   func(_ *testing.T, path string) { m.Delete(path) },
		Allow:    func(_ *testing.T, r Rule) { m.Allow(r) },
		Lock:     func(*testing.T) { m.SetLocked(true) },
		Unlock:   func(*testing.T) { m.SetLocked(false) },
		Sign:     func(_ *testing.T, key KeyName, claims map[string]any) secrets.Token { return m.Sign(key, claims) },
		Has:      func(Capability) bool { return false },
	}
}

// Write stores a secret. A value that is no string is stored as its printed text.
func (m *Memory) Write(path string, data map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := make(map[string]string, len(data))
	for k, v := range data {
		stored[k] = fmt.Sprint(v)
	}
	m.secrets[path] = stored
}

// Delete removes a secret.
func (m *Memory) Delete(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.secrets, path)
}

// Allow adds a role, or replaces it.
func (m *Memory) Allow(r Rule) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rules[r.Role] = r
}

// SetLocked locks or unlocks the engine.
func (m *Memory) SetLocked(locked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locked = locked
}

// Calls returns the number of logins, reads, and closes.
func (m *Memory) Calls() (logins, reads, closes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.logins, m.reads, m.closes
}

type memoryToken struct {
	Key    KeyName        `json:"key"`
	Claims map[string]any `json:"claims"`
}

// Sign returns a token that only Memory accepts. It has no real signature.
func (m *Memory) Sign(key KeyName, claims map[string]any) secrets.Token {
	raw, err := json.Marshal(memoryToken{Key: key, Claims: claims})
	if err != nil {
		panic(err)
	}
	return NewToken(base64.RawURLEncoding.EncodeToString(raw), claims)
}

// Check answers EngineLocked while the engine is locked.
func (m *Memory) Check(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return &secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineLocked), Cause: "The test locked the engine."}
	}
	return nil
}

// Validate accepts the paths below MountV1 and MountV2.
func (m *Memory) Validate(role, path string) error {
	bad := role == "" || strings.ContainsAny(path, "?#%") || strings.ContainsFunc(role+path, unicode.IsControl)
	segments := strings.Split(path, "/")
	if bad || len(segments) < 2 || (segments[0] != MountV1 && segments[0] != MountV2) ||
		slices.Contains(segments, "") || slices.Contains(segments, "..") {
		return secrets.NewError(secrets.ReasonInvalidReference)
	}
	return nil
}

// Login checks the token and the rule of the role.
func (m *Memory) Login(ctx context.Context, t secrets.Token, role string) (secrets.Session, error) {
	if ctx.Err() != nil {
		return nil, secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logins++
	if m.locked {
		return nil, secrets.NewError(secrets.ReasonEngineLocked)
	}
	rule, ok := m.rules[role]
	if claim, refused := m.refusedClaim(t, rule, ok); refused {
		e := secrets.NewError(secrets.ReasonLoginRefused)
		e.Claim = claim
		return nil, e
	}
	return &memorySession{engine: m, rule: rule}, nil
}

func (m *Memory) refusedClaim(t secrets.Token, rule Rule, hasRule bool) (claim string, refused bool) {
	if !hasRule {
		return secrets.ClaimRole, true
	}
	var token memoryToken
	raw, err := base64.RawURLEncoding.DecodeString(t.Raw())
	if err != nil || json.Unmarshal(raw, &token) != nil || (token.Key != KeyCurrent && token.Key != KeyNext) {
		return secrets.ClaimSignature, true
	}
	now := float64(m.now().Unix())
	exp, _ := token.Claims["exp"].(float64)
	nbf, _ := token.Claims["nbf"].(float64)
	switch {
	case now > exp+memoryLeeway.Seconds(), now < nbf-memoryLeeway.Seconds():
		return secrets.ClaimTime, true
	case token.Claims["aud"] != Audience:
		return "aud", true
	case token.Claims["iss"] != Issuer:
		return "iss", true
	}
	for name, want := range rule.Claims {
		if token.Claims[name] != want {
			return secrets.KnownClaim(name), true
		}
	}
	return "", false
}

type memorySession struct {
	engine *Memory
	rule   Rule
	closed bool
}

// Format prints no secret, because the session holds the engine.
func (s *memorySession) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "memory session") }

func (s *memorySession) Read(ctx context.Context, path string, fields []string) (secrets.Secret, error) {
	m := s.engine
	if ctx.Err() != nil {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.locked {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonEngineLocked)
	}
	if s.closed || !slices.Contains(s.rule.Paths, path) {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonReadRefused)
	}
	data, ok := m.secrets[path]
	if !ok {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonNotFound)
	}
	body := 0
	for _, v := range data {
		body += len(v)
	}
	if body > secrets.MaxEngineBody {
		return secrets.Secret{}, secrets.NewError(secrets.ReasonTooLarge)
	}
	out := secrets.Secret{Fields: map[string]secrets.Value{}}
	for _, f := range fields {
		v, ok := data[f]
		if !ok {
			missing := secrets.NewError(secrets.ReasonFieldMissing)
			missing.Field = f
			return secrets.Secret{}, missing
		}
		if len(v) > secrets.MaxFieldBytes {
			return secrets.Secret{}, secrets.NewError(secrets.ReasonTooLarge)
		}
		out.Fields[f] = secrets.NewValue([]byte(v))
	}
	return out, nil
}

func (s *memorySession) Close() {
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	s.engine.closes++
	s.closed = true
}
