package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// identityRulesPage holds the policy and the roles that the test gives to the
// engines, so an example that an engine refuses fails the test.
const identityRulesPage = "../../docs/operations/secrets-engine.md"

// docsPath is the path of the policy of the page.
const docsPath = "kv/data/acme/app/registry"

// docsModelPath is the path of the policy for a model key.
const docsModelPath = "kv/data/varroa/models/primary"

// docsWrite finds each command of the page that writes a text from stdin.
var docsWrite = regexp.MustCompile(`(?s)bao (policy write|write auth/jwt/role/) ?(\S+) - <<'EOF'\n(.*?)\nEOF\n`)

// fixedFacts answers one set of facts.
type fixedFacts struct{ facts identity.Facts }

func (f fixedFacts) Facts(context.Context, string, string, identity.Request) (identity.Facts, error) {
	return f.facts, nil
}

// docsRules returns the policies and the roles of the page by name.
func docsRules(t *testing.T) (policies map[string]string, roles map[string]map[string]any) {
	t.Helper()
	page, err := os.ReadFile(identityRulesPage)
	if err != nil {
		t.Fatal(err)
	}
	policies, roles = map[string]string{}, map[string]map[string]any{}
	for _, m := range docsWrite.FindAllStringSubmatch(string(page), -1) {
		if m[1] == "policy write" {
			policies[m[2]] = m[3]
			continue
		}
		var role map[string]any
		if err := json.Unmarshal([]byte(m[3]), &role); err != nil {
			t.Fatalf("the role %s of the page is not JSON: %v", m[2], err)
		}
		roles[m[2]] = role
	}
	return policies, roles
}

// TestDocsRules reads the examples with no engine, so a change of the page that
// hides one fails in each run of the tests.
func TestDocsRules(t *testing.T) {
	t.Parallel()
	policies, roles := docsRules(t)
	if len(policies) != 2 || len(roles) != 3 {
		t.Fatalf("the page has %d policies and %d roles, want 2 and 3", len(policies), len(roles))
	}
	for name, role := range roles {
		claims, _ := role["bound_claims"].(map[string]any)
		if claims["purpose"] == nil || role["token_ttl"] != "60s" {
			t.Errorf("the role %s has no purpose, or not the lifetime 60s", name)
		}
	}
}

// TestIdentityRules signs with the signer of the recorder and logs in to each new
// engine of VARROA_TEST_ENGINES. hack/test-secrets-engine.sh fails when it does
// not run.
func TestIdentityRules(t *testing.T) { eachNewEngine(t, runIdentityRules) }

// TestDeclarationForAnotherTenant declares the role and the path of the docs page
// for another tenant, and reads with the reader and the provider of a mite.
func TestDeclarationForAnotherTenant(t *testing.T) { eachNewEngine(t, runDeclarations) }

func eachNewEngine(t *testing.T, run func(t *testing.T, address string)) {
	t.Helper()
	list := os.Getenv("VARROA_TEST_ENGINES")
	if list == "" {
		t.Skip("VARROA_TEST_ENGINES is empty; run make test-secrets-engine")
	}
	for _, entry := range strings.Split(list, ",") {
		name, address, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("an entry has no address: %q", entry)
		}
		t.Run(name, func(t *testing.T) { run(t, address) })
	}
}

// docsEngine sets up a new engine with the policy and the roles of the page, and a
// signer that it trusts.
func docsEngine(t *testing.T, address string, log *bytes.Buffer) (*IdentitySigner, *secretstest.EngineAdmin) {
	t.Helper()
	signer := testSigner(t, &countedFacts{}, log)
	signer.Now = time.Now
	public := signer.Keys.PublicKeys()
	trusted := make([]string, 0, len(public))
	for _, k := range public {
		trusted = append(trusted, k.PEM)
	}
	engine := secretstest.NewEngineAdmin(t, address, trusted)

	engine.Do(t, http.MethodPost, "sys/mounts/kv", map[string]any{"type": "kv", "options": map[string]any{"version": "2"}}, nil)
	for _, p := range []string{docsPath, docsModelPath, "kv/data/acme/other/registry"} {
		engine.Do(t, http.MethodPost, p, map[string]any{"data": map[string]any{"password": "of-the-test"}}, nil)
	}
	policies, roles := docsRules(t)
	for name, policy := range policies {
		engine.Do(t, http.MethodPut, "sys/policies/acl/"+name, map[string]any{"policy": policy}, nil)
	}
	// The page says that a rule with no purpose can accept a replay.
	open := maps.Clone(roles["acme-app-replay"])
	claims := maps.Clone(open["bound_claims"].(map[string]any))
	delete(claims, "purpose")
	open["bound_claims"] = claims
	roles["no-purpose"] = open
	for name, role := range roles {
		engine.Do(t, http.MethodPost, "auth/jwt/role/"+name, role, nil)
	}
	return signer, engine
}

// signedTokens gives a reader the identity that the recorder signs for a subject.
type signedTokens struct{ signer *IdentitySigner }

func (s signedTokens) Token(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
	s.signer.Facts = fixedFacts{identity.Facts{Cluster: "core", Subject: by, UpstreamTenant: by.Tenant}}
	data, err := json.Marshal(identity.Request{Subject: by})
	if err != nil {
		return secrets.Token{}, err
	}
	reply, err := identity.DecodeReply(s.signer.Answer(bus.LedgerIdentitySubject("core", bus.IdentityKindCell), data, time.Now()))
	if err != nil {
		return secrets.Token{}, err
	}
	return reply.Token, nil
}

func runDeclarations(t *testing.T, address string) {
	var log bytes.Buffer
	signer, _ := docsEngine(t, address, &log)
	provider, err := providers.Open(v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{
		Address: address, KVMounts: []v1alpha1.KVMount{{Path: "kv", Version: 2}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	reader := secrets.NewReader(map[string]secrets.Provider{"main": provider}, signedTokens{signer})
	// Both tenants have the same declaration. Only the rule of the engine differs them.
	declared := v1alpha1.EngineCredential{ID: "registry", Kind: "secretText", From: v1alpha1.EngineRef{
		Engine: "main", Role: "acme-app-main", Path: "kv/acme/app/registry", Fields: map[string]string{"secret": "password"},
	}}
	ref := secrets.Ref{Engine: declared.From.Engine, Role: declared.From.Role, Path: declared.From.Path, Fields: []string{declared.From.Fields["secret"]}}
	for tenant, reads := range map[string]bool{"acme": true, "billing": false} {
		t.Run(tenant, func(t *testing.T) {
			got, err := reader.Read(t.Context(), secrets.Subject{
				Purpose: identity.PurposeBuild, Tenant: tenant, ItemPath: tenant + "/app/main", Job: "app",
				RefType: identity.RefBranch, Ref: "main", Fork: "false", Script: identity.ScriptRepository, RunID: "run-1",
			}, []secrets.Ref{ref})
			if reads {
				if err != nil || len(got) != 1 || len(got[0].Fields) != 1 {
					t.Fatalf("the owner of the path reads %d secrets, %v", len(got), err)
				}
				return
			}
			var refused *secrets.Error
			if !errors.As(err, &refused) || refused.Reason != secrets.ReasonLoginRefused || refused.Claim != "tenant" || got != nil {
				t.Fatalf("a read of another tenant gives %d secrets, %v", len(got), err)
			}
			if !strings.Contains(refused.Error(), "tenant") {
				t.Errorf("the text %q does not name the claim", refused.Error())
			}
		})
	}
	if log.Len() != 0 {
		t.Errorf("the signer logs a good request: %s", log.String())
	}
}

func runIdentityRules(t *testing.T, address string) {
	var log bytes.Buffer
	signer, engine := docsEngine(t, address, &log)

	build := identity.Subject{
		Purpose: identity.PurposeBuild, Tenant: "acme", ItemPath: "acme/app/main", Job: "app",
		RefType: identity.RefBranch, Ref: "main", Fork: "false", Script: identity.ScriptRepository, RunID: "run-1",
	}
	with := func(change func(*identity.Subject)) identity.Subject { s := build; change(&s); return s }
	replay := with(func(s *identity.Subject) {
		s.Purpose, s.Script, s.Ref, s.RefType = identity.PurposeReplay, identity.ScriptReplaced, "", ""
	})
	model := identity.Subject{Purpose: identity.PurposeAssistant, ModelProvider: "primary"}
	const buildRole, replayRole, modelRole = "acme-app-main", "acme-app-replay", "varroa-models"
	for _, tc := range []struct {
		name        string
		role        string
		subject     identity.Subject
		replayedRef string
		cluster     string
		// refused is empty for a login. Else the engine names one of these claims.
		// It checks the claims in a random order, so each wrong one is here.
		refused []string
	}{
		{name: "a build of main", role: buildRole, subject: build},
		{name: "a build of another branch", role: buildRole, refused: []string{"ref"}, subject: with(func(s *identity.Subject) { s.Ref = "feature/x" })},
		{name: "a tag with the name main", role: buildRole, refused: []string{"ref_type"}, subject: with(func(s *identity.Subject) { s.RefType = "tag" })},
		{name: "a build of a fork", role: buildRole, refused: []string{"fork"}, subject: with(func(s *identity.Subject) { s.Fork = "true" })},
		{name: "a build of another tenant", role: buildRole, refused: []string{"tenant"}, subject: with(func(s *identity.Subject) { s.Tenant = "billing" })},
		{name: "a build of another job", role: buildRole, refused: []string{"job"}, subject: with(func(s *identity.Subject) { s.Job = "app2" })},
		{name: "a build of another cluster", role: buildRole, refused: []string{"cluster"}, subject: build, cluster: "member-b"},
		{name: "a replay with the rule for builds", role: buildRole, refused: []string{"purpose", "ref_type", "ref"}, subject: replay, replayedRef: "main"},
		{name: "a replay with the rule for replays", role: replayRole, subject: replay, replayedRef: "main"},
		{name: "a replay of another branch", role: replayRole, refused: []string{"replayed_ref"}, subject: replay, replayedRef: "feature/x"},
		{name: "a build with the rule for replays", role: replayRole, refused: []string{"purpose", "replayed_ref"}, subject: build},
		{name: "a replay with a rule with no purpose", role: "no-purpose", subject: replay, replayedRef: "main"},
		{name: "a model key", role: modelRole, subject: model},
		{name: "a model key of another provider", role: modelRole, refused: []string{"model_provider"}, subject: identity.Subject{Purpose: identity.PurposeAssistant, ModelProvider: "other"}},
		{name: "a build with the rule for a model key", role: modelRole, refused: []string{"purpose", "model_provider"}, subject: build},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			cluster := tc.cluster
			if cluster == "" {
				cluster = "core"
			}
			signer.Facts = fixedFacts{identity.Facts{Cluster: cluster, Subject: tc.subject, UpstreamTenant: tc.subject.Tenant, ReplayedRef: tc.replayedRef}}
			data, err := json.Marshal(identity.Request{})
			if err != nil {
				t.Fatal(err)
			}
			kind, path, other := bus.IdentityKindCell, docsPath, docsModelPath
			if tc.subject.Purpose == identity.PurposeAssistant {
				kind, path, other = bus.IdentityKindAssistant, docsModelPath, docsPath
			}
			reply, err := identity.DecodeReply(signer.Answer(bus.LedgerIdentitySubject(cluster, kind), data, time.Now()))
			if err != nil || reply.Reason != "" {
				t.Fatalf("no identity: %q, %v", reply.Reason, err)
			}
			token, seconds, refusal := engine.Login(t, tc.role, reply.Token.Raw())
			if len(tc.refused) > 0 {
				if !slices.ContainsFunc(tc.refused, func(claim string) bool { return strings.Contains(refusal, `"`+claim+`"`) }) {
					t.Errorf("the refusal %q names none of the claims %v", refusal, tc.refused)
				}
				return
			}
			if refusal != "" {
				t.Fatalf("the engine refuses the login: %s", refusal)
			}
			if seconds != 60 {
				t.Errorf("the token of the engine lives %d seconds, want 60", seconds)
			}
			if !engine.Reads(t, token, path) || engine.Reads(t, token, other) || engine.Reads(t, token, "kv/data/acme/other/registry") {
				t.Error("the token does not read exactly the paths of the policy")
			}
		})
	}
	if log.Len() != 0 {
		t.Errorf("the signer logs a good request: %s", log.String())
	}
}
