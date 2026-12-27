package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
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

	// maxNamedIndexKeys is the most unknown keys that one error names. The error
	// goes into the status of the source.
	maxNamedIndexKeys = 5

	// maxIndexKeyRunes is the most characters of one key that an error shows.
	maxIndexKeyRunes = 80
)

// unknownIndexKey matches the text of the YAML library for a key that no field
// of the index declares.
var unknownIndexKey = regexp.MustCompile(`(?s)^line (\d+): field (.*) not found in type bundle\.\w+$`)

// CatalogIndex represents a parsed catalog index from catalog.yaml or
// directory convention scanning. The parse refuses a key that no field of this
// type, CatalogIndexItem, or CatalogVarDecl declares.
type CatalogIndex struct {
	APIVersion string `yaml:"apiVersion"`
	Name       string `yaml:"name"`
	// Description is text for the reader of the file. No code reads it.
	Description string             `yaml:"description,omitempty"`
	Items       []CatalogIndexItem `yaml:"items"`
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
// an empty index is returned with no error. This function cannot know that an
// earlier tree had the file, so a caller that prunes must ask HasIndexFile first.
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

// HasIndexFile reports whether root has an entry catalog.yaml of any kind. False
// means that ParseCatalogIndex uses the directory convention. It reads no
// directory of the convention, so a fault there cannot hide an absent file.
func HasIndexFile(root string) bool {
	_, err := os.Lstat(filepath.Join(root, "catalog.yaml"))
	return !errors.Is(err, os.ErrNotExist)
}

// parseCatalogEntries returns the entries of the index with no content.
func parseCatalogEntries(root string) (*CatalogIndex, error) {
	if !HasIndexFile(root) {
		return scanDirectoryConvention(root)
	}
	// catalog.yaml itself must stay inside root: a committed symlink at this
	// fixed name would otherwise let the repo point the read anywhere on the
	// operator's filesystem. A broken link is a fault and not an absent file,
	// because the convention would give other items and the sync would delete
	// those of the index.
	if isBrokenLink(filepath.Join(root, "catalog.yaml")) {
		return nil, errors.New("catalog.yaml is a link with no target")
	}
	catalogPath, err := ResolveContainedPath(root, "catalog.yaml")
	if err != nil {
		return nil, fmt.Errorf("catalog.yaml: %w", err)
	}
	index, err := readCatalogFile(catalogPath)
	if err != nil {
		return nil, fmt.Errorf("read catalog.yaml: %w", pathCause(err))
	}
	if index.size > maxCatalogFileBytes {
		return nil, fmt.Errorf("catalog.yaml has %d bytes; the limit is %d", index.size, maxCatalogFileBytes)
	}
	var idx CatalogIndex
	dec := yaml.NewDecoder(bytes.NewReader(index.content))
	dec.KnownFields(true)
	// A file with no YAML document gives io.EOF. It is an index with no entry.
	if err := dec.Decode(&idx); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse catalog.yaml: %w", indexKeyError(err))
	}
	if err := checkOneDocument(dec); err != nil {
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

// checkOneDocument returns an error when dec has one more document with content.
// The index is the first document, so the content of another one would have no
// effect. A last "---" with nothing or only comments after it has no content.
func checkOneDocument(dec *yaml.Decoder) error {
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if root := doc.Content[0]; root.Tag != "!!null" || root.Value != "" {
			return fmt.Errorf("line %d: the file has more than one YAML document. Keep only one document", root.Line)
		}
	}
}

// indexKeyError returns an error that names the unknown keys of err. It returns
// err itself when err has no unknown key. A key is text of the author, so it can
// hold a URL with a credential.
func indexKeyError(err error) error {
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) {
		return err
	}
	var keys []string
	for _, text := range typeErr.Errors {
		if m := unknownIndexKey.FindStringSubmatch(text); m != nil {
			// The cut comes after the redaction, which needs the whole URL.
			key := []rune(secretredact.URLs(m[2]))
			if len(key) > maxIndexKeyRunes {
				key = append(key[:maxIndexKeyRunes], '…')
			}
			keys = append(keys, fmt.Sprintf("line %s: the key %q is not known", m[1], string(key)))
		}
	}
	if len(keys) == 0 {
		return err
	}
	more := ""
	if n := len(keys) - maxNamedIndexKeys; n > 0 {
		keys, more = keys[:maxNamedIndexKeys], fmt.Sprintf(" (+%d more)", n)
	}
	return errors.New(strings.Join(keys, "; ") + more + ". Correct or remove each unknown key")
}

// conventionDirs maps each directory of the directory convention to the type of
// its files, in the order of the scan.
var conventionDirs = []struct{ dirName, itemType string }{
	{"pod-templates", "podtemplate"},
	{"plugins", "plugin"},
	{"items", "item"},
	{"jcasc", "jcasc"},
	{"rbac", "rbac"},
	{"pipeline-templates", "pipeline-template"},
}

// IsConventionItem reports whether the directory convention can give an item
// with this spec. Such an item has a YAML file directly in the directory of its
// type, and no other field. False proves that an index file declared the item.
// True proves nothing, because an index file can declare such an item too.
func IsConventionItem(spec *v1alpha1.CatalogItemSpec) bool {
	if spec.DisplayName != "" || spec.Description != "" || spec.Version != "" ||
		len(spec.Tags) > 0 || len(spec.Variables) > 0 || len(spec.Requires) > 0 {
		return false
	}
	dir, name, _ := strings.Cut(spec.Path, "/")
	for _, m := range conventionDirs {
		if m.dirName == dir {
			return m.itemType == string(spec.Type) && !strings.Contains(name, "/") && isYAMLFile(name)
		}
	}
	return false
}

func isYAMLFile(name string) bool {
	ext := filepath.Ext(name)
	return ext == ".yaml" || ext == ".yml"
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
	var items []CatalogIndexItem

	for _, m := range conventionDirs {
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
			if !isYAMLFile(name) {
				continue
			}

			basename := strings.TrimSuffix(name, filepath.Ext(name))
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
