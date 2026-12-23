package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// undeclaredArg is an argument no tool declares.
const undeclaredArg = "notAnArgument"

// quotedArg is the form in which the schema validator names an argument.
func quotedArg(name string) string { return "'" + name + "'" }

// notAllowedText is the validator text for one undeclared argument.
func notAllowedText(name string) string {
	return "additional properties " + quotedArg(name) + " not allowed"
}

// TestEveryToolSchemaIsStrict pins that each tool publishes a root schema with
// additionalProperties false, and that the schema compiles. The validator skips
// a schema that does not compile, so such a tool would accept any argument.
func TestEveryToolSchemaIsStrict(t *testing.T) {
	for _, tool := range liveTools(t) {
		t.Run(tool.Name, func(t *testing.T) {
			var root struct {
				AdditionalProperties *bool `json:"additionalProperties"`
			}
			if err := json.Unmarshal(tool.InputSchema, &root); err != nil {
				t.Fatalf("decode input schema: %v", err)
			}
			if root.AdditionalProperties == nil || *root.AdditionalProperties {
				t.Fatalf("additionalProperties = %v, want false", root.AdditionalProperties)
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(tool.InputSchema))
			if err != nil {
				t.Fatalf("parse input schema: %v", err)
			}
			c := jsonschema.NewCompiler()
			url := "mem:///" + tool.Name + ".json"
			if err := c.AddResource(url, doc); err != nil {
				t.Fatalf("add input schema: %v", err)
			}
			if _, err := c.Compile(url); err != nil {
				t.Fatalf("compile input schema: %v", err)
			}
		})
	}
}

// TestLoopArgumentCheckMatchesServer pins that loop.CheckArguments refuses each
// call with the same text as the MCP server. The loop checks a call before it
// parks an approval, so a drift here would park calls the server refuses.
func TestLoopArgumentCheckMatchesServer(t *testing.T) {
	const prefix = "input schema validation failed: "
	for _, tool := range liveTools(t) {
		t.Run(tool.Name, func(t *testing.T) {
			var schema struct {
				Required []string `json:"required"`
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatalf("decode input schema: %v", err)
			}
			undeclared := placeholderArgs(t, tool.InputSchema)
			undeclared[undeclaredArg] = 1
			cases := []map[string]interface{}{undeclared}
			if len(schema.Required) > 0 {
				cases = append(cases, map[string]interface{}{})
			}
			for _, args := range cases {
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				tr := callToolAs(t, adminDeps(), mcpAdminClaims, tool.Name, args)
				if !tr.IsError {
					t.Fatalf("server accepted %s with %s", tool.Name, raw)
				}
				serverText := toolText(tr)
				local, ok := loop.CheckArguments(agent.ToolDef{Name: tool.Name, Schema: tool.InputSchema}, raw)
				if ok {
					t.Fatalf("CheckArguments accepted %s with %s; server said %q", tool.Name, raw, serverText)
				}
				if !strings.HasPrefix(serverText, prefix) || !strings.HasPrefix(local, prefix) {
					t.Fatalf("prefix differs: server %q, local %q", serverText, local)
				}
				if got, want := splitCauses(local), splitCauses(serverText); !slices.Equal(got, want) {
					t.Errorf("causes differ for %s with %s:\n local  %q\n server %q", tool.Name, raw, got, want)
				}
			}
		})
	}
}

// splitCauses returns the causes of one refusal after the prefix, sorted. The
// validator walks the argument map, so the order of several causes can change.
func splitCauses(text string) []string {
	const prefix = "input schema validation failed: "
	parts := strings.Split(strings.TrimPrefix(text, prefix), "; ")
	slices.Sort(parts)
	return parts
}

// TestMissingRequiredArgumentIsNamed pins that the refusal of a call without a
// required argument names the argument and differs from the refusal of an
// undeclared argument.
func TestMissingRequiredArgumentIsNamed(t *testing.T) {
	tr := callToolAs(t, adminDeps(), mcpAdminClaims, "get_run", map[string]interface{}{})
	if !tr.IsError {
		t.Fatalf("get_run accepted a call without run: %v", tr.Content)
	}
	text := toolText(tr)
	if !strings.Contains(text, "input schema validation failed: <root>: missing property "+quotedArg("run")) {
		t.Errorf("text = %q, want the documented refusal naming the missing argument run", text)
	}
	if strings.Contains(text, "not allowed") {
		t.Errorf("text = %q, want no undeclared-argument refusal", text)
	}
}

// schemaProp is the subset of a schema that the placeholder builder reads.
type schemaProp struct {
	Type       string                `json:"type"`
	Enum       []any                 `json:"enum"`
	Properties map[string]schemaProp `json:"properties"`
	Required   []string              `json:"required"`
	Items      *schemaProp           `json:"items"`
	MinItems   int                   `json:"minItems"`
}

// placeholder returns a value that passes the schema. An object holds only its
// required fields.
func (p schemaProp) placeholder() any {
	switch {
	case len(p.Enum) > 0:
		return p.Enum[0]
	case p.Type == "array":
		items := make([]any, p.MinItems)
		for i := range items {
			items[i] = p.Items.placeholder()
		}
		return items
	case p.Type == "object":
		fields := make(map[string]any, len(p.Required))
		for _, name := range p.Required {
			fields[name] = p.Properties[name].placeholder()
		}
		return fields
	case p.Type == "number" || p.Type == "integer":
		return 1
	case p.Type == "boolean":
		return false
	default:
		return "x"
	}
}

// placeholderArgs fills each required argument of a tool schema with a value of
// its declared type, so the call passes the required check and reaches the
// undeclared-argument refusal.
func placeholderArgs(t *testing.T, raw json.RawMessage) map[string]interface{} {
	t.Helper()
	var schema schemaProp
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode input schema: %v", err)
	}
	schema.Type = "object"
	return schema.placeholder().(map[string]any)
}

// TestEveryToolRefusesUndeclaredArgument pins that no tool runs a call that
// carries an argument its schema does not declare.
func TestEveryToolRefusesUndeclaredArgument(t *testing.T) {
	for _, tool := range liveTools(t) {
		t.Run(tool.Name, func(t *testing.T) {
			args := placeholderArgs(t, tool.InputSchema)
			args[undeclaredArg] = 1
			tr := callToolAs(t, adminDeps(), mcpAdminClaims, tool.Name, args)
			if !tr.IsError {
				t.Fatalf("%s accepted the undeclared argument: %v", tool.Name, tr.Content)
			}
			want := "input schema validation failed: <root>: " + notAllowedText(undeclaredArg)
			if !strings.Contains(toolText(tr), want) {
				t.Errorf("text = %q, want it to contain %q", toolText(tr), want)
			}
		})
	}
}

// TestEveryMutatingToolRefusesUndeclaredArgument pins that a refused mutating
// call publishes no activity event. TestEveryMutatingToolEmitsActivity proves
// the same arguments without the extra key write and emit one event.
func TestEveryMutatingToolRefusesUndeclaredArgument(t *testing.T) {
	for name, kind := range expectedToolKinds {
		if !kind.mutates() {
			continue
		}
		t.Run(name, func(t *testing.T) {
			sink := &recordingSink{}
			deps := guardEmitDeps(t, sink)
			args := guardArgsFor(name)
			args[undeclaredArg] = "x"
			tr := callToolAs(t, deps, guardClaims, name, args)
			if !tr.IsError {
				t.Fatalf("%s accepted the undeclared argument: %v", name, tr.Content)
			}
			if !strings.Contains(toolText(tr), quotedArg(undeclaredArg)) {
				t.Errorf("text = %q, want it to name %q", toolText(tr), undeclaredArg)
			}
			if len(sink.events) != 0 {
				t.Errorf("published %d events for a refused call, want 0", len(sink.events))
			}
		})
	}
}

// TestCreateJenkinsRoleBindingRefusesScopeArgument pins the case from the
// issue: a scope sent to create_jenkins_role_binding must not create a binding
// that applies to every controller.
func TestCreateJenkinsRoleBindingRefusesScopeArgument(t *testing.T) {
	deps := adminDeps()
	args := map[string]interface{}{
		"name":    "b1",
		"roleRef": "viewer",
		"subjects": []interface{}{
			map[string]interface{}{"kind": "User", "name": "alice"},
		},
		"scope": map[string]interface{}{"namespaces": []interface{}{"prod-a"}},
	}
	tr := callToolAs(t, deps, mcpAdminClaims, "create_jenkins_role_binding", args)
	if !tr.IsError {
		t.Fatalf("create_jenkins_role_binding accepted scope: %v", tr.Content)
	}
	if !strings.Contains(toolText(tr), notAllowedText("scope")) {
		t.Errorf("text = %q, want it to name scope", toolText(tr))
	}
	if _, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](context.Background(), deps.Store, "b1", ""); err == nil {
		t.Error("binding b1 exists after a refused call")
	}
}

// TestInProcessHostRefusesUndeclaredArgument pins the assistant path: the
// in-process host returns the refusal as a tool error and writes nothing.
func TestInProcessHostRefusesUndeclaredArgument(t *testing.T) {
	deps := adminDeps()
	host := NewInProcessHost(NewServer(deps), mcpAdminClaims)
	args := json.RawMessage(`{"name":"b2","roleRef":"viewer","subjects":[{"kind":"User","name":"alice"}],"scope":{"namespaces":["prod-a"]}}`)
	res, err := host.Call(context.Background(), "create_jenkins_role_binding", args)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !res.IsError {
		t.Fatalf("Call accepted scope: %q", res.Content)
	}
	if !strings.Contains(res.Content, notAllowedText("scope")) {
		t.Errorf("content = %q, want it to name scope", res.Content)
	}
	if _, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](context.Background(), deps.Store, "b2", ""); err == nil {
		t.Error("binding b2 exists after a refused call")
	}
}

// TestJenkinsRBACTools_RefuseMetadataArgs pins that a call that tries to set
// the federation label through a metadata argument is refused and writes
// nothing.
func TestJenkinsRBACTools_RefuseMetadataArgs(t *testing.T) {
	labels := map[string]interface{}{rbac.LabelFederatedFrom: "alpha"}
	subjects := []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}}

	t.Run("create_jenkins_role", func(t *testing.T) {
		deps := adminDeps()
		tr := callToolAs(t, deps, mcpAdminClaims, "create_jenkins_role", map[string]interface{}{
			"name": "r9", "permissions": []interface{}{"Overall/Read"}, "labels": labels,
		})
		if !tr.IsError || !strings.Contains(toolText(tr), notAllowedText("labels")) {
			t.Fatalf("want a refusal naming labels, got %v", tr.Content)
		}
		if _, err := crdstore.Get[v1alpha1.JenkinsRole](context.Background(), deps.Store, "r9", ""); err == nil {
			t.Error("role r9 exists after a refused call")
		}
	})

	t.Run("create_jenkins_role_binding", func(t *testing.T) {
		deps := adminDeps()
		tr := callToolAs(t, deps, mcpAdminClaims, "create_jenkins_role_binding", map[string]interface{}{
			"name": "b9", "roleRef": "viewer", "subjects": subjects, "labels": labels,
		})
		if !tr.IsError || !strings.Contains(toolText(tr), notAllowedText("labels")) {
			t.Fatalf("want a refusal naming labels, got %v", tr.Content)
		}
		if _, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](context.Background(), deps.Store, "b9", ""); err == nil {
			t.Error("binding b9 exists after a refused call")
		}
	})

	t.Run("update_jenkins_role", func(t *testing.T) {
		deps := adminDeps()
		store := deps.Store.(*crdstore.Fake)
		crdstore.MustSeed(store, &v1alpha1.JenkinsRole{ObjectMeta: metav1.ObjectMeta{Name: "r1"},
			Spec: v1alpha1.JenkinsRoleSpec{Description: "old"}})
		tr := callToolAs(t, deps, mcpAdminClaims, "update_jenkins_role", map[string]interface{}{
			"name": "r1", "description": "new", "labels": labels,
		})
		if !tr.IsError || !strings.Contains(toolText(tr), notAllowedText("labels")) {
			t.Fatalf("want a refusal naming labels, got %v", tr.Content)
		}
		got, err := crdstore.Get[v1alpha1.JenkinsRole](context.Background(), store, "r1", "")
		if err != nil {
			t.Fatal(err)
		}
		if got.Spec.Description != "old" || got.Labels[rbac.LabelFederatedFrom] != "" {
			t.Errorf("role changed after a refused call: description %q labels %v", got.Spec.Description, got.Labels)
		}
	})

	t.Run("update_jenkins_role_binding", func(t *testing.T) {
		deps := adminDeps()
		store := deps.Store.(*crdstore.Fake)
		crdstore.MustSeed(store, &v1alpha1.JenkinsRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "b1"},
			Spec: v1alpha1.JenkinsRoleBindingSpec{RoleRef: "viewer"}})
		tr := callToolAs(t, deps, mcpAdminClaims, "update_jenkins_role_binding", map[string]interface{}{
			"name": "b1", "roleRef": "admin", "labels": labels,
		})
		if !tr.IsError || !strings.Contains(toolText(tr), notAllowedText("labels")) {
			t.Fatalf("want a refusal naming labels, got %v", tr.Content)
		}
		got, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](context.Background(), store, "b1", "")
		if err != nil {
			t.Fatal(err)
		}
		if got.Spec.RoleRef != "viewer" {
			t.Errorf("roleRef = %q after a refused call, want viewer", got.Spec.RoleRef)
		}
	})
}
