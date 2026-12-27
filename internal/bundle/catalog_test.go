package bundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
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

// TestHasIndexFile pins that only an absent catalog.yaml counts as absent, and
// that the answer names the way that ParseCatalogIndex takes.
func TestHasIndexFile(t *testing.T) {
	link := func(target string) func(string) error {
		return func(name string) error { return os.Symlink(target, name) }
	}
	for name, tt := range map[string]struct {
		make func(name string) error
		want bool
	}{
		"absent":      {func(string) error { return nil }, false},
		"empty index": {func(name string) error { return os.WriteFile(name, []byte("items: []\n"), 0o644) }, true},
		"broken link": {link("gone.yaml"), true},
		"self loop":   {link("catalog.yaml"), true},
		"directory":   {func(name string) error { return os.Mkdir(name, 0o755) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			must(t, os.Mkdir(filepath.Join(root, "jcasc"), 0o755))
			must(t, os.WriteFile(filepath.Join(root, "jcasc", "a.yaml"), nil, 0o644))
			must(t, tt.make(filepath.Join(root, "catalog.yaml")))
			if got := HasIndexFile(root); got != tt.want {
				t.Errorf("HasIndexFile = %v, want %v", got, tt.want)
			}
			index, err := ParseCatalogIndex(root)
			if scanned := err == nil && len(index.Items) == 1; scanned == tt.want {
				t.Errorf("directory scan = %v, want %v", scanned, !tt.want)
			}
		})
	}
}

// TestIsConventionItem pins that each item of a directory scan passes, and that
// an item with a field or a path that the scan cannot give does not.
func TestIsConventionItem(t *testing.T) {
	root := t.TempDir()
	for _, m := range conventionDirs {
		must(t, os.Mkdir(filepath.Join(root, m.dirName), 0o755))
		for _, name := range []string{"a.yaml", "b.c.yml"} {
			must(t, os.WriteFile(filepath.Join(root, m.dirName, name), nil, 0o644))
		}
	}
	index, err := ParseCatalogIndex(root)
	must(t, err)
	if len(index.Items) != 2*len(conventionDirs) {
		t.Fatalf("items = %d, want %d", len(index.Items), 2*len(conventionDirs))
	}
	for _, item := range index.Items {
		spec := &v1alpha1.CatalogItemSpec{SourceRef: "src", Type: v1alpha1.CatalogItemType(item.Type), Path: item.Path}
		if !IsConventionItem(spec) {
			t.Errorf("%s: false, want true", item.Path)
		}
	}
	for name, spec := range map[string]v1alpha1.CatalogItemSpec{
		"root file":    {Type: "jcasc", Path: "a.yaml"},
		"other dir":    {Type: "jcasc", Path: "shared/a.yaml"},
		"nested file":  {Type: "jcasc", Path: "jcasc/x/a.yaml"},
		"dotted path":  {Type: "jcasc", Path: "./jcasc/a.yaml"},
		"other type":   {Type: "item", Path: "jcasc/a.yaml"},
		"extension":    {Type: "jcasc", Path: "jcasc/a.json"},
		"display name": {Type: "jcasc", Path: "jcasc/a.yaml", DisplayName: "A"},
		"description":  {Type: "jcasc", Path: "jcasc/a.yaml", Description: "A"},
		"version":      {Type: "jcasc", Path: "jcasc/a.yaml", Version: "1"},
		"tags":         {Type: "jcasc", Path: "jcasc/a.yaml", Tags: []string{"a"}},
		"variables":    {Type: "jcasc", Path: "jcasc/a.yaml", Variables: []v1alpha1.CatalogVariable{{Name: "a"}}},
		"requires":     {Type: "jcasc", Path: "jcasc/a.yaml", Requires: []string{"a"}},
	} {
		if IsConventionItem(&spec) {
			t.Errorf("%s: true, want false", name)
		}
	}
}

// TestParseCatalogIndexKnownKeys pins each key that an index can have, and that
// a key at another level or with another name fails the index by its name.
func TestParseCatalogIndexKnownKeys(t *testing.T) {
	const all = `apiVersion: "1"
name: platform-catalog
description: Items for each controller.
items:
  - type: jcasc
    name: theme
    displayName: Theme
    description: The theme.
    path: theme.yaml
    version: "1"
    tags: [baseline]
    requires: [base]
    variables:
      - name: color
        type: string
        default: red
        description: The color.
        required: true
        allowedValues: [red, blue]
`
	parse := func(content string) (*CatalogIndex, error) {
		root := t.TempDir()
		writeCatalogFile(t, filepath.Join(root, "theme.yaml"), "jenkins: {}")
		writeCatalogFile(t, filepath.Join(root, "catalog.yaml"), content)
		return ParseCatalogIndex(root)
	}
	index, err := parse(all)
	must(t, err)
	if len(index.Items) != 1 || len(index.Items[0].Variables) != 1 || index.Items[0].Variables[0].AllowedValues[1] != "blue" {
		t.Errorf("index = %+v, want one item with its variable", index)
	}

	const end = ". Correct or remove each unknown key"
	for name, tt := range map[string]struct{ old, renamed, want string }{
		"top level":   {"items:", "item:", `line 4: the key "item" is not known` + end},
		"letter case": {"items:", "Items:", `line 4: the key "Items" is not known` + end},
		"entry":       {"displayName:", "displayname:", `line 7: the key "displayname" is not known` + end},
		"variable":    {"allowedValues:", "allowed values:", `line 19: the key "allowed values" is not known` + end},
		"two keys":    {"name: platform-catalog\ndescription:", "nam: x\ndesc:", `line 2: the key "nam" is not known; line 3: the key "desc" is not known` + end},
		"many keys": {"items:", "a: 1\nb: 1\nc: 1\nd: 1\ne: 1\nf: 1\ng: 1\nitems:",
			`line 4: the key "a" is not known; line 5: the key "b" is not known; line 6: the key "c" is not known; ` +
				`line 7: the key "d" is not known; line 8: the key "e" is not known (+2 more)` + end},
		"credential":        {"items:", "https://bot:hunter2@host/x: 1\nitems:", `line 4: the key "https://***@host/x" is not known` + end},
		"long key":          {"items:", "? " + strings.Repeat("é", 81) + "\n: 1\nitems:", `line 4: the key "` + strings.Repeat("é", 80) + `…" is not known` + end},
		"long credential":   {"items:", "https://bot:" + strings.Repeat("x", 90) + "@host/x: 1\nitems:", `line 4: the key "https://***@host/x" is not known` + end},
		"merged key":        {"  - type: jcasc", "  - <<: {type: jcasc, titel: x}", `line 5: the key "titel" is not known` + end},
		"beside a bad type": {"tags: [baseline]", "tag: x\n    tags: {}", `line 11: the key "tag" is not known` + end},
	} {
		t.Run(name, func(t *testing.T) {
			content := strings.Replace(all, tt.old, tt.renamed, 1)
			if _, err := parse(content); err == nil || err.Error() != "parse catalog.yaml: "+tt.want {
				t.Errorf("error = %v, want %s", err, tt.want)
			}
		})
	}
}

// TestParseCatalogIndexDocuments pins that only the first YAML document of an
// index can have content, and that an anchor in an entry stays valid.
func TestParseCatalogIndexDocuments(t *testing.T) {
	const (
		entry = "items:\n  - {type: jcasc, name: theme, path: theme.yaml}\n"
		two   = "parse catalog.yaml: line 4: the file has more than one YAML document. Keep only one document"
	)
	for name, tt := range map[string]struct {
		content string
		items   int
		err     string
	}{
		"no byte":                   {"", 0, ""},
		"only comments":             {"# a\n# b\n", 0, ""},
		"only a start":              {"---\n", 0, ""},
		"start before the entries":  {"---\n" + entry, 1, ""},
		"last start":                {entry + "---\n", 1, ""},
		"last start with a comment": {entry + "---\n# end\n", 1, ""},
		"last end":                  {entry + "...\n", 1, ""},
		"second document":           {entry + "---\n" + entry, 0, two},
		"text in the second":        {entry + "---\nnull\n", 0, two},
		"content in the third":      {entry + "---\n---\nname: x\n", 0, strings.Replace(two, "line 4", "line 5", 1)},
		"anchor and merge": {"items:\n  - &base {type: jcasc, name: theme, path: theme.yaml}\n" +
			"  - {<<: *base, name: other}\n", 2, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeCatalogFile(t, filepath.Join(root, "theme.yaml"), "jenkins: {}")
			writeCatalogFile(t, filepath.Join(root, "catalog.yaml"), tt.content)
			index, err := ParseCatalogIndex(root)
			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("error = %v, want %s", err, tt.err)
				}
				return
			}
			must(t, err)
			if len(index.Items) != tt.items {
				t.Fatalf("items = %d, want %d", len(index.Items), tt.items)
			}
			if tt.items == 2 && (index.Items[1].Name != "other" || index.Items[1].Type != "jcasc") {
				t.Errorf("item = %+v, want other with the merged type", index.Items[1])
			}
		})
	}
}
