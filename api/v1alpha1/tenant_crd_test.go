package v1alpha1_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// TestTenantSchemaRefusesEmptyNamespaces runs the generated Tenant schema over
// a Tenant with one and with no namespace. The Tenant reconciler copies the
// namespaces into the scope of the tenant binding, so an empty list would
// store a binding with no scope part.
func TestTenantSchemaRefusesEmptyNamespaces(t *testing.T) {
	crd := loadCRD(t, filepath.Join(crdDir, "varroa.dev_tenants.yaml"))
	sv, _, err := apiservervalidation.NewSchemaValidator(internalSchema(t, crd))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		namespaces []interface{}
		want       string // substring of the refused field; "" = accepted
	}{
		{name: "one namespace accepted", namespaces: []interface{}{"tenant-a"}},
		{name: "empty namespaces list refused", namespaces: []interface{}{}, want: "spec.namespaces"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]interface{}{
				"apiVersion": "varroa.dev/v1alpha1",
				"kind":       "Tenant",
				"metadata":   map[string]interface{}{"name": "tenant-a"},
				"spec":       map[string]interface{}{"namespaces": tc.namespaces},
			}
			errs := apiservervalidation.ValidateCustomResource(nil, obj, sv)
			if tc.want == "" {
				if len(errs) > 0 {
					t.Fatalf("expected accept, got %v", errs)
				}
				return
			}
			for _, e := range errs {
				if strings.Contains(e.Field, tc.want) {
					return
				}
			}
			t.Fatalf("expected refusal at a field containing %q, got %v", tc.want, errs)
		})
	}
}

// TestTenantSchemaChecksServiceAccounts runs the generated Tenant schema over
// the serviceAccounts list. The apiserver checks the item rules and the
// bounds through the schema validator; the list-set rule is checked by the
// list type validator, which the apiserver also runs on each write.
func TestTenantSchemaChecksServiceAccounts(t *testing.T) {
	crd := loadCRD(t, filepath.Join(crdDir, "varroa.dev_tenants.yaml"))
	props := internalSchema(t, crd)
	sv, _, err := apiservervalidation.NewSchemaValidator(props)
	if err != nil {
		t.Fatal(err)
	}
	names := func(n int) []interface{} {
		out := make([]interface{}, n)
		for i := range out {
			out[i] = fmt.Sprintf("sa-%02d", i)
		}
		return out
	}
	cases := []struct {
		name  string
		names []interface{}
		want  string // substring of the refused message; "" = accepted
	}{
		{name: "one name accepted", names: []interface{}{"deployer"}},
		{name: "the name default accepted", names: []interface{}{"default"}},
		{name: "sixteen names accepted", names: names(16)},
		{name: "seventeen names refused", names: names(17), want: "Too many"},
		{name: "duplicate name refused", names: []interface{}{"deployer", "deployer"}, want: "Duplicate value"},
		{name: "upper case name refused", names: []interface{}{"Deployer"}, want: "should match"},
		{name: "empty name refused", names: []interface{}{""}, want: "should be at least 1 chars long"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]interface{}{
				"apiVersion": "varroa.dev/v1alpha1",
				"kind":       "Tenant",
				"metadata":   map[string]interface{}{"name": "payments"},
				"spec": map[string]interface{}{
					"namespaces": []interface{}{"payments"},
					"pipelines": map[string]interface{}{
						"profile":         "lts",
						"agentNamespace":  "payments",
						"serviceAccounts": tc.names,
					},
				},
			}
			errs := apiservervalidation.ValidateCustomResource(nil, obj, sv)
			errs = append(errs, listtype.ValidateListSetsAndMaps(field.NewPath(""), structural(t, props), obj)...)
			if tc.want == "" {
				if len(errs) > 0 {
					t.Fatalf("expected accept, got %v", errs)
				}
				return
			}
			for _, e := range errs {
				if strings.Contains(e.Error(), tc.want) {
					return
				}
			}
			t.Fatalf("expected a refusal containing %q, got %v", tc.want, errs)
		})
	}
}
