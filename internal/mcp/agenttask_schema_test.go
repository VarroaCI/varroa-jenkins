package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

// agentTaskSpecCap bounds the schema of one spec argument. Each client loads the
// tool list in each session.
const agentTaskSpecCap = 10240

// listedTools returns the raw input schema of each tool of a server.
func listedTools(t *testing.T, deps *api.Dependencies) map[string]json.RawMessage {
	t.Helper()
	resp := mcpRequest(t, NewHandler(deps), "tools/list", nil, nil)
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &listed); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]json.RawMessage, len(listed.Tools))
	for _, tool := range listed.Tools {
		out[tool.Name] = tool.InputSchema
	}
	return out
}

// servedSpecSchema returns the schema of the argument spec as a client gets it.
func servedSpecSchema(t *testing.T, tool string) json.RawMessage {
	t.Helper()
	deps := newTestDeps()
	deps.AgentTasks = true
	var input struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(listedTools(t, deps)[tool], &input); err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if !slices.Contains(input.Required, "spec") {
		t.Errorf("%s does not require spec", tool)
	}
	return input.Properties["spec"]
}

// schemaPaths adds the path of each property below node to out.
func schemaPaths(node map[string]any, path string, out map[string]bool) {
	if props, ok := node["properties"].(map[string]any); ok {
		for name, child := range props {
			out[path+"."+name] = true
			schemaPaths(child.(map[string]any), path+"."+name, out)
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		schemaPaths(items, path+"[]", out)
	}
}

// TestAgentTaskSpecSchemaMatchesCRD compares the fields that a client sees with
// the fields that the API server accepts, in both directions.
func TestAgentTaskSpecSchemaMatchesCRD(t *testing.T) {
	raw, err := os.ReadFile("../../charts/varroa/crds/varroa.dev_agenttasks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties map[string]map[string]any `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	schemaPaths(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"], "spec", want)
	if !want["spec.tenantRef.name"] || !want["spec.reach[].credential.secretRef.key"] {
		t.Fatalf("the walk of the CRD missed a field: %v", want)
	}
	// The tools set tenantRef from their tenant argument.
	delete(want, "spec.tenantRef")
	delete(want, "spec.tenantRef.name")

	for _, tool := range []string{"create_agent_task", "update_agent_task"} {
		var served map[string]any
		if err := json.Unmarshal(servedSpecSchema(t, tool), &served); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		got := map[string]bool{}
		schemaPaths(served, "spec", got)
		for path := range want {
			if !got[path] {
				t.Errorf("%s: the schema lacks the CRD field %s; run: make generate-crds", tool, path)
			}
		}
		for path := range got {
			if !want[path] {
				t.Errorf("%s: the schema has the field %s, which is not in the CRD", tool, path)
			}
		}
	}
}

// TestAgentTaskSpecSchemaIsPlain keeps the schema readable for a client that
// supports only the basic JSON Schema keywords.
func TestAgentTaskSpecSchemaIsPlain(t *testing.T) {
	allowed := []string{
		"type", "description", "properties", "required", "additionalProperties", "items", "enum", "default",
		"pattern", "minLength", "maxLength", "minItems", "maxItems", "minimum", "maximum",
	}
	types := []any{"object", "array", "string", "integer", "boolean"}
	var walk func(path string, node map[string]any)
	walk = func(path string, node map[string]any) {
		for key := range node {
			if !slices.Contains(allowed, key) {
				t.Errorf("%s has the keyword %s", path, key)
			}
		}
		if !slices.Contains(types, node["type"]) {
			t.Errorf("%s has the type %v", path, node["type"])
		}
		if node["type"] == "object" && node["additionalProperties"] != false {
			t.Errorf("%s accepts an unknown field", path)
		}
		props, _ := node["properties"].(map[string]any)
		for name, child := range props {
			c := child.(map[string]any)
			if text, _ := c["description"].(string); text == "" || strings.Contains(text, "\n") {
				t.Errorf("%s.%s needs a description of one line, got %q", path, name, text)
			}
			walk(path+"."+name, c)
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(path+"[]", items)
		}
	}
	raw := servedSpecSchema(t, "create_agent_task")
	if len(raw) > agentTaskSpecCap {
		t.Errorf("the schema has %d bytes, above the cap of %d", len(raw), agentTaskSpecCap)
	}
	var served map[string]any
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	walk("spec", served)
	if got := fmt.Sprint(served["required"]); got != "[command image]" {
		t.Errorf("required = %s, want [command image]", got)
	}
}

// TestAgentTaskSpecSchemaChecksCalls proves that the server refuses a wrong
// nested value before the handler runs, and names its place.
func TestAgentTaskSpecSchemaChecksCalls(t *testing.T) {
	deps, relay, _ := agentTaskWriteDeps()
	for name, tc := range map[string]struct {
		edit func(spec map[string]any)
		text string
	}{
		"unknown nested field": {func(s map[string]any) { s["limits"] = map[string]any{"cpus": "1"} }, "/spec/limits"},
		"quantity as a number": {func(s map[string]any) { s["limits"] = map[string]any{"cpu": 1} }, "/spec/limits/cpu"},
		"unknown enum value":   {func(s map[string]any) { s["dataSharing"] = "all" }, "/spec/dataSharing"},
		"tenantRef":            {func(s map[string]any) { s["tenantRef"] = map[string]any{"name": "team-a"} }, "tenantRef"},
		"no command":           {func(s map[string]any) { delete(s, "command") }, "command"},
	} {
		spec := agentTaskSpecArg()
		tc.edit(spec)
		tr := callPipelineTool(t, deps, "create_agent_task", map[string]any{"tenant": "team-a", "name": "fresh", "namespace": "ns-a", "spec": spec})
		if !tr.IsError || !strings.Contains(toolText(tr), tc.text) {
			t.Errorf("%s = %s, want %q", name, toolText(tr), tc.text)
		}
	}
	if relay.writes() != 0 {
		t.Errorf("a refused call wrote: %+v", relay)
	}
}

// TestAgentTaskSpecRoundTrip sends the spec that get_agent_task answers back
// through update_agent_task. The schema must accept each form that Varroa writes.
func TestAgentTaskSpecRoundTrip(t *testing.T) {
	image := "registry.example.com/agent@sha256:" + strings.Repeat("a", 64)
	ref := v1alpha1.AgentTaskTenantRef{Name: "team-a"}
	minimal := v1alpha1.AgentTaskSpec{TenantRef: ref, Image: image, Command: []string{"run"}}
	var full v1alpha1.AgentTaskSpec
	if err := json.Unmarshal([]byte(`{
		"enabled": false, "goal": "review", "model": "m", "dataSharing": "logs",
		"env": [{"name": "A", "value": "b"}],
		"workspace": {"repository": "https://git.example.com/a/b", "ref": "main"},
		"reach": [{"host": "api.example.com", "scheme": "https", "port": 443, "env": "KEY", "allowForks": true,
			"credential": {"secretRef": {"name": "s", "key": "k"}, "header": "X-Key", "prefix": ""}}],
		"outputs": {"notes": true, "webhook": true, "review": true, "pullRequest": {"followUps": {"causes": ["pipeline"]}},
			"issues": {"forge": "gitea", "repo": "https://git.example.com/a/b", "labels": ["x"]}},
		"triggers": [{"type": "cron", "schedule": "0 6 * * 1", "timeZone": "UTC"},
			{"type": "platform", "events": ["run.failed"], "debounce": "30m"},
			{"type": "pipeline", "jobs": ["app/main", "deploy/*"]}],
		"limits": {"timeout": "1h", "cpu": "500m", "memory": "1Gi", "runsPerDay": 5, "concurrency": 2, "concurrencyPolicy": "Replace"},
		"unattended": ["pull_request"]
	}`), &full); err != nil {
		t.Fatal(err)
	}
	full.TenantRef, full.Image, full.Command = ref, image, []string{"run"}

	for name, spec := range map[string]v1alpha1.AgentTaskSpec{"minimal": minimal, "full": full} {
		deps, relay, _ := agentTaskWriteDeps()
		reader := agentTaskDeps("read")
		source := reader.AgentTaskSource.(fakeTaskSource)
		for i := range source.in.Tasks {
			source.in.Tasks[i].Spec = spec
		}
		deps.AgentTaskSource, reader.AgentTaskSource = source, source
		read := callPipelineTool(t, reader, "get_agent_task", map[string]any{"tenant": "team-a", "task": "triage"})
		var got struct {
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal(read.StructuredContent, &got); err != nil || got.Spec == nil {
			t.Fatalf("%s: get_agent_task = %s, %v", name, toolText(read), err)
		}
		delete(got.Spec, "tenantRef")
		tr := callPipelineTool(t, deps, "update_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "spec": got.Spec})
		if tr.IsError || len(relay.applies) != 1 {
			t.Errorf("%s: update_agent_task refuses the spec that get_agent_task answers: %s", name, toolText(tr))
		}
	}
}
