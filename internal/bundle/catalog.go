package bundle

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/varroaci/varroa-jenkins/internal/secretredact"
)

const (
	// maxCatalogFileBytes is the largest file that the catalog reads into
	// memory. It is the default request limit of etcd, so no CatalogItem can
	// store more. The limits of the uses of an item are lower: MaxGroovyItemBytes,
	// and maxComposedContentBytes of the catalog controller.
	maxCatalogFileBytes = 1536 * 1024

	// maxCatalogBytes is the most file content that one index holds at a time.
	// It is one eighth of the default memory limit of the operator (512Mi), and
	// the operator syncs one source at a time.
	maxCatalogBytes = 64 * 1024 * 1024
)

// CatalogIndex represents a parsed catalog index from catalog.yaml or
// directory convention scanning.
type CatalogIndex struct {
	APIVersion string             `yaml:"apiVersion"`
	Name       string             `yaml:"name"`
	Items      []CatalogIndexItem `yaml:"items"`
}

// CatalogIndexItem describes a single item in a template catalog.
type CatalogIndexItem struct {
	Type        string           `yaml:"type"` // podtemplate, plugin, item, jcasc, rbac, pipeline-template, groovy
	Name        string           `yaml:"name"`
	DisplayName string           `yaml:"displayName,omitempty"`
	Description string           `yaml:"description,omitempty"`
	Path        string           `yaml:"path"`
	Version     string           `yaml:"version,omitempty"`
	Tags        []string         `yaml:"tags,omitempty"`
	Variables   []CatalogVarDecl `yaml:"variables,omitempty"`
	Requires    []string         `yaml:"requires,omitempty"`

	// ParseCatalogIndex sets the fields below from the file at Path.

	// Content is the text of the file. It is nil for a file of more than
	// maxCatalogFileBytes. Entries that name one file share one buffer, so a
	// caller must not change it.
	Content []byte `yaml:"-"`
	// ContentHash is the SHA-256 of the whole file in hex, also with no Content.
	ContentHash string `yaml:"-"`
	// Size is the number of bytes of the file.
	Size int64 `yaml:"-"`
}

// Validate checks the file of the entry against the rules of its type. A file
// that is too large to read is a content fault of this one item, as it is for a
// groovy script.
func (i *CatalogIndexItem) Validate() (valid bool, message string) {
	if i.Size > maxCatalogFileBytes {
		limit := maxCatalogFileBytes
		if i.Type == "groovy" {
			limit = MaxGroovyItemBytes
		}
		return false, fmt.Sprintf("the file has %d bytes; the limit is %d", i.Size, limit)
	}
	return ValidateCatalogItem(i.Type, i.Content, i.Variables, i.Version)
}

// CatalogVarDecl declares a variable that a catalog item requires.
type CatalogVarDecl struct {
	Name          string   `yaml:"name"`
	Default       string   `yaml:"default,omitempty"`
	Description   string   `yaml:"description,omitempty"`
	Required      bool     `yaml:"required,omitempty"`
	Type          string   `yaml:"type,omitempty"`
	AllowedValues []string `yaml:"allowedValues,omitempty"`
}

// ParseCatalogIndex reads the catalog index from root. It first attempts to
// parse <root>/catalog.yaml. If that file does not exist, it falls back to
// scanning the directory convention. If the directory convention finds nothing,
// an empty index is returned with no error.
//
// It also reads the file of each entry. One entry with an unknown type, or with
// a file that it cannot read, fails the whole index, and the error names the
// entry. A caller thus never takes such an entry for one that the author
// removed. More than maxCatalogBytes of content fails the whole index too.
func ParseCatalogIndex(root string) (*CatalogIndex, error) {
	idx, err := parseCatalogEntries(root)
	if err != nil {
		return nil, err
	}
	files := map[string]catalogFile{} // by resolved path
	total := 0
	for i := range idx.Items {
		item := &idx.Items[i]
		resolved, err := ResolveContainedPath(root, item.Path)
		if err != nil {
			return nil, catalogItemError(item, err)
		}
		file, ok := files[resolved]
		if !ok {
			if file, err = readCatalogFile(resolved); err != nil {
				return nil, catalogItemError(item, fmt.Errorf("path %q: %w", item.Path, pathCause(err)))
			}
			if total += len(file.content); total > maxCatalogBytes {
				return nil, catalogItemError(item, fmt.Errorf("path %q: the files of the catalog have more than %d bytes", item.Path, maxCatalogBytes))
			}
			files[resolved] = file
		}
		item.Content, item.ContentHash, item.Size = file.content, file.hash, file.size
	}
	return idx, nil
}

// catalogFile is one file of a catalog. The content is nil for a file of more
// than maxCatalogFileBytes.
type catalogFile struct {
	content []byte
	hash    string
	size    int64
}

// readCatalogFile reads the file at name. It hashes a file of any size, and holds
// at most maxCatalogFileBytes+1 of its bytes.
func readCatalogFile(name string) (catalogFile, error) {
	f, err := os.Open(name)
	if err != nil {
		return catalogFile{}, err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	in := io.TeeReader(f, sum)
	content, err := io.ReadAll(io.LimitReader(in, maxCatalogFileBytes+1))
	if err != nil {
		return catalogFile{}, err
	}
	size := int64(len(content))
	if size > maxCatalogFileBytes {
		content = nil
		rest, err := io.Copy(io.Discard, in)
		if err != nil {
			return catalogFile{}, err
		}
		size += rest
	}
	return catalogFile{content: content, hash: hex.EncodeToString(sum.Sum(nil)), size: size}, nil
}

// isBrokenLink reports whether name is a link with no target. The checkout
// accepts such a link, and a read of it gives the error of an absent file.
func isBrokenLink(name string) bool {
	_, err := os.Stat(name)
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err = os.Lstat(name)
	return err == nil
}

// catalogItemError names the entry of err. A path is text of the author, so it
// can hold a URL with a credential.
func catalogItemError(item *CatalogIndexItem, err error) error {
	return errors.New(secretredact.URLs(fmt.Sprintf("item %q: %v", item.Name, err)))
}

// parseCatalogEntries returns the entries of the index with no content.
func parseCatalogEntries(root string) (*CatalogIndex, error) {
	catalogPath := filepath.Join(root, "catalog.yaml")
	// catalog.yaml itself must stay inside root: a committed symlink at this
	// fixed name would otherwise let the repo point the read anywhere on the
	// operator's filesystem. A missing file falls through to the directory
	// convention below. A broken link does not, because the convention would
	// give other items and the sync would delete those of the index.
	if isBrokenLink(catalogPath) {
		return nil, errors.New("catalog.yaml is a link with no target")
	}
	if resolved, rErr := ResolveContainedPath(root, "catalog.yaml"); rErr == nil {
		catalogPath = resolved
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return nil, fmt.Errorf("catalog.yaml: %w", rErr)
	}
	index, err := readCatalogFile(catalogPath)
	if err == nil {
		if index.size > maxCatalogFileBytes {
			return nil, fmt.Errorf("catalog.yaml has %d bytes; the limit is %d", index.size, maxCatalogFileBytes)
		}
		var idx CatalogIndex
		if err := yaml.Unmarshal(index.content, &idx); err != nil {
			return nil, fmt.Errorf("parse catalog.yaml: %w", err)
		}
		// Reject unknown item types and non-local paths in explicit catalog.yaml.
		for i := range idx.Items {
			item := &idx.Items[i]
			if !validCatalogItemType(item.Type) {
				return nil, fmt.Errorf("item %q: unknown type %q", item.Name, item.Type)
			}
			if err := validateRelPath(item.Path); err != nil {
				return nil, catalogItemError(item, err)
			}
		}
		return &idx, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read catalog.yaml: %w", pathCause(err))
	}

	// Fall back to directory convention
	return scanDirectoryConvention(root)
}

// scanDirectoryConvention scans well-known subdirectories under root and builds
// a CatalogIndex from the YAML files found in each. Recognised directory names
// and their corresponding types:
//
//	pod-templates/       -> podtemplate
//	plugins/             -> plugin
//	items/               -> item
//	jcasc/               -> jcasc
//	rbac/                -> rbac
//	pipeline-templates/  -> pipeline-template
//
// A groovy item has no directory: only catalog.yaml declares it.
// Directories that do not exist are silently skipped. A directory that cannot be
// read, or that is a link with no target, causes an error. If no items are found, an empty index is returned.
func scanDirectoryConvention(root string) (*CatalogIndex, error) {
	type dirMapping struct {
		dirName  string
		itemType string
	}

	mappings := []dirMapping{
		{"pod-templates", "podtemplate"},
		{"plugins", "plugin"},
		{"items", "item"},
		{"jcasc", "jcasc"},
		{"rbac", "rbac"},
		{"pipeline-templates", "pipeline-template"},
	}

	var items []CatalogIndexItem

	for _, m := range mappings {
		dirPath := filepath.Join(root, m.dirName)

		if isBrokenLink(dirPath) {
			return nil, fmt.Errorf("directory %s is a link with no target", m.dirName)
		}
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			// A plain file with the name of a type directory holds no items.
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return nil, fmt.Errorf("read directory %s: %w", m.dirName, pathCause(err))
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			ext := filepath.Ext(name)
			if ext != ".yaml" && ext != ".yml" {
				continue
			}

			basename := strings.TrimSuffix(name, ext)
			relPath := filepath.Join(m.dirName, name)

			items = append(items, CatalogIndexItem{
				Type: m.itemType,
				Name: basename,
				Path: relPath,
			})
		}
	}

	return &CatalogIndex{Items: items}, nil
}

// validCatalogItemType returns true if t is a recognised catalog item type.
func validCatalogItemType(t string) bool {
	switch t {
	case "podtemplate", "plugin", "item", "jcasc", "rbac", "pipeline-template", "groovy":
		return true
	default:
		return false
	}
}
