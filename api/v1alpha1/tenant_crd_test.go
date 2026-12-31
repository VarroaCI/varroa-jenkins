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

// TestTenantSchemaChecksTaskExports checks the entries of tasks. The schema holds
// the rule for an empty entry, and the list has no maximum.
func TestTenantSchemaChecksTaskExports(t *testing.T) {
	sv, _, err := apiservervalidation.NewSchemaValidator(internalSchema(t, loadCRD(t, filepath.Join(crdDir, "varroa.dev_tenants.yaml"))))
	if err != nil {
		t.Fatal(err)
	}
	many := make([]interface{}, 1000)
	for i := range many {
		many[i] = fmt.Sprintf("task-%d", i)
	}
	for _, tc := range []struct {
		name  string
		tasks []interface{}
		want  string // substring of the refusal; "" = accepted
	}{
		{name: "A task grant is declared on the owning tenant", tasks: []interface{}{"review"}},
		{name: "a value with a glob character stays valid", tasks: []interface{}{"re*"}},
		{name: "a thousand names are accepted", tasks: many},
		{name: "An empty list of tasks is rejected", tasks: []interface{}{}, want: "tasks in body should have at least 1 items"},
		{name: "An empty task name is rejected", tasks: []interface{}{"review", ""}, want: "tasks[1] in body should be at least 1 chars long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := apiservervalidation.ValidateCustomResource(nil, map[string]interface{}{
				"apiVersion": "varroa.dev/v1alpha1", "kind": "Tenant", "metadata": map[string]interface{}{"name": "beta"},
				"spec": map[string]interface{}{
					"namespaces": []interface{}{"beta"},
					"pipelines": map[string]interface{}{
						"profile": "lts", "agentNamespace": "beta",
						"exports": []interface{}{map[string]interface{}{"tasks": tc.tasks, "callers": []interface{}{"alpha"}}},
					},
				},
			}, sv)
			if tc.want == "" && len(errs) > 0 || tc.want != "" && (len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want)) {
				t.Errorf("errors = %v, want %q", errs, tc.want)
			}
		})
	}
}

// largestDeclaration answers a githubApp declaration with each field at its limit.
func largestDeclaration(i int) map[string]interface{} {
	long := strings.Repeat("f", 255)
	hosts := make([]interface{}, 16)
	for h := range hosts {
		hosts[h] = fmt.Sprintf("h%02d", h) + strings.Repeat("a", 250)
	}
	return map[string]interface{}{
		"id": fmt.Sprintf("%03d", i) + strings.Repeat("i", 125), "kind": "githubApp",
		"description": long, "allowedHosts": hosts,
		"from": map[string]interface{}{
			"engine": strings.Repeat("e", 253), "role": long, "path": strings.Repeat("p", 512),
			"fields": map[string]interface{}{"appID": long, "privateKey": long, "owner": long, "apiUri": long},
		},
	}
}

// TestTenantSchemaChecksSecrets runs the generated Tenant schema over the bounds
// of a declaration. The largest accepted list also passes each CEL rule inside the
// cost budget of the apiserver.
func TestTenantSchemaChecksSecrets(t *testing.T) {
	h := newHarness(t, filepath.Join(crdDir, "varroa.dev_tenants.yaml"))
	tenant := func(credentials ...interface{}) map[string]interface{} {
		return map[string]interface{}{
			"apiVersion": "varroa.dev/v1alpha1", "kind": "Tenant",
			"metadata": map[string]interface{}{"name": "tenant-a"},
			"spec": map[string]interface{}{
				"namespaces": []interface{}{"tenant-a"},
				"pipelines": map[string]interface{}{
					"profile": "lts", "agentNamespace": "tenant-a",
					"secrets": map[string]interface{}{"credentials": credentials},
				},
			},
		}
	}
	full := func(n int) []interface{} {
		out := make([]interface{}, n)
		for i := range out {
			out[i] = largestDeclaration(i)
		}
		return out
	}
	if errs := h.admit(t, tenant(full(64)...), nil); len(errs) > 0 {
		t.Fatalf("64 of the largest declarations: %v", errs)
	}

	with := func(change func(c map[string]interface{})) map[string]interface{} {
		c := largestDeclaration(0)
		change(c)
		return tenant(c)
	}
	set := func(key string, value interface{}) map[string]interface{} {
		return with(func(c map[string]interface{}) { c[key] = value })
	}
	from := func(key string, value interface{}) map[string]interface{} {
		return with(func(c map[string]interface{}) { c["from"].(map[string]interface{})[key] = value })
	}
	for name, tc := range map[string]struct {
		obj  map[string]interface{}
		want string
	}{
		"65 declarations":         {tenant(full(65)...), "Too many"},
		"two with one id":         {tenant(largestDeclaration(1), largestDeclaration(1)), "Duplicate value"},
		"an id with a slash":      {set("id", "a/b"), "should match"},
		"an id of 129 characters": {set("id", strings.Repeat("i", 129)), "Too long"},
		"an unknown kind":         {set("kind", "token"), "Unsupported value"},
		"an unknown use":          {set("use", "forge"), "Unsupported value"},
		"an unknown encoding":     {set("encoding", "hex"), "Unsupported value"},
		"17 hosts": {set("allowedHosts", func() []interface{} {
			out := make([]interface{}, 17)
			for i := range out {
				out[i] = fmt.Sprintf("h%d.example.org", i)
			}
			return out
		}()), "Too many"},
		"a host with a port":       {set("allowedHosts", []interface{}{"git.example.org:22"}), "should match"},
		"a host with a wildcard":   {set("allowedHosts", []interface{}{"*.example.org"}), "should match"},
		"an upper case host":       {set("allowedHosts", []interface{}{"Git.example.org"}), "should match"},
		"a host two times":         {set("allowedHosts", []interface{}{"a.example.org", "a.example.org"}), "Duplicate value"},
		"a filename with a slash":  {set("filename", "../key"), "should match"},
		"a filename of dots":       {set("filename", ".."), "should match"},
		"no reference":             {with(func(c map[string]interface{}) { delete(c, "from") }), "Required value"},
		"an empty role":            {from("role", ""), "at least 1 chars"},
		"an empty path":            {from("path", ""), "at least 1 chars"},
		"a path of 513 characters": {from("path", strings.Repeat("p", 513)), "Too long"},
		"no field":                 {from("fields", map[string]interface{}{}), "at least 1 propert"},
	} {
		t.Run(name, func(t *testing.T) {
			errs := apiservervalidation.ValidateCustomResource(nil, tc.obj, h.sv)
			errs = append(errs, listtype.ValidateListSetsAndMaps(nil, h.s, tc.obj)...)
			if !strings.Contains(fmt.Sprint(errs), tc.want) {
				t.Errorf("errors %v, want %q", errs, tc.want)
			}
		})
	}
}
