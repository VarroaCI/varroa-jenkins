package secrets

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// repoRoot is the root of the repository from this package.
const repoRoot = "../.."

// sourceTrees are the trees with Go, Java, TypeScript, and chart sources.
var sourceTrees = []string{"api", "bundles", "cmd", "internal", "pkg", "plugin/src", "frontend/src", "charts/varroa"}

var sourceSuffixes = []string{".go", ".java", ".ts", ".tsx", ".yaml", ".yml", ".tpl", ".txt", ".json"}

// exemptPaths are the only sources that can name a product. A path with a final
// slash is a directory.
var exemptPaths = []string{
	"internal/secrets/openbao/",
	"internal/secrets/providers/",
	"api/v1alpha1/secretsengine_types.go",
	"api/v1alpha1/zz_generated.deepcopy.go",
	"charts/varroa/crds/varroa.dev_secretsengines.yaml",
	"charts/varroa/values.yaml",
	"charts/varroa/templates/operator/secretsengine.yaml",
}

// productName finds whole words, also inside an identifier such as VaultClient
// or VAULT_ADDR. The word default holds no product name.
var productName = regexp.MustCompile(`(?i:openbao)|(^|[^A-Za-z])(vault|VAULT)s?([^a-z]|$)|Vaults?([^a-z]|$)`)

// findProductNames returns path:line for each product name in the sources below
// root.
func findProductNames(root string) ([]string, error) {
	var hits []string
	for _, tree := range sourceTrees {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				switch {
				case rel == "charts/varroa/charts", rel == "charts/varroa/tests", d.Name() == "testdata", d.Name() == "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			if !isSource(rel) || isTestFile(rel) || isExempt(rel) {
				return nil
			}
			found, err := productNamesIn(path, rel)
			hits = append(hits, found...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return hits, nil
}

func productNamesIn(path, rel string) ([]string, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Most files hold neither word, and this test is much faster than the
	// expression.
	lower := bytes.ToLower(text)
	if !bytes.Contains(lower, []byte("openbao")) && !bytes.Contains(lower, []byte("vault")) {
		return nil, nil
	}
	var hits []string
	for n, line := range strings.Split(string(text), "\n") {
		if productName.MatchString(line) {
			hits = append(hits, fmt.Sprintf("%s:%d", rel, n+1))
		}
	}
	return hits, nil
}

func isSource(rel string) bool {
	for _, s := range sourceSuffixes {
		if strings.HasSuffix(rel, s) {
			return true
		}
	}
	return false
}

func isTestFile(rel string) bool {
	base := filepath.Base(rel)
	return strings.HasSuffix(base, "_test.go") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasPrefix(rel, "plugin/src/test/") || strings.HasPrefix(rel, "frontend/src/test/") ||
		strings.HasPrefix(rel, "internal/secrets/secretstest/")
}

func isExempt(rel string) bool {
	for _, e := range exemptPaths {
		if rel == e || (strings.HasSuffix(e, "/") && strings.HasPrefix(rel, e)) {
			return true
		}
	}
	return false
}

func TestProviderNames(t *testing.T) {
	hits, err := findProductNames(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		t.Errorf("%s names a product of a secrets engine. Use a neutral word.", h)
	}
	for _, e := range exemptPaths {
		if _, err := os.Stat(filepath.Join(repoRoot, e)); err != nil {
			t.Errorf("the exempt path %s does not exist", e)
		}
	}

	// A false source tree proves that the search finds a name.
	root := t.TempDir()
	for path, text := range map[string]string{
		"cmd/mite/a.go":                         "package main\n\n// reads from vault\n",
		"cmd/mite/b.go":                         "package main\n\nvar VaultClient int\n",
		"cmd/mite/c.go":                         "package main\n\nvar aDefault = \"default\" // the defaults, vaulted\n",
		"cmd/mite/a_test.go":                    "// vault\n",
		"plugin/src/main/java/A.java":           "String a = \"VAULT_ADDR\";\n",
		"frontend/src/a.tsx":                    "const a = 'OpenBao'\n",
		"charts/varroa/templates/x.yaml":        "a: hashicorp/vault\n",
		"charts/varroa/values.yaml":             "openbao: {}\n",
		"internal/secrets/openbao/openbao.go":   "package openbao\n",
		"charts/varroa/tests/test-something.sh": "vault\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hits, err = findProductNames(root)
	if err != nil {
		t.Fatal(err)
	}
	want := "cmd/mite/a.go:3 cmd/mite/b.go:3 plugin/src/main/java/A.java:1 frontend/src/a.tsx:1 charts/varroa/templates/x.yaml:1"
	if got := strings.Join(hits, " "); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
