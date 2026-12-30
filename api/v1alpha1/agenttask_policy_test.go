package v1alpha1_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/policy"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

// TestAgentTaskCRDMatchesPolicy keeps the AgentTask schema in step with the
// lists that it repeats: the unattended values, the platform events, the event
// names in the comment of events, and the concurrency maximum.
func TestAgentTaskCRDMatchesPolicy(t *testing.T) {
	crd := loadCRD(t, filepath.Join(crdDir, "varroa.dev_agenttasks.yaml"))
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]

	enum := spec.Properties["unattended"].Items.Schema.Enum
	got := make([]string, 0, len(enum))
	for _, v := range enum {
		var s string
		if err := json.Unmarshal(v.Raw, &s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	want := append([]string{v1alpha1.AgentTaskUnattendedPullRequest}, policy.UnattendedEligible...)
	if !slices.Equal(got, want) {
		t.Errorf("unattended enum = %v, want %v", got, want)
	}

	var names []string
	for _, name := range v1alpha1.TenantAgentTriggers() {
		if name != v1alpha1.TenantAgentTriggerManual {
			names = append(names, "'"+name+"'")
		}
	}
	list := "e in [" + strings.Join(names, ", ") + "]"
	found := false
	for _, r := range spec.Properties["triggers"].Items.Schema.XValidations {
		found = found || strings.Contains(r.Rule, list)
	}
	if !found {
		t.Errorf("no trigger rule holds the platform event list %q", list)
	}

	events := spec.Properties["triggers"].Items.Schema.Properties["events"].Description
	for _, name := range append(validate.ForgeEvents(), v1alpha1.TenantAgentTriggers()...) {
		if name != v1alpha1.TenantAgentTriggerManual && !strings.Contains(events, name) {
			t.Errorf("the comment of triggers.events does not name %s", name)
		}
	}

	limit := spec.Properties["limits"].Properties["concurrency"].Maximum
	if limit == nil || *limit != agent.MaxRunningSessions {
		t.Errorf("limits.concurrency maximum = %v, want %d", limit, agent.MaxRunningSessions)
	}
}

// TestAgentTaskFollowUpCauses checks the list of the automatic causes against the schema.
func TestAgentTaskFollowUpCauses(t *testing.T) {
	const file = "varroa.dev_agenttasks.yaml"
	h, fx := newHarness(t, filepath.Join(crdDir, file)), loadFixture(t, filepath.Join("testdata", "cel", file))
	for _, c := range []struct {
		name   string
		causes []interface{}
		want   bool
	}{
		{"build_failed", []interface{}{"build_failed"}, true},
		{"changes_requested", []interface{}{"changes_requested"}, true},
		{"conflict", []interface{}{"conflict"}, true},
		{"pipeline", []interface{}{"pipeline"}, true},
		{"all four causes", []interface{}{"build_failed", "changes_requested", "conflict", "pipeline"}, true},
		{"both causes", []interface{}{"build_failed", "changes_requested"}, true},
		{"all three causes", []interface{}{"build_failed", "changes_requested", "conflict"}, true},
		{"an empty list", []interface{}{}, false},
		{"an unknown cause", []interface{}{"request"}, false},
		{"a cause two times", []interface{}{"build_failed", "build_failed"}, false},
	} {
		obj := materialize(t, fx.Base, map[string]interface{}{"spec": map[string]interface{}{
			"workspace": map[string]interface{}{"repository": "https://git.example.com/o/r"},
			"outputs":   map[string]interface{}{"pullRequest": map[string]interface{}{"followUps": map[string]interface{}{"causes": c.causes}}},
		}})
		errs := apiservervalidation.ValidateCustomResource(nil, obj, h.sv)
		errs = append(errs, listtype.ValidateListSetsAndMaps(nil, h.s, obj)...)
		if got := len(errs) == 0; got != c.want {
			t.Errorf("%s: accepted = %v, want %v; errors %v", c.name, got, c.want, errs)
		}
	}
}

// TestAgentTaskPipelineJobs checks both ends of the list jobs against the schema. A CEL
// fixture holds no schema refusal. An entry with a * in another place is valid.
func TestAgentTaskPipelineJobs(t *testing.T) {
	const file = "varroa.dev_agenttasks.yaml"
	h, fx := newHarness(t, filepath.Join(crdDir, file)), loadFixture(t, filepath.Join("testdata", "cel", file))
	jobs := func(items int) []interface{} {
		out := make([]interface{}, items)
		for i := range out {
			out[i] = "app/main"
		}
		return out
	}
	for _, c := range []struct {
		name string
		jobs []interface{}
		want bool
	}{
		{"an empty list", jobs(0), true},
		{"32 jobs", jobs(32), true},
		{"33 jobs", jobs(33), false},
		{"a folder, and a * in the middle", []interface{}{"app/*", "deploy/*/prod"}, true},
		{"an empty entry", []interface{}{"app/main", ""}, false},
		{"a null entry", []interface{}{"app/main", nil}, false},
	} {
		obj := materialize(t, fx.Base, map[string]interface{}{"spec": map[string]interface{}{
			"triggers": []interface{}{map[string]interface{}{"type": "pipeline", "jobs": c.jobs}},
		}})
		errs := apiservervalidation.ValidateCustomResource(nil, obj, h.sv)
		if got := len(errs) == 0; got != c.want {
			t.Errorf("%s: accepted = %v, want %v; errors %v", c.name, got, c.want, errs)
		}
		if !c.want && (len(errs) != 1 || !strings.HasPrefix(errs[0].Field, "spec.triggers[0].jobs")) {
			t.Errorf("%s: errors %v, want one error on spec.triggers[0].jobs", c.name, errs)
		}
	}
}

// TestAgentTaskCommandLength checks both ends of the command list against the
// schema. The sandbox runtime refuses a command above 64 items, and the shim
// adds two.
func TestAgentTaskCommandLength(t *testing.T) {
	const file = "varroa.dev_agenttasks.yaml"
	h, fx := newHarness(t, filepath.Join(crdDir, file)), loadFixture(t, filepath.Join("testdata", "cel", file))
	for _, c := range []struct {
		items int
		want  bool
	}{{0, false}, {1, true}, {62, true}, {63, false}} {
		command := make([]interface{}, c.items)
		for i := range command {
			command[i] = "x"
		}
		obj := materialize(t, fx.Base, map[string]interface{}{"spec": map[string]interface{}{"command": command}})
		errs := apiservervalidation.ValidateCustomResource(nil, obj, h.sv)
		if got := len(errs) == 0; got != c.want {
			t.Errorf("command of %d items: accepted = %v, want %v; errors %v", c.items, got, c.want, errs)
		}
		if !c.want && (len(errs) != 1 || errs[0].Field != "spec.command") {
			t.Errorf("command of %d items: errors %v, want one error on spec.command", c.items, errs)
		}
	}
}

// TestAgentTaskTextLengths checks both ends of each length that the sandbox runtime
// bounds. A length counts characters, so the filler has two bytes.
func TestAgentTaskTextLengths(t *testing.T) {
	const file = "varroa.dev_agenttasks.yaml"
	h, fx := newHarness(t, filepath.Join(crdDir, file)), loadFixture(t, filepath.Join("testdata", "cel", file))
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, c := range []struct {
		field   string
		maximum int
		spec    func(length int) map[string]interface{}
	}{
		{"spec.image", 512, func(n int) map[string]interface{} {
			return map[string]interface{}{"image": strings.Repeat("é", n-len(digest)) + digest}
		}},
		{"spec.command[0]", 4096, func(n int) map[string]interface{} {
			return map[string]interface{}{"command": []interface{}{strings.Repeat("é", n)}}
		}},
		{"spec.env[0].value", 32768, func(n int) map[string]interface{} {
			return map[string]interface{}{"env": []interface{}{map[string]interface{}{"name": "LEVEL", "value": strings.Repeat("é", n)}}}
		}},
	} {
		for _, length := range []int{c.maximum, c.maximum + 1} {
			obj := materialize(t, fx.Base, map[string]interface{}{"spec": c.spec(length)})
			errs := apiservervalidation.ValidateCustomResource(nil, obj, h.sv)
			if length == c.maximum {
				if len(errs) != 0 {
					t.Errorf("%s of %d characters: errors %v, want none", c.field, length, errs)
				}
			} else if len(errs) != 1 || errs[0].Field != c.field {
				t.Errorf("%s of %d characters: %d errors, want one error on the field", c.field, length, len(errs))
			}
		}
	}
}

// TestAgentTaskReachHostPattern checks that the reach host pattern refuses
// a value that is not a DNS name, and accepts a leading wildcard label.
func TestAgentTaskReachHostPattern(t *testing.T) {
	crd := loadCRD(t, filepath.Join(crdDir, "varroa.dev_agenttasks.yaml"))
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	host := spec.Properties["reach"].Items.Schema.Properties["host"]
	re, err := regexp.Compile(host.Pattern)
	if err != nil {
		t.Fatalf("host pattern does not compile: %v", err)
	}
	for _, ok := range []string{"api.example.com", "*.example.com", "localhost"} {
		if !re.MatchString(ok) {
			t.Errorf("host %q refused, want accepted", ok)
		}
	}
	for _, bad := range []string{"https://example.com", "bad host", "example.com/path", "*example.com", "-bad.example.com", ""} {
		if re.MatchString(bad) {
			t.Errorf("host %q accepted, want refused", bad)
		}
	}
}

// TestSkillExamplesMatchCRD runs the spec of each task example in the Varroa skill
// through the schema and the CEL rules of the API server.
func TestSkillExamplesMatchCRD(t *testing.T) {
	text, err := os.ReadFile("../../skills/varroa/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, v := newCRDValidator(t, filepath.Join(crdDir, "varroa.dev_agenttasks.yaml"))
	checked := 0
	for _, m := range regexp.MustCompile("(?s)```json\n(.*?)```").FindAllSubmatch(text, -1) {
		var args struct {
			Tenant string                 `json:"tenant"`
			Name   string                 `json:"name"`
			Spec   map[string]interface{} `json:"spec"`
		}
		if err := utiljson.Unmarshal(m[1], &args); err != nil {
			t.Fatalf("an example is not valid JSON: %v", err)
		}
		if args.Spec == nil {
			continue
		}
		checked++
		args.Spec["tenantRef"] = map[string]interface{}{"name": args.Tenant}
		for _, problem := range v.validateCreate(map[string]interface{}{
			"apiVersion": "varroa.dev/v1alpha1", "kind": "AgentTask",
			"metadata": map[string]interface{}{"name": args.Name, "namespace": "payments"},
			"spec":     args.Spec,
		}) {
			t.Errorf("example %s: %s", args.Name, problem)
		}
	}
	if checked != 2 {
		t.Errorf("checked %d task examples, want 2", checked)
	}
}
