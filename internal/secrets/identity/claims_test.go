package identity

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// branchBuild is the first row of the matrix.
func branchBuild() Facts {
	return Facts{Cluster: "core", UpstreamTenant: "payments", Subject: Subject{
		Purpose: PurposeBuild, Tenant: "payments", ItemPath: "payments/deploy/main", Job: "deploy",
		RefType: RefBranch, Ref: "main", Fork: "false", Repository: "https://git.example.org/acme/app.git",
		Script: ScriptRepository, RunID: "0197a1b2-0000-7000-8000-000000000001",
		// No row names these two for a run, so they never become a claim.
		Task: "fix", ModelProvider: "local",
	}}
}

// claimMap returns the claims as an engine sees them, with no claim that the
// signer fills.
func claimMap(t *testing.T, f Facts) map[string]string {
	t.Helper()
	c, err := BuildClaims(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for name, v := range all {
		if slices.Contains([]string{"iss", "aud", "iat", "nbf", "exp", "jti"}, name) {
			continue
		}
		text, ok := v.(string)
		if !ok || text == "" {
			t.Errorf("the claim %s is empty or no string", name)
		}
		out[name] = text
	}
	return out
}

func TestClaimMatrix(t *testing.T) {
	const repo, run = "https://git.example.org/acme/app.git", "0197a1b2-0000-7000-8000-000000000001"
	change := func(edit func(*Facts)) Facts {
		f := branchBuild()
		edit(&f)
		return f
	}
	noRef := func(f *Facts) { f.Subject.Ref, f.Subject.RefType, f.Subject.Fork = "", "", "" }
	replay := func(f *Facts) {
		f.Subject.Purpose, f.Subject.Script = PurposeReplay, ScriptReplaced
		f.Subject.Ref, f.Subject.RefType = "", ""
	}
	cases := []struct {
		name  string
		facts Facts
		want  map[string]string
	}{
		{"build of a branch", branchBuild(), map[string]string{
			"tenant": "payments", "job": "deploy", "ref_type": "branch", "ref": "main", "fork": "false",
			"repository": repo, "script": "repository", "run_id": run, "upstream_tenant": "payments", "purpose": "build",
			"sub": "cluster:core:tenant:payments:fork:false:purpose:build:job:deploy:ref_type:branch:ref:main",
		}},
		{"build of another job", change(func(f *Facts) { noRef(f); f.Subject.Script = ScriptJob; f.Subject.Repository = "" }), map[string]string{
			"tenant": "payments", "job": "deploy", "script": "job", "run_id": run, "upstream_tenant": "payments", "purpose": "build",
			"sub": "cluster:core:tenant:payments:purpose:build:job:deploy",
		}},
		{"replay of a branch", change(func(f *Facts) { replay(f); f.ReplayedRef = "main" }), map[string]string{
			"tenant": "payments", "job": "deploy", "replayed_ref": "main", "fork": "false", "repository": repo,
			"script": "replaced", "run_id": run, "upstream_tenant": "payments", "purpose": "replay",
			"sub": "cluster:core:tenant:payments:fork:false:purpose:replay:job:deploy:replayed:main",
		}},
		{"replay of another job", change(replay), map[string]string{
			"tenant": "payments", "job": "deploy", "repository": repo,
			"script": "replaced", "run_id": run, "upstream_tenant": "payments", "purpose": "replay",
			"sub": "cluster:core:tenant:payments:purpose:replay:job:deploy",
		}},
		{"branch item", change(func(f *Facts) { f.Subject.Purpose = PurposeJob }), map[string]string{
			"tenant": "payments", "job": "deploy", "ref_type": "branch", "ref": "main", "fork": "false",
			"repository": repo, "purpose": "job",
			"sub": "cluster:core:tenant:payments:fork:false:purpose:job:job:deploy:ref_type:branch:ref:main",
		}},
		{"another item", change(func(f *Facts) { noRef(f); f.Subject.Purpose = PurposeJob }), map[string]string{
			"tenant": "payments", "job": "deploy", "repository": repo, "purpose": "job",
			"sub": "cluster:core:tenant:payments:purpose:job:job:deploy",
		}},
		{"project", change(func(f *Facts) { f.Subject.Purpose = PurposeProject }), map[string]string{
			"tenant": "payments", "job": "deploy", "repository": repo, "purpose": "project",
			"sub": "cluster:core:tenant:payments:purpose:project:job:deploy",
		}},
		{"forge", change(func(f *Facts) { f.Subject.Purpose = PurposeForge }), map[string]string{
			"tenant": "payments", "purpose": "forge",
			"sub": "cluster:core:tenant:payments:purpose:forge",
		}},
		{"agent task", change(func(f *Facts) { f.Subject.Purpose = PurposeAgentTask }), map[string]string{
			"tenant": "payments", "task": "fix", "fork": "false", "purpose": "agent_task",
			"sub": "cluster:core:tenant:payments:fork:false:purpose:agent_task:task:fix",
		}},
		{"assistant", change(func(f *Facts) { f.Subject.Purpose = PurposeAssistant }), map[string]string{
			"model_provider": "local", "purpose": "assistant",
			"sub": "cluster:core:purpose:assistant:model_provider:local",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.want["cluster"] = "core"
			if got := claimMap(t, tc.facts); !maps.Equal(got, tc.want) {
				t.Errorf("claims\n got %v\nwant %v", got, tc.want)
			}
		})
	}
}

// TestReplayOfAnItem is the lookup with no known run. It names no run.
func TestReplayOfAnItem(t *testing.T) {
	f := Facts{Cluster: "core", ReplayedRef: "main", Subject: Subject{
		Purpose: PurposeReplay, Tenant: "payments", Job: "deploy", Fork: "false", Script: ScriptReplaced,
	}}
	got := claimMap(t, f)
	for _, name := range []string{"run_id", "upstream_tenant", "ref", "ref_type"} {
		if _, ok := got[name]; ok {
			t.Errorf("the identity holds %s", name)
		}
	}
	if got["replayed_ref"] != "main" || got["script"] != ScriptReplaced {
		t.Errorf("claims %v", got)
	}
}

func TestForkClaim(t *testing.T) {
	f := branchBuild()
	f.Subject.RefType, f.Subject.Ref, f.Subject.Fork = RefChangeRequest, "PR-7", "true"
	if got := claimMap(t, f); got["fork"] != "true" {
		t.Errorf("fork is %q, want the text true", got["fork"])
	}
	f.Subject.Fork = ""
	if _, err := BuildClaims(f); err == nil {
		t.Error("a build of a ref with no fork value has an identity")
	}
}

func TestSubCannotBeImitated(t *testing.T) {
	f := branchBuild()
	f.Subject.RefType, f.Subject.Ref, f.Subject.Fork = RefChangeRequest, "x-fork-false-ref-main", "true"
	const want = "cluster:core:tenant:payments:fork:true:purpose:build:"
	if got := claimMap(t, f)["sub"]; !strings.HasPrefix(got, want) {
		t.Errorf("sub %q does not start with %q", got, want)
	}
	f = branchBuild()
	f.Subject.Job = "deploy:ref_type:branch"
	if _, err := BuildClaims(f); err == nil {
		t.Error("a job with a colon has an identity")
	}
}

func TestLongSubKeepsPurpose(t *testing.T) {
	const prefix = "cluster:core:tenant:payments:fork:false:purpose:build:"
	subs := map[string]bool{}
	for _, ref := range []string{strings.Repeat("a", 300), strings.Repeat("a", 299) + "b", strings.Repeat("ü", 150), "x" + strings.Repeat("ü", 150)} {
		f := branchBuild()
		f.Subject.Ref = ref
		sub := claimMap(t, f)["sub"]
		if len(sub) > MaxSubBytes || !utf8.ValidString(sub) || !strings.HasPrefix(sub, prefix) || subs[sub] {
			t.Errorf("sub %q has %d bytes", sub, len(sub))
		}
		if i := strings.LastIndex(sub, "~"); i < 0 || len(sub)-i-1 != 64 {
			t.Errorf("sub %q does not end with a hash", sub)
		}
		subs[sub] = true
	}

	// The longest names of Kubernetes, up to the purpose.
	long := strings.Repeat("n", 63)
	f := branchBuild()
	f.Cluster, f.Subject.Tenant, f.Subject.Ref = long, long, strings.Repeat("a", 300)
	if sub := claimMap(t, f)["sub"]; !strings.Contains(sub, ":purpose:build:") {
		t.Errorf("the cut reaches the purpose: %q", sub)
	}
}

func TestShortSubIsDistinct(t *testing.T) {
	// The job name is long, so the hash of its sub is inside the job of the
	// second identity.
	long := Facts{Cluster: "core", Subject: Subject{Purpose: PurposeJob, Tenant: "payments", Job: strings.Repeat("a", 300)}}
	first := claimMap(t, long)["sub"]
	_, job, _ := strings.Cut(first, ":purpose:job:job:")
	forged := long
	forged.Subject.Job = job
	second := claimMap(t, forged)["sub"]
	if second == first || len(second) > MaxSubBytes || !strings.Contains(second, ":purpose:job:job:") {
		t.Errorf("the two jobs have the subs %q and %q", first, second)
	}

	for cut := longSubPrefix - utf8.UTFMax + 1; cut <= longSubPrefix; cut++ {
		short := strings.Repeat("x", cut) + "~" + strings.Repeat("0f", 32)
		if shortSub(short) == short {
			t.Errorf("a text with the form of a short sub stays, with %d bytes before the hash", cut)
		}
	}
	for _, other := range []string{
		strings.Repeat("x", longSubPrefix) + "~" + strings.Repeat("0G", 32),
		strings.Repeat("x", longSubPrefix) + "-" + strings.Repeat("0f", 32),
		"x~" + strings.Repeat("0f", 32), strings.Repeat("x", MaxSubBytes), "",
	} {
		if shortSub(other) != other {
			t.Errorf("the sub %q changes", other)
		}
	}
}

func TestClaimsRefuseBadStrings(t *testing.T) {
	for name, ref := range map[string]string{
		"long": strings.Repeat("a", MaxRequestString+1), "not UTF-8": "a\xff", "control": "a\nb", "NUL": "a\x00",
	} {
		f := branchBuild()
		f.Subject.Ref = ref
		if _, err := BuildClaims(f); err == nil || strings.Contains(err.Error(), ref) {
			t.Errorf("%s: error %v, want one with no value", name, err)
		}
	}
	for name, edit := range map[string]func(*Facts){
		"no tenant":               func(f *Facts) { f.Subject.Tenant = "" },
		"no cluster":              func(f *Facts) { f.Cluster = "" },
		"no upstream tenant":      func(f *Facts) { f.UpstreamTenant = "" },
		"no run":                  func(f *Facts) { f.Subject.RunID = "" },
		"a ref with no type":      func(f *Facts) { f.Subject.RefType = "" },
		"another fork text":       func(f *Facts) { f.Subject.Fork = "TRUE" },
		"another type of the ref": func(f *Facts) { f.Subject.RefType = "commit" },
		"a replaced script":       func(f *Facts) { f.Subject.Script = ScriptReplaced },
		"another purpose":         func(f *Facts) { f.Subject.Purpose = "admin" },
	} {
		f := branchBuild()
		edit(&f)
		if _, err := BuildClaims(f); err == nil {
			t.Errorf("%s: the facts have an identity", name)
		}
	}
}
