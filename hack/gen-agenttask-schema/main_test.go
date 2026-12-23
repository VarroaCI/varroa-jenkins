package main

import (
	"os"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const crdFile = "../../charts/varroa/crds/varroa.dev_agenttasks.yaml"

func TestSchemaFileIsCurrent(t *testing.T) {
	manifest, err := os.ReadFile(crdFile)
	if err != nil {
		t.Fatal(err)
	}
	want, err := specSchema(manifest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../internal/mcp/agenttask_spec.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("internal/mcp/agenttask_spec.schema.json is stale; run: make generate-crds")
	}
}

// TestConvertRefusesAnUnknownNode covers the nodes that the schema cannot state.
// The generator must fail on them, because a silent loss would hide a rule.
func TestConvertRefusesAnUnknownNode(t *testing.T) {
	yes := true
	object := func(p apiextensionsv1.JSONSchemaProps) apiextensionsv1.JSONSchemaProps {
		return apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"f": p}}
	}
	for name, tc := range map[string]struct {
		node apiextensionsv1.JSONSchemaProps
		text string
	}{
		"map": {object(apiextensionsv1.JSONSchemaProps{
			Description: "F is a map.", Type: "object", AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{Allows: true},
		}), "spec.f: the CRD node has a keyword"},
		"free form": {object(apiextensionsv1.JSONSchemaProps{
			Description: "F is free.", Type: "object", XPreserveUnknownFields: &yes,
		}), "spec.f: the CRD node has a keyword"},
		"no type":    {object(apiextensionsv1.JSONSchemaProps{Description: "F is unknown."}), "spec.f: the CRD node has no type"},
		"no comment": {object(apiextensionsv1.JSONSchemaProps{Type: "string"}), "spec.f: the Go field has no comment"},
	} {
		if _, err := convert("spec", tc.node); err == nil || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.text)
		}
	}
}
