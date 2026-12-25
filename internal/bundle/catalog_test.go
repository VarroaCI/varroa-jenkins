package bundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCatalogIndexRejectsPathTraversal(t *testing.T) {
	root := t.TempDir()

	// Write a catalog.yaml with a path-traversal item.
	catalogYAML := `apiVersion: "1"
name: test-catalog
items:
  - type: jcasc
    name: bad
    path: "../../../../etc/passwd"
`
	if err := os.WriteFile(filepath.Join(root, "catalog.yaml"), []byte(catalogYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ParseCatalogIndex(root)
	if err == nil {
		t.Fatal("expected error for path-traversal item, got nil")
	}
}

// TestParseCatalogIndexRejectsSymlinkedCatalogYaml pins that a committed
// symlink at the fixed catalog.yaml name cannot point the operator at files
// outside the checkout (the read must go through ResolveContainedPath).
func TestParseCatalogIndexRejectsSymlinkedCatalogYaml(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(outside, []byte("apiVersion: \"1\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "catalog.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCatalogIndex(root); err == nil {
		t.Fatal("expected symlinked catalog.yaml escaping root to be rejected")
	} else if !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected a containment error, got: %v", err)
	}
}

// TestParseCatalogIndexReadsEachFile pins that the index carries the content of
// each file, and that one file that is not readable fails the whole index.
func TestParseCatalogIndexReadsEachFile(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	writeCatalogFile(t, outside, "secret")
	newRoot := func(path string) string {
		root := t.TempDir()
		writeCatalogFile(t, filepath.Join(root, "jcasc", "good.yaml"), "good")
		writeCatalogFile(t, filepath.Join(root, "jcasc", "empty.yaml"), "")
		must(t, os.Symlink(outside, filepath.Join(root, "outside.yaml")))
		must(t, os.Symlink("jcasc/good.yaml", filepath.Join(root, "inside.yaml")))
		writeCatalogFile(t, filepath.Join(root, "catalog.yaml"),
			"items:\n  - {type: jcasc, name: first, path: jcasc/good.yaml}\n  - {type: jcasc, name: base, path: \""+path+"\"}\n")
		return root
	}

	for path, want := range map[string]string{"jcasc/good.yaml": "good", "jcasc/empty.yaml": "", "inside.yaml": "good"} {
		index, err := ParseCatalogIndex(newRoot(path))
		if err != nil {
			t.Errorf("path %s: %v", path, err)
			continue
		}
		if got := string(index.Items[1].Content); got != want {
			t.Errorf("path %s: content = %q, want %q", path, got, want)
		}
	}

	for path, want := range map[string]string{
		"jcasc/gone.yaml":                `item "base": path "jcasc/gone.yaml": no such file or directory`,
		"jcasc":                          `item "base": path "jcasc": is a directory`,
		"jcasc/good.yaml/x":              `item "base": path "jcasc/good.yaml/x": not a directory`,
		"outside.yaml":                   `item "base": path "outside.yaml" escapes the base directory (symlink)`,
		"../good.yaml":                   `item "base": path "../good.yaml" must be local to its base directory`,
		"https://bot:hunter2@host/x.yml": `item "base": path "https://***@host/x.yml": no such file or directory`,
	} {
		if _, err := ParseCatalogIndex(newRoot(path)); err == nil || err.Error() != want {
			t.Errorf("path %s: error = %v, want %s", path, err, want)
		}
	}
}

// TestParseCatalogIndexDirectoryConventionFaults pins that a link that leads out
// of the catalog fails the index, and that a plain file with the name of a type
// directory holds no items.
func TestParseCatalogIndexDirectoryConventionFaults(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	writeCatalogFile(t, outside, "secret")
	root := t.TempDir()
	writeCatalogFile(t, filepath.Join(root, "jcasc", "good.yaml"), "good")
	writeCatalogFile(t, filepath.Join(root, "items"), "a plain file")
	index, err := ParseCatalogIndex(root)
	must(t, err)
	if len(index.Items) != 1 || string(index.Items[0].Content) != "good" {
		t.Errorf("items = %+v, want the one jcasc file", index.Items)
	}

	must(t, os.Symlink(outside, filepath.Join(root, "jcasc", "link.yaml")))
	want := `item "link": path "jcasc/link.yaml" escapes the base directory (symlink)`
	if _, err := ParseCatalogIndex(root); err == nil || err.Error() != want {
		t.Errorf("error = %v, want %s", err, want)
	}
}

func writeCatalogFile(t *testing.T, path, content string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(content), 0o644))
}
