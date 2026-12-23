// Command gen-agenttask-schema writes the JSON Schema that the MCP tools
// create_agent_task and update_agent_task show for their spec argument. The
// AgentTask CRD is the only source, so the two shapes cannot differ.
//
// Run it through make generate-crds, which passes both paths.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// omitted names the one spec field that the schema leaves out. The tools set it
// from their tenant argument.
const omitted = "tenantRef"

// argumentText opens the description of the spec argument.
const argumentText = "The AgentTask spec. Leave tenantRef out, because the tool sets it from the tenant argument."

// maxPattern is the length of the longest pattern in the schema. Each client
// reads the schema in each session. The description of a field states a longer
// pattern in words, and the write route checks the value.
const maxPattern = 64

func main() {
	crd := flag.String("crd", "", "path of the AgentTask CRD")
	out := flag.String("out", "", "path of the schema file")
	flag.Parse()
	if *crd == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "gen-agenttask-schema: -crd and -out are required")
		os.Exit(2)
	}
	if err := run(*crd, *out); err != nil {
		fmt.Fprintln(os.Stderr, "gen-agenttask-schema:", err)
		os.Exit(1)
	}
}

func run(crd, out string) error {
	raw, err := os.ReadFile(crd)
	if err != nil {
		return err
	}
	schema, err := specSchema(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", crd, err)
	}
	return os.WriteFile(out, schema, 0o644)
}

// specSchema returns the schema of the spec of a CRD manifest as indented JSON.
func specSchema(manifest []byte) ([]byte, error) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(manifest, &crd); err != nil {
		return nil, err
	}
	if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Schema == nil {
		return nil, errors.New("the CRD must have one version with a schema")
	}
	spec, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	if !ok {
		return nil, errors.New("the CRD has no spec")
	}
	if _, ok := spec.Properties[omitted]; !ok {
		return nil, fmt.Errorf("the spec has no field %s", omitted)
	}
	delete(spec.Properties, omitted)
	spec.Required = slices.DeleteFunc(spec.Required, func(name string) bool { return name == omitted })
	spec.Description = argumentText
	node, err := convert("spec", spec)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(node); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// convert returns the plain JSON Schema of one CRD node. It keeps the keywords
// that each MCP client reads. It fails on a node that it cannot state in them, so
// a new kind of field needs a decision here.
func convert(path string, p apiextensionsv1.JSONSchemaProps) (map[string]any, error) {
	if len(p.OneOf)+len(p.AllOf) > 0 || p.Not != nil || p.AdditionalProperties != nil || p.Nullable ||
		p.XEmbeddedResource || p.XPreserveUnknownFields != nil || (len(p.AnyOf) > 0 && !p.XIntOrString) {
		return nil, fmt.Errorf("%s: the CRD node has a keyword that the tool schema does not support", path)
	}
	out := map[string]any{"type": p.Type}
	if p.XIntOrString {
		// A quantity is text for a client, and its description holds an example.
		out["type"] = "string"
	}
	if out["type"] == "" {
		return nil, fmt.Errorf("%s: the CRD node has no type", path)
	}
	if text := describe(p); text != "" {
		out["description"] = text
	}
	if p.Pattern != "" && len(p.Pattern) <= maxPattern {
		out["pattern"] = p.Pattern
	}
	if len(p.Enum) > 0 {
		out["enum"] = p.Enum
	}
	if p.Default != nil {
		out["default"] = p.Default
	}
	for key, v := range map[string]*int64{
		"minLength": p.MinLength, "maxLength": p.MaxLength, "minItems": p.MinItems, "maxItems": p.MaxItems,
	} {
		if v != nil {
			out[key] = *v
		}
	}
	for key, v := range map[string]*float64{"minimum": p.Minimum, "maximum": p.Maximum} {
		if v != nil {
			out[key] = *v
		}
	}
	if p.Items != nil {
		if p.Items.Schema == nil {
			return nil, fmt.Errorf("%s: the CRD node has no item schema", path)
		}
		item := *p.Items.Schema
		// The text of the item type repeats the text of the list. Only its rules are new.
		item.Description = ""
		node, err := convert(path+"[]", item)
		if err != nil {
			return nil, err
		}
		out["items"] = node
	}
	if p.Type != "object" {
		return out, nil
	}
	props := make(map[string]any, len(p.Properties))
	for name, child := range p.Properties {
		if strings.TrimSpace(child.Description) == "" {
			return nil, fmt.Errorf("%s.%s: the Go field has no comment", path, name)
		}
		node, err := convert(path+"."+name, child)
		if err != nil {
			return nil, err
		}
		props[name] = node
	}
	out["properties"], out["additionalProperties"] = props, false
	if len(p.Required) > 0 {
		out["required"] = p.Required
	}
	return out, nil
}

// describe joins the comment of a field with the message of each CEL rule on it.
// A client cannot evaluate a CEL rule, so it gets the message as text.
func describe(p apiextensionsv1.JSONSchemaProps) string {
	text := strings.Join(strings.Fields(p.Description), " ")
	if len(p.XValidations) == 0 {
		return text
	}
	messages := make([]string, 0, len(p.XValidations))
	for _, r := range p.XValidations {
		messages = append(messages, r.Message)
	}
	label := "Rule: "
	if len(messages) > 1 {
		label = "Rules: "
	}
	return strings.TrimSpace(text + " " + label + strings.Join(messages, "; ") + ".")
}
