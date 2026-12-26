package forge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRevealCallers pins the files that may read a raw token value. A use is a
// call or a method value. ReadOnlyToken of forgeops returns the raw value, so
// its users are pinned too. The scan goes by name, so the list also holds the
// files that call Reveal of secrets.Value. TestRevealCallers of the package
// secrets pins those callers by function.
func TestRevealCallers(t *testing.T) {
	want := map[string][]string{
		"Reveal": {
			"cmd/mite/secrets.go", "internal/assistantconfig/enginekeys.go",
			"internal/controller/agenttasks/tokenendpoint/engine.go",
			"internal/controller/forgeops/bundle.go", "internal/controller/forgeops/engine.go", "internal/controller/forgeops/readonly.go",
			"internal/forge/githubapp.go", "internal/forge/http.go",
			"internal/secrets/openbao/openbao.go", "internal/secrets/secretstest/conformance.go",
		},
		"ReadOnlyToken": {"internal/controller/agenttasks/tokenendpoint/handler.go"},
	}
	got := map[string][]string{}
	root := filepath.Join("..", "..")
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			used, err := selectorsOf(string(src), slices.Collect(maps.Keys(want)))
			for name := range used {
				got[name] = append(got[name], filepath.ToSlash(rel))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, files := range want {
		if !slices.Equal(got[name], files) {
			t.Errorf("users of %s = %v, want %v", name, got[name], files)
		}
	}
}

// TestSelectorsOf proves that the scan finds a call and a method value, and that
// it ignores a comment and a declaration.
func TestSelectorsOf(t *testing.T) {
	for body, want := range map[string]bool{
		"func f(t T) string { return t.Reveal() }":         true,
		"func f(t T) func() string { return t.Reveal }":    true,
		"var f = T.Reveal":                                 true,
		"// f may call t.Reveal().\nfunc f() {}":           false,
		"func (t T) Reveal() string { return t.Revealed }": false,
	} {
		used, err := selectorsOf("package p\n"+body+"\n", []string{"Reveal"})
		if err != nil || used["Reveal"] != want {
			t.Errorf("%s: found = %v, %v; want %v", body, used["Reveal"], err, want)
		}
	}
}

// selectorsOf returns the names that a Go source selects from a value, a type,
// or a package. It parses only a source that holds one of the names.
func selectorsOf(src string, names []string) (map[string]bool, error) {
	if !slices.ContainsFunc(names, func(n string) bool { return strings.Contains(src, n) }) {
		return nil, nil
	}
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains(names, sel.Sel.Name) {
			used[sel.Sel.Name] = true
		}
		return true
	})
	return used, nil
}
