package controller

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const rbacImportPath = "k8s.io/api/rbac/v1"

// TestOperatorHoldsEachRightItGrants compares each rbacv1.PolicyRule literal
// in the operator source with the rules that the chart gives the operator.
// Kubernetes refuses a Role that grants a right its creator does not hold. A
// new Role in the source needs no change here.
func TestOperatorHoldsEachRightItGrants(t *testing.T) {
	root := filepath.Join("..", "..")
	granted := grantedRules(t, root)
	if len(granted) == 0 {
		t.Fatal("the scan found no PolicyRule: it no longer reads the Roles of the operator")
	}

	const release, managed = "varroa-system", "jenkins"
	for _, tc := range []struct {
		name       string
		mode       string
		managed    []any
		namespaces []string
	}{
		{"cluster-wide", "full", nil, []string{""}},
		{"scoped", "full", []any{managed}, []string{release, managed}},
		{"cluster-wide hive", "hive", nil, []string{""}},
		{"scoped hive", "hive", []any{managed}, []string{release, managed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := renderOperatorRules(t, root, release, tc.mode, tc.managed)
			for _, namespace := range tc.namespaces {
				held := slices.Concat(rules[""], rules[namespace])
				for source, rule := range granted {
					for _, right := range missingRights(held, rule) {
						t.Errorf("%s grants %q, which the operator does not hold in namespace %q", source, right, namespace)
					}
				}
			}
		})
	}
}

// missingRights returns each right of want that no rule of held gives. A held
// rule with resourceNames gives no right on the whole resource.
func missingRights(held []rbacv1.PolicyRule, want rbacv1.PolicyRule) []string {
	var missing []string
	for _, group := range want.APIGroups {
		for _, resource := range want.Resources {
			for _, verb := range want.Verbs {
				if !slices.ContainsFunc(held, func(rule rbacv1.PolicyRule) bool {
					return len(rule.ResourceNames) == 0 && slices.Contains(rule.APIGroups, group) &&
						slices.Contains(rule.Resources, resource) && slices.Contains(rule.Verbs, verb)
				}) {
					missing = append(missing, strings.TrimSpace(verb+" "+resource+" "+group))
				}
			}
		}
	}
	return missing
}

// grantedRules returns each PolicyRule literal of the non-test source, keyed
// by its position. It reports a rule that it cannot read.
func grantedRules(t *testing.T, root string) map[string]rbacv1.PolicyRule {
	t.Helper()
	rules := map[string]rbacv1.PolicyRule{}
	fset := token.NewFileSet()
	visit := func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(src, []byte(rbacImportPath)) {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		add := func(lit *ast.CompositeLit) {
			source := fset.Position(lit.Pos()).String()
			if !strings.HasPrefix(rel, "internal/controller/") && !strings.HasPrefix(rel, "cmd/operator/") {
				t.Errorf("%s holds a PolicyRule, but this test reads only the chart rules of the operator", source)
				return
			}
			rules[source] = readPolicyRule(t, source, lit)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if isPolicyRule(lit.Type) {
				add(lit)
			}
			// The elements of a slice literal can omit their type.
			if list, ok := lit.Type.(*ast.ArrayType); ok && isPolicyRule(list.Elt) {
				for _, elt := range lit.Elts {
					if rule, ok := elt.(*ast.CompositeLit); ok && rule.Type == nil {
						add(rule)
					}
				}
			}
			return true
		})
		return nil
	}
	for _, dir := range []string{"cmd", "internal"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), visit); err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}
	return rules
}

func isPolicyRule(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "PolicyRule"
}

// readPolicyRule reads the string literals of one PolicyRule. ResourceNames
// only narrows a rule, so the comparison does not need it.
func readPolicyRule(t *testing.T, source string, lit *ast.CompositeLit) rbacv1.PolicyRule {
	t.Helper()
	var rule rbacv1.PolicyRule
	for _, elt := range lit.Elts {
		field, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			t.Errorf("%s: name each field of the PolicyRule", source)
			continue
		}
		key, _ := field.Key.(*ast.Ident)
		if key == nil {
			continue
		}
		switch key.Name {
		case "APIGroups":
			rule.APIGroups = readStrings(t, source, field.Value)
		case "Resources":
			rule.Resources = readStrings(t, source, field.Value)
		case "Verbs":
			rule.Verbs = readStrings(t, source, field.Value)
		case "ResourceNames":
		default:
			t.Errorf("%s: this test cannot compare the field %s", source, key.Name)
		}
	}
	return rule
}

func readStrings(t *testing.T, source string, expr ast.Expr) []string {
	t.Helper()
	list, ok := expr.(*ast.CompositeLit)
	if !ok {
		t.Errorf("%s: write the PolicyRule as string literals, so that this test can read it", source)
		return nil
	}
	out := make([]string, 0, len(list.Elts))
	for _, elt := range list.Elts {
		lit, ok := elt.(*ast.BasicLit)
		if !ok {
			t.Errorf("%s: write the PolicyRule as string literals, so that this test can read it", source)
			continue
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Errorf("%s: %v", source, err)
			continue
		}
		out = append(out, value)
	}
	return out
}

// renderOperatorRules renders the ClusterRole and the Role templates of the
// operator with the default values. It returns the rules by namespace, with
// the ClusterRole under "".
func renderOperatorRules(t *testing.T, root, release, mode string, managed []any) map[string][]rbacv1.PolicyRule {
	t.Helper()
	chart := filepath.Join(root, "charts", "varroa")
	raw, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}
	values["mode"] = mode
	values["managedNamespaces"] = managed

	// The stubs replace the helm functions that the two templates call. A name
	// or a label does not change a rule, so include answers only the mode.
	funcs := template.FuncMap{
		"dict":    func(...any) map[string]any { return nil },
		"nindent": func(int, string) string { return "" },
		"prepend": func(list []any, v any) []any { return append([]any{v}, list...) },
		"uniq":    func(list []any) []any { return list },
		"include": func(name string, _ any) string {
			if name == "varroa.isHive" && mode == "hive" {
				return "true"
			}
			return ""
		},
	}
	rules := map[string][]rbacv1.PolicyRule{}
	for _, name := range []string{"clusterrole.yaml", "role.yaml"} {
		src, err := os.ReadFile(filepath.Join(chart, "templates", "operator", name))
		if err != nil {
			t.Fatal(err)
		}
		tmpl, err := template.New(name).Funcs(funcs).Parse(string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		var out bytes.Buffer
		if err := tmpl.Execute(&out, map[string]any{
			"Values":  values,
			"Release": map[string]any{"Name": "varroa", "Namespace": release},
		}); err != nil {
			t.Fatalf("render %s: %v", name, err)
		}
		for _, doc := range strings.Split(out.String(), "\n---\n") {
			var role rbacv1.Role
			if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
				t.Fatalf("parse the render of %s: %v", name, err)
			}
			rules[role.Namespace] = append(rules[role.Namespace], role.Rules...)
		}
	}
	return rules
}
