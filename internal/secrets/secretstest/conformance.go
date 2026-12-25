// Package secretstest holds the conformance suite of a secrets provider, and an
// engine in memory for the tests of a consumer.
package secretstest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// The settings that an engine of the suite has.
const (
	Issuer   = "https://varroa.example.test/api/v1/identity"
	Audience = "varroa"
	// MountV1 and MountV2 are key-value mounts of version 1 and 2.
	MountV1 = "kv1"
	MountV2 = "kv2"
)

const engineName = "main"

// KeyName names a signing key of the test.
type KeyName string

// The keys. The engine trusts KeyCurrent and KeyNext.
const (
	KeyCurrent KeyName = "current"
	KeyNext    KeyName = "next"
	KeyUnknown KeyName = "unknown"
)

// Capability is a part of the suite that only some engines have.
type Capability string

// CapabilityKVVersions says that the engine has both versions of the key-value
// store, and typed fields.
const CapabilityKVVersions Capability = "kv-versions"

// Rule is a role with its claims, and the paths that it can read.
type Rule struct {
	Role   string
	Claims map[string]string
	Paths  []string
}

// Fixture is one engine of the suite. Each path has the form of a reference.
type Fixture struct {
	Provider secrets.Provider
	Write    func(t *testing.T, path string, data map[string]any)
	// Delete removes the newest version of a secret.
	Delete func(t *testing.T, path string)
	Allow  func(t *testing.T, r Rule)
	Lock   func(t *testing.T)
	Unlock func(t *testing.T)
	Sign   func(t *testing.T, key KeyName, claims map[string]any) secrets.Token
	Has    func(c Capability) bool
}

// Claims returns the claims of a valid identity at now, with the changes of
// extra. A nil value removes a claim.
func Claims(now time.Time, extra map[string]any) map[string]any {
	c := map[string]any{
		"iss": Issuer, "aud": Audience, "jti": fmt.Sprintf("jti-%d", now.UnixNano()),
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(identity.Life).Unix(),
		"sub":     "cluster:core:tenant:payments:fork:false:purpose:build:job:deploy:ref_type:branch:ref:main",
		"cluster": "core", "tenant": "payments", "purpose": "build", "job": "deploy",
		"ref_type": "branch", "ref": "main", "fork": "false",
		"repository": "https://git.example.org/acme/app.git", "script": "repository",
		"run_id": "run-1", "upstream_tenant": "payments",
	}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
			continue
		}
		c[k] = v
	}
	return c
}

// NewToken returns the token of a signed text and its claims.
func NewToken(raw string, claims map[string]any) secrets.Token {
	exp, _ := claims["exp"].(int64)
	return identity.NewToken(raw, time.Unix(exp, 0))
}

// TokenFunc is a secrets.TokenSource.
type TokenFunc func(ctx context.Context, by secrets.Subject, engine string) (secrets.Token, error)

// Token calls f.
func (f TokenFunc) Token(ctx context.Context, by secrets.Subject, engine string) (secrets.Token, error) {
	return f(ctx, by, engine)
}

// suite holds the output that no case may show a value or a token in.
type suite struct {
	Fixture
	mu     sync.Mutex
	hidden []string
	output bytes.Buffer
	log    *slog.Logger
}

// RunConformance runs the cases C1 to C15. The cases run one after the other,
// because C9 locks the engine.
func RunConformance(t *testing.T, f Fixture) {
	s := &suite{Fixture: f}
	s.log = slog.New(slog.NewJSONHandler(&s.output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s.setUp(t)
	t.Run("C1 fields, paths, and roles", s.fieldsPathsRoles)
	t.Run("C2 parallel reads", s.parallelReads)
	t.Run("C3 versions and types", s.versionsAndTypes)
	t.Run("C4 missing", s.missing)
	t.Run("C5 refused path", s.refusedPath)
	t.Run("C6 refused claim", s.refusedClaim)
	t.Run("C7 bad identity", s.badIdentity)
	t.Run("C8 next key", s.nextKey)
	t.Run("C9 locked", s.locked)
	t.Run("C10 network faults", stubOnly)
	t.Run("C11 lease and unknown text", stubOnly)
	t.Run("C12 sizes", s.sizes)
	t.Run("C13 read after close", s.readAfterClose)
	t.Run("C15 references", s.references)
	// C14 is last, because it searches the output of each other case.
	t.Run("C14 no value in an output", s.noValueInOutput)
}

func stubOnly(t *testing.T) {
	t.Skip("a real engine cannot make this fault; the stub server test of the provider holds this case")
}

const (
	pathA    = MountV2 + "/payments/db"
	pathB    = MountV2 + "/payments/api"
	pathC    = MountV2 + "/payments/other"
	pathGone = MountV2 + "/payments/deleted"
	pathNone = MountV2 + "/payments/none"
	pathShut = MountV2 + "/billing/db"
	pathBig  = MountV2 + "/payments/big"
	pathWide = MountV2 + "/payments/wide"
	pathHuge = MountV2 + "/payments/huge"

	roleDeploy = "deploy"
	roleOther  = "other"

	valuePassword = "value-password-6f1d0c2b9a"
	valueUser     = "value-user-77c1e0"
	valueKey      = "value-key-0b9e44"
	valueOther    = "value-other-ac23f9"
	valueShut     = "value-billing-91be0d"
)

func (s *suite) setUp(t *testing.T) {
	s.hidden = []string{valuePassword, valueUser, valueKey, valueOther, valueShut}
	s.Write(t, pathA, map[string]any{"password": valuePassword, "user": valueUser})
	s.Write(t, pathB, map[string]any{"key": valueKey})
	s.Write(t, pathC, map[string]any{"other": valueOther})
	s.Write(t, pathShut, map[string]any{"password": valueShut})
	s.Write(t, pathGone, map[string]any{"password": valuePassword})
	s.Delete(t, pathGone)
	wide := map[string]any{}
	for i := range 5 {
		wide[fmt.Sprintf("f%d", i)] = strings.Repeat("w", 60<<10)
	}
	s.Write(t, pathWide, wide)
	huge := map[string]any{"small": "x"}
	for i := range 20 {
		huge[fmt.Sprintf("f%d", i)] = strings.Repeat("h", 60<<10)
	}
	s.Write(t, pathHuge, huge)
	s.Write(t, pathBig, map[string]any{
		"limit": strings.Repeat("b", secrets.MaxFieldBytes),
		"over":  strings.Repeat("b", secrets.MaxFieldBytes+1),
	})
	s.Allow(t, Rule{Role: roleDeploy, Claims: map[string]string{"tenant": "payments"},
		Paths: []string{pathA, pathB, pathGone, pathNone, pathBig, pathWide, pathHuge, MountV1 + "/payments/db", MountV2 + "/payments/types", MountV1 + "/payments/types"}})
	s.Allow(t, Rule{Role: roleOther, Claims: map[string]string{"tenant": "payments"}, Paths: []string{pathC}})
}

// sign returns a token, and adds its text to the hidden texts.
func (s *suite) sign(t *testing.T, key KeyName, claims map[string]any) secrets.Token {
	token := s.Sign(t, key, claims)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hidden = append(s.hidden, token.Raw())
	return token
}

// note writes each printed form of v to the output.
func (s *suite) note(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = fmt.Fprintf(&s.output, "%v %+v %#v %s %q %x %d\n", v, v, v, v, v, v, v)
	s.log.Debug("conformance", "value", v)
}

// read does one read of the reader with an identity of claims.
func (s *suite) read(t *testing.T, key KeyName, extra map[string]any, refs ...secrets.Ref) ([]secrets.Secret, error) {
	t.Helper()
	token := s.sign(t, key, Claims(time.Now(), extra))
	reader := secrets.NewReader(map[string]secrets.Provider{engineName: s.Provider},
		TokenFunc(func(context.Context, secrets.Subject, string) (secrets.Token, error) { return token, nil }))
	out, err := reader.Read(context.Background(), secrets.Subject{Purpose: identity.PurposeBuild, Tenant: "payments"}, refs)
	s.note(token)
	s.note(out)
	if err != nil {
		s.note(err)
		if out != nil {
			t.Errorf("a read with an error also gives %d secrets", len(out))
		}
	}
	return out, err
}

func ref(role, path string, fields ...string) secrets.Ref {
	return secrets.Ref{Engine: engineName, Role: role, Path: path, Fields: fields}
}

func wantValue(t *testing.T, s secrets.Secret, field, want string) {
	t.Helper()
	if got := string(s.Fields[field].Reveal()); got != want {
		t.Errorf("field %s: got %d bytes, want %q", field, len(got), want)
	}
}

func wantReason(t *testing.T, err error, want secrets.Reason) {
	t.Helper()
	_ = wantError(t, err, want)
}

func wantError(t *testing.T, err error, want secrets.Reason) *secrets.Error {
	t.Helper()
	var e *secrets.Error
	if !errors.As(err, &e) || e.Reason != want {
		t.Fatalf("got %v, want the reason %s", err, want)
	}
	return e
}

func (s *suite) fieldsPathsRoles(t *testing.T) {
	out, err := s.read(t, KeyCurrent, nil,
		ref(roleDeploy, pathA, "password"), ref(roleDeploy, pathB, "key"),
		ref(roleOther, pathC, "other"), ref(roleDeploy, pathA, "user", "password"))
	if err != nil {
		t.Fatal(err)
	}
	wantValue(t, out[0], "password", valuePassword)
	wantValue(t, out[1], "key", valueKey)
	wantValue(t, out[2], "other", valueOther)
	wantValue(t, out[3], "user", valueUser)
	wantValue(t, out[3], "password", valuePassword)
	if len(out[0].Fields) != 1 {
		t.Errorf("the first reference names one field and gets %d", len(out[0].Fields))
	}
}

func (s *suite) parallelReads(t *testing.T) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			out, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, pathA, "password"))
			if err != nil {
				t.Error(err)
				return
			}
			wantValue(t, out[0], "password", valuePassword)
		})
	}
	wg.Wait()
}

func (s *suite) versionsAndTypes(t *testing.T) {
	if !s.Has(CapabilityKVVersions) {
		t.Skip("the engine has one version of the key-value store")
	}
	s.Write(t, MountV1+"/payments/db", map[string]any{"password": valuePassword})
	out, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, MountV1+"/payments/db", "password"), ref(roleDeploy, pathA, "password"))
	if err != nil {
		t.Fatal(err)
	}
	wantValue(t, out[0], "password", valuePassword)
	wantValue(t, out[1], "password", valuePassword)
	for _, mount := range []string{MountV1, MountV2} {
		path := mount + "/payments/types"
		s.Write(t, path, map[string]any{
			"number": 5432, "flag": true, "object": map[string]any{"a": "b"}, "list": []any{1, 2}, "null": nil,
		})
		out, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, path, "number", "flag", "object", "list"))
		if err != nil {
			t.Fatal(err)
		}
		wantValue(t, out[0], "number", "5432")
		wantValue(t, out[0], "flag", "true")
		wantValue(t, out[0], "object", `{"a":"b"}`)
		wantValue(t, out[0], "list", "[1,2]")
		_, err = s.read(t, KeyCurrent, nil, ref(roleDeploy, path, "null"))
		wantReason(t, err, secrets.ReasonFieldMissing)
	}
}

func (s *suite) missing(t *testing.T) {
	_, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, pathNone, "password"))
	wantReason(t, err, secrets.ReasonNotFound)
	_, err = s.read(t, KeyCurrent, nil, ref(roleDeploy, pathGone, "password"))
	wantReason(t, err, secrets.ReasonNotFound)
	_, err = s.read(t, KeyCurrent, nil, ref(roleDeploy, pathA, "password", "absent"))
	if e := wantError(t, err, secrets.ReasonFieldMissing); e.Field != "absent" {
		t.Errorf("the error names the field %q", e.Field)
	}
}

func (s *suite) refusedPath(t *testing.T) {
	_, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, pathA, "password"), ref(roleDeploy, pathShut, "password"))
	wantReason(t, err, secrets.ReasonReadRefused)
}

func (s *suite) refusedClaim(t *testing.T) {
	valid := Claims(time.Now(), nil)
	for _, claim := range []string{"cluster", "tenant", "purpose", "job", "ref_type", "ref", "fork", "repository", "script", "run_id", "upstream_tenant"} {
		role := "claim-" + strings.ReplaceAll(claim, "_", "-")
		s.Allow(t, Rule{Role: role, Claims: map[string]string{claim: valid[claim].(string)}, Paths: []string{pathA}})
		if _, err := s.read(t, KeyCurrent, nil, ref(role, pathA, "password")); err != nil {
			t.Errorf("%s with the right value: %v", claim, err)
		}
		for name, value := range map[string]any{"another value": "true", "absent": nil} {
			_, err := s.read(t, KeyCurrent, map[string]any{claim: value}, ref(role, pathA, "password"))
			e := wantError(t, err, secrets.ReasonLoginRefused)
			if e.Claim != claim || !strings.Contains(e.Text(), "The rule on "+claim+" does not match.") {
				t.Errorf("%s, %s: the error names the claim %q", claim, name, e.Claim)
			}
		}
	}
}

func (s *suite) badIdentity(t *testing.T) {
	old := time.Now().Add(-identity.Life - 2*time.Minute)
	future := time.Now().Add(2 * time.Minute)
	for _, c := range []struct {
		name  string
		key   KeyName
		role  string
		extra map[string]any
		claim string
	}{
		{"wrong audience", KeyCurrent, roleDeploy, map[string]any{"aud": "another"}, "aud"},
		{"wrong issuer", KeyCurrent, roleDeploy, map[string]any{"iss": "https://another.example.test"}, "iss"},
		{"expired", KeyCurrent, roleDeploy, map[string]any{
			"iat": old.Unix(), "nbf": old.Unix(), "exp": old.Add(identity.Life).Unix(),
		}, secrets.ClaimTime},
		{"from the future", KeyCurrent, roleDeploy, map[string]any{
			"iat": future.Unix(), "nbf": future.Unix(), "exp": future.Add(identity.Life).Unix(),
		}, secrets.ClaimTime},
		{"unknown key", KeyUnknown, roleDeploy, nil, secrets.ClaimSignature},
		{"unknown role", KeyCurrent, "no-such-role", nil, secrets.ClaimRole},
	} {
		_, err := s.read(t, c.key, c.extra, ref(c.role, pathA, "password"))
		if e := wantError(t, err, secrets.ReasonLoginRefused); e.Claim != c.claim {
			t.Errorf("%s: the error names %q, want %q", c.name, e.Claim, c.claim)
		}
	}
}

func (s *suite) nextKey(t *testing.T) {
	out, err := s.read(t, KeyNext, nil, ref(roleDeploy, pathA, "password"))
	if err != nil {
		t.Fatal(err)
	}
	wantValue(t, out[0], "password", valuePassword)
}

func (s *suite) locked(t *testing.T) {
	ctx := context.Background()
	if err := s.Provider.Check(ctx); err != nil {
		t.Fatalf("the check of an unlocked engine: %v", err)
	}
	session := s.login(t)
	s.Lock(t)
	unlock := sync.OnceFunc(func() { s.Unlock(t) })
	defer unlock()

	_, err := session.Read(ctx, pathA, []string{"password"})
	s.note(err)
	wantReason(t, err, secrets.ReasonEngineLocked)
	_, err = s.read(t, KeyCurrent, nil, ref(roleDeploy, pathA, "password"))
	if e := wantError(t, err, secrets.ReasonEngineLocked); !e.Retry {
		t.Error("a locked engine has no Retry")
	}
	var check *secrets.CheckError
	if err := s.Provider.Check(ctx); !errors.As(err, &check) || check.Err.Reason != secrets.ReasonEngineLocked {
		t.Errorf("the check of a locked engine: %v", err)
	}
	unlock()
	if _, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, pathA, "password")); err != nil {
		t.Errorf("a read after the unlock: %v", err)
	}
}

func (s *suite) login(t *testing.T) secrets.Session {
	t.Helper()
	session, err := s.Provider.Login(context.Background(), s.sign(t, KeyCurrent, Claims(time.Now(), nil)), roleDeploy)
	if err != nil {
		t.Fatal(err)
	}
	s.note(session)
	return session
}

func (s *suite) sizes(t *testing.T) {
	out, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, pathBig, "limit"))
	if err != nil {
		t.Fatal(err)
	}
	if n := out[0].Fields["limit"].Len(); n != secrets.MaxFieldBytes {
		t.Errorf("the field has %d bytes", n)
	}
	for name, r := range map[string]secrets.Ref{
		"one byte above the field limit": ref(roleDeploy, pathBig, "over"),
		"above the answer limit":         ref(roleDeploy, pathWide, "f0", "f1", "f2", "f3", "f4"),
		"a body above the limit":         ref(roleDeploy, pathHuge, "small"),
	} {
		_, err := s.read(t, KeyCurrent, nil, r)
		if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonTooLarge {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func (s *suite) readAfterClose(t *testing.T) {
	session := s.login(t)
	if _, err := session.Read(context.Background(), pathA, []string{"password"}); err != nil {
		t.Fatal(err)
	}
	session.Close()
	_, err := session.Read(context.Background(), pathA, []string{"password"})
	s.note(err)
	wantReason(t, err, secrets.ReasonReadRefused)
}

func (s *suite) references(t *testing.T) {
	for _, path := range []string{
		"", "sys/seal-status", MountV2, MountV2 + "/", MountV2 + "x/payments/db", "/" + pathA, pathA + "/",
		MountV2 + "//db", MountV2 + "/../sys", MountV2 + "/a?version=1", MountV2 + "/a#b", MountV2 + "/a%2Fb", MountV2 + "/a\nb",
	} {
		_, err := s.read(t, KeyCurrent, nil, ref(roleDeploy, path, "password"))
		if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonInvalidReference {
			t.Errorf("path %q: %v", path, err)
		}
	}
	for name, r := range map[string]secrets.Ref{
		"no role":         ref("", pathA, "password"),
		"no field":        ref(roleDeploy, pathA),
		"an empty field":  ref(roleDeploy, pathA, ""),
		"another engine":  {Engine: "other", Role: roleDeploy, Path: pathA, Fields: []string{"password"}},
		"a role with \\n": ref("a\nb", pathA, "password"),
	} {
		_, err := s.read(t, KeyCurrent, nil, r)
		if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonInvalidReference {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func (s *suite) noValueInOutput(t *testing.T) {
	s.note(s.Provider)
	s.mu.Lock()
	defer s.mu.Unlock()
	FindHidden(t, s.output.String(), s.hidden)
}

// FindHidden fails the test for each text of hidden in output. It prints the
// index of the text, and never the text.
func FindHidden(t *testing.T, output string, hidden []string) {
	t.Helper()
	if output == "" {
		t.Fatal("there is no output to search")
	}
	for i, h := range hidden {
		for form, text := range map[string]string{"plain": h, "hexadecimal": fmt.Sprintf("%x", h), "bytes": strings.Trim(fmt.Sprintf("%d", []byte(h)), "[]")} {
			if h != "" && strings.Contains(output, text) {
				t.Errorf("the output holds the hidden text %d in its %s form", i, form)
			}
		}
	}
}
