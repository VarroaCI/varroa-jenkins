package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// identityRulesPage holds the policy and the roles that the test gives to the
// engines, so an example that an engine refuses fails the test.
const identityRulesPage = "../../docs/operations/secrets-engine.md"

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
	if len(policies) != 1 || len(roles) != 2 {
		t.Fatalf("the page has %d policies and %d roles, want 1 and 2", len(policies), len(roles))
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
func TestIdentityRules(t *testing.T) {
	list := os.Getenv("VARROA_TEST_ENGINES")
	if list == "" {
		t.Skip("VARROA_TEST_ENGINES is empty; run make test-secrets-engine")
	}
	for _, entry := range strings.Split(list, ",") {
		name, address, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("an entry has no address: %q", entry)
		}
		t.Run(name, func(t *testing.T) { runIdentityRules(t, address) })
	}
}

func runIdentityRules(t *testing.T, address string) {
	var log bytes.Buffer
	signer := testSigner(t, &countedFacts{}, &log)
	signer.Now = time.Now
	public := signer.Keys.PublicKeys()
	trusted := make([]string, 0, len(public))
	for _, k := range public {
		trusted = append(trusted, k.PEM)
	}
	engine := secretstest.NewEngineAdmin(t, address, trusted)

	const path = "kv/data/acme/app/registry"
	engine.Do(t, http.MethodPost, "sys/mounts/kv", map[string]any{"type": "kv", "options": map[string]any{"version": "2"}}, nil)
	for _, p := range []string{path, "kv/data/acme/other/registry"} {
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

	build := identity.Subject{
		Purpose: identity.PurposeBuild, Tenant: "acme", ItemPath: "acme/app/main", Job: "app",
		RefType: identity.RefBranch, Ref: "main", Fork: "false", Script: identity.ScriptRepository, RunID: "run-1",
	}
	with := func(change func(*identity.Subject)) identity.Subject { s := build; change(&s); return s }
	replay := with(func(s *identity.Subject) {
		s.Purpose, s.Script, s.Ref, s.RefType = identity.PurposeReplay, identity.ScriptReplaced, "", ""
	})
	const buildRole, replayRole = "acme-app-main", "acme-app-replay"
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
			reply, err := identity.DecodeReply(signer.Answer(bus.LedgerIdentitySubject(cluster, bus.IdentityKindCell), data, time.Now()))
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
			if !engine.Reads(t, token, path) || engine.Reads(t, token, "kv/data/acme/other/registry") {
				t.Error("the token does not read exactly the paths of the policy")
			}
		})
	}
	if log.Len() != 0 {
		t.Errorf("the signer logs a good request: %s", log.String())
	}
}
