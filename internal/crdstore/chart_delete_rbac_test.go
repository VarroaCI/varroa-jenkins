package crdstore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	operatorClusterRole = "charts/varroa/templates/operator/clusterrole.yaml"
	bffClusterRole      = "charts/varroa/templates/bff/clusterrole.yaml"
)

// deleteCallerRoles maps each source directory that deletes a varroa.dev
// object to the ClusterRole template of the component that runs the call.
var deleteCallerRoles = map[string]string{
	"cmd/operator":        operatorClusterRole,
	"internal/controller": operatorClusterRole,
	"cmd/bff":             bffClusterRole,
	"internal/api":        bffClusterRole,
	"internal/mcp":        bffClusterRole,
}

// indirectDeletes lists the deletes whose kind the call site does not name.
var indirectDeletes = map[string][]string{
	// The brood handlers delete through the controller-runtime client.
	operatorClusterRole: {"broodoperations", "broodschedules"},
	// stripSubjects deletes a binding of either kind through a type parameter.
	bffClusterRole: {"varroarolebindings", "jenkinsrolebindings"},
}

// genericDeleteFiles lists the files that may delete through a type
// parameter. indirectDeletes names the kinds of each one.
var genericDeleteFiles = []string{"internal/api/deprovision.go"}

var varroaRuleRE = regexp.MustCompile(
	`- apiGroups: \["varroa\.dev"\]\s+resources: \[([^\]]*)\]\s+verbs: \[([^\]]*)\]`)

// TestChartRolesGrantEveryDelete reads each crdstore delete call in the source
// tree. It fails when the ClusterRole of the calling component holds no delete
// verb on that kind. It does not read a raw dynamic-client Delete, such as the
// ones in internal/controller/clientset_client.go. A kind that only such a call
// deletes is outside this check.
func TestChartRolesGrantEveryDelete(t *testing.T) {
	root := filepath.Join("..", "..")
	want := deleteCallsByRole(t, root)
	for role, resources := range indirectDeletes {
		for _, resource := range resources {
			want[role][resource] = "indirectDeletes"
		}
	}

	for role, resources := range want {
		granted := deletableResources(t, filepath.Join(root, role))
		for resource, caller := range resources {
			if !slices.Contains(granted, resource) {
				t.Errorf("%s grants no delete on %s, which %s needs", role, resource, caller)
			}
		}
	}

	if _, ok := want[operatorClusterRole]["jenkinsversionprofiles"]; !ok {
		t.Error("the scan found no delete of jenkinsversionprofiles: it no longer reads the delete calls")
	}
}

// deleteCallsByRole returns, for each ClusterRole template, the resources that
// its component deletes and one source file that calls each delete.
func deleteCallsByRole(t *testing.T, root string) map[string]map[string]string {
	t.Helper()
	resourceOf := map[string]string{}
	for _, info := range registry {
		resourceOf[info.kind] = info.gvr.Resource
	}
	calls := map[string]map[string]string{operatorClusterRole: {}, bffClusterRole: {}}

	visit := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), "crdstore.Delete") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			index, ok := n.(*ast.IndexExpr)
			if !ok || !isStoreDelete(index.X) {
				return true
			}
			kind, ok := index.Index.(*ast.SelectorExpr)
			if !ok {
				if !slices.Contains(genericDeleteFiles, rel) {
					t.Errorf("%s deletes through a type parameter: add its kinds to indirectDeletes", rel)
				}
				return true
			}
			role := roleOfCaller(rel)
			if role == "" {
				t.Errorf("%s deletes a %s, but deleteCallerRoles names no role for it", rel, kind.Sel.Name)
				return true
			}
			resource, ok := resourceOf[kind.Sel.Name]
			if !ok {
				t.Errorf("%s deletes %s, which the registry does not hold", rel, kind.Sel.Name)
				return true
			}
			calls[role][resource] = rel
			return true
		})
		return nil
	}
	for _, dir := range []string{"cmd", "internal"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), visit); err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}
	return calls
}

func isStoreDelete(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "crdstore" && strings.HasPrefix(sel.Sel.Name, "Delete")
}

func roleOfCaller(rel string) string {
	for dir, role := range deleteCallerRoles {
		if strings.HasPrefix(rel, dir+"/") {
			return role
		}
	}
	return ""
}

// deletableResources returns the varroa.dev resources that a ClusterRole
// template grants delete on. It reads the template text, so it ignores the
// template conditions. tests/test-delete-verbs-rbac.sh checks the renders.
func deletableResources(t *testing.T, path string) []string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the ClusterRole template: %v", err)
	}
	var out []string
	for _, rule := range varroaRuleRE.FindAllStringSubmatch(string(src), -1) {
		if !strings.Contains(rule[2], `"delete"`) {
			continue
		}
		for _, resource := range strings.Split(rule[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(resource), `"`))
		}
	}
	return out
}
