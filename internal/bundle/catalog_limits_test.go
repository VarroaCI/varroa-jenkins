package bundle

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sparseFile makes a file of size zero bytes that takes no disk space.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	writeCatalogFile(t, path, "")
	must(t, os.Truncate(path, size))
}

// TestParseCatalogIndexSharesOneBuffer pins that many entries for one file hold
// its content one time, also when some name it through a link.
func TestParseCatalogIndexSharesOneBuffer(t *testing.T) {
	root := t.TempDir()
	sparseFile(t, filepath.Join(root, "big.yaml"), 1<<20)
	must(t, os.Symlink("big.yaml", filepath.Join(root, "link.yaml")))
	index := "items:\n" + strings.Repeat("  - {type: jcasc, name: a, path: big.yaml}\n  - {type: jcasc, name: b, path: link.yaml}\n", 100)
	writeCatalogFile(t, filepath.Join(root, "catalog.yaml"), index)

	got, err := ParseCatalogIndex(root)
	must(t, err)
	if len(got.Items) != 200 || len(got.Items[0].Content) != 1<<20 {
		t.Fatalf("index = %d items, the first with %d bytes", len(got.Items), len(got.Items[0].Content))
	}
	for i := range got.Items {
		if &got.Items[i].Content[0] != &got.Items[0].Content[0] {
			t.Fatalf("entry %d has its own buffer", i)
		}
	}
}

// TestParseCatalogIndexBoundsTheContent pins the limit of one file, of
// catalog.yaml, and of all files. A file over its limit is no index fault.
func TestParseCatalogIndexBoundsTheContent(t *testing.T) {
	const limit = 1536 * 1024
	root := t.TempDir()
	sparseFile(t, filepath.Join(root, "jcasc", "over.yaml"), limit+1)
	sparseFile(t, filepath.Join(root, "jcasc", "under.yaml"), limit)
	index, err := ParseCatalogIndex(root)
	must(t, err)
	if over, under := index.Items[0].Content, index.Items[1].Content; len(over) != 0 || len(under) != limit {
		t.Errorf("content = %d and %d bytes, want 0 and %d", len(over), len(under), limit)
	}

	for i := range 42 { // 43 files at the limit have 64.5 MiB
		sparseFile(t, filepath.Join(root, "jcasc", fmt.Sprintf("x%d.yaml", i)), limit)
	}
	if _, err := ParseCatalogIndex(root); err == nil || !strings.Contains(err.Error(), "the files of the catalog have more than 67108864 bytes") {
		t.Errorf("error = %v, want the limit of all files", err)
	}

	sparseFile(t, filepath.Join(root, "catalog.yaml"), limit+1)
	if _, err := ParseCatalogIndex(root); err == nil || err.Error() != "catalog.yaml has 1572865 bytes; the limit is 1572864" {
		t.Errorf("error = %v, want the limit of catalog.yaml", err)
	}
}

// TestCatalogErrorsHoldNoWorkDirectory pins that an error names a path of the
// catalog, not the directory of the checkout.
func TestCatalogErrorsHoldNoWorkDirectory(t *testing.T) {
	loop, index := t.TempDir(), t.TempDir()
	must(t, os.Symlink("items", filepath.Join(loop, "items")))
	must(t, os.Mkdir(filepath.Join(index, "catalog.yaml"), 0o755))
	_, loopErr := ParseCatalogIndex(loop)
	_, indexErr := ParseCatalogIndex(index)
	_, rootErr := CatalogRoot(loop, "gone")
	for want, err := range map[string]error{
		"read directory items: too many levels of symbolic links": loopErr,
		"read catalog.yaml: is a directory":                       indexErr,
		`catalog path: path "gone": no such file or directory`:    rootErr,
	} {
		if err == nil || err.Error() != want {
			t.Errorf("error = %v, want %s", err, want)
		}
	}
}
