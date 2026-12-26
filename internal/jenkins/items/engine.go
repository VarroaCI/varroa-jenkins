package items

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/jenkins"
)

// DeferredDeletion records an item whose deletion was deferred because a build
// is running.
type DeferredDeletion struct {
	Path   string
	Reason string
}

// ApplyResult holds the outcome of an Apply call.
type ApplyResult struct {
	DeferredDeletions []DeferredDeletion
	Written           int
	Skipped           int
	// Failed lists each item that Jenkins refused. The walk continues past
	// a refused item, so one apply can report several failures.
	Failed []*ItemError
	// CacheError is the failure to read or write the managed-items cache. A
	// failed read applies every declared item, deletes nothing, and does not
	// save the cache. A failed write keeps the previous cache file. The next
	// apply writes every item again when the cache is missing.
	CacheError error
	// RemovalReached is true when the walk reached the remove step with a
	// readable cache. A failed cache read leaves it false and deletes nothing.
	RemovalReached bool
}

// FailureText joins the refusals of Failed into one message, separated by "; ".
func (r *ApplyResult) FailureText() string {
	parts := make([]string, 0, len(r.Failed))
	for _, f := range r.Failed {
		parts = append(parts, f.Error())
	}
	return strings.Join(parts, "; ")
}

// Engine manages Jenkins items based on items.yaml declarations.
type Engine struct {
	client *jenkins.Client
	// managedFile is the path of the managed-items cache.
	managedFile string
}

// NewEngine creates an items engine that keeps its managed-items cache at managedFile.
func NewEngine(client *jenkins.Client, managedFile string) *Engine {
	return &Engine{client: client, managedFile: managedFile}
}

// Apply processes an items YAML manifest and reconciles Jenkins items.
func (e *Engine) Apply(ctx context.Context, yamlContent string) (*ApplyResult, error) {
	manifest, err := Parse(yamlContent)
	if err != nil {
		return nil, fmt.Errorf("parse items: %w", err)
	}

	// Auto-create root path if it doesn't exist.
	if manifest.Root != "" {
		if err := e.ensureRootPath(ctx, manifest.Root); err != nil {
			return nil, fmt.Errorf("ensure root path %s: %w", manifest.Root, err)
		}
	}

	strategy := manifest.EffectiveRemoveStrategy()

	return e.applyIncremental(ctx, manifest, strategy)
}

// ensureRootPath creates the root folder hierarchy if it doesn't exist.
func (e *Engine) ensureRootPath(ctx context.Context, root string) error {
	parts := strings.Split(strings.Trim(root, "/"), "/")
	var currentPath string
	for _, part := range parts {
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath = currentPath + "/" + part
		}
		_, exists, err := e.client.GetItemConfig(ctx, currentPath)
		if err != nil {
			return fmt.Errorf("check root %s: %w", currentPath, err)
		}
		if !exists {
			folderXML := `<?xml version="1.0" encoding="UTF-8"?><com.cloudbees.hudson.plugins.folder.Folder plugin="cloudbees-folder"><properties/></com.cloudbees.hudson.plugins.folder.Folder>`
			if err := e.client.CreateItem(ctx, currentPath, "com.cloudbees.hudson.plugins.folder.Folder", folderXML); err != nil {
				return fmt.Errorf("create root folder %s: %w", currentPath, err)
			}
		}
	}
	return nil
}

// The steps that fail an item apply. ItemError.Op holds one of them.
const (
	ItemOpCreate   = "create"
	ItemOpUpdate   = "update"
	ItemOpGenerate = "generate config.xml for"
	ItemOpCheck    = "check existence of"
)

// ItemError is the failure of one declared item. Path is the full item path.
// Op names the step that failed.
type ItemError struct {
	Op   string
	Path string
	Err  error
}

func (e *ItemError) Error() string { return fmt.Sprintf("%s %s: %v", e.Op, e.Path, e.Err) }

// Refusal reports whether the failed step judged the item itself. A check of
// existence fails on the connection instead, so it does not name the item.
func (e *ItemError) Refusal() bool {
	return e.Op == ItemOpCreate || e.Op == ItemOpUpdate || e.Op == ItemOpGenerate
}

// Unwrap returns the underlying error.
func (e *ItemError) Unwrap() error { return e.Err }

// applyIncremental walks each item, creates or updates, then handles remove.
// A failed cache read or save sets res.CacheError. A failed read deletes
// nothing and saves nothing, because the record of managed items is unknown.
// A failed read leaves res.RemovalReached false.
// All strategies (NONE, SYNC, REMOVE_SUPPORTED, REMOVE_ALL) use create/update
// in place for declared items and remove only mite-managed items no longer
// declared. Declared items are NEVER delete-recreated.
//
// A refused item (generate, create, or update) does not stop the walk. It is
// recorded in res.Failed, and it stays in the cache, so the remove
// step does not delete a live item. The descendants of a refused generate or
// create are skipped and stay in the cache too, because the parent
// refusal covers them. A failed check of existence and a cancelled context abort the walk with
// an error. An aborted walk saves only the items that it created.
func (e *Engine) applyIncremental(ctx context.Context, manifest *Manifest, strategy string) (*ApplyResult, error) {
	res := &ApplyResult{}
	prev, loadErr := e.loadManaged()
	if loadErr != nil {
		prev = map[string]string{}
		res.CacheError = loadErr
	}
	next := make(map[string]string)
	flattened := manifest.Flatten()
	if loadErr == nil {
		if err := e.dropChangedHashes(flattened, prev); err != nil {
			return nil, err
		}
	}
	var failedCreates, created []string
	// abort ends the walk. It records each created item with no hash, so the
	// next walk writes the item or removes it. An unknown cache is not saved.
	abort := func(err error) (*ApplyResult, error) {
		if loadErr != nil || len(created) == 0 {
			return nil, err
		}
		for _, path := range created {
			if _, ok := prev[path]; !ok {
				prev[path] = ""
			}
		}
		return nil, errors.Join(err, e.saveManaged(prev))
	}

	for _, ip := range flattened {
		if err := ctx.Err(); err != nil {
			return abort(err)
		}
		if underFailedCreate(ip.Path, failedCreates) {
			keepPrevious(next, prev, ip.Path)
			continue
		}

		configXML, err := GenerateConfigXML(ip.Item)
		if err != nil {
			res.Failed = append(res.Failed, &ItemError{Op: ItemOpGenerate, Path: ip.Path, Err: err})
			failedCreates = append(failedCreates, ip.Path)
			keepPrevious(next, prev, ip.Path)
			continue
		}
		h := hashConfig(configXML)

		_, exists, err := e.client.GetItemConfig(ctx, ip.Path)
		if err != nil {
			return abort(&ItemError{Op: ItemOpCheck, Path: ip.Path, Err: err})
		}

		if exists && prev[ip.Path] == h {
			res.Skipped++
		} else if exists {
			if err := e.client.UpdateItemConfig(ctx, ip.Path, configXML); err != nil {
				res.Failed = append(res.Failed, &ItemError{Op: ItemOpUpdate, Path: ip.Path, Err: err})
				keepPrevious(next, prev, ip.Path)
				continue
			}
			res.Written++
		} else {
			if err := e.client.CreateItem(ctx, ip.Path, ip.Item.JenkinsClass(), configXML); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					// Jenkins can complete a create whose answer is lost.
					created = append(created, ip.Path)
					return abort(ctxErr)
				}
				res.Failed = append(res.Failed, &ItemError{Op: ItemOpCreate, Path: ip.Path, Err: err})
				failedCreates = append(failedCreates, ip.Path)
				keepPrevious(next, prev, ip.Path)
				continue
			}
			created = append(created, ip.Path)
			res.Written++
		}
		next[ip.Path] = h
	}

	// NONE: never remove anything.
	// SYNC/REMOVE_ALL/REMOVE_SUPPORTED: remove mite-managed items no longer
	// declared. Under the current cache-scoped implementation all three share
	// the same removal set (the managed cache only contains mite-authored
	// items, all of which are supported types). The distinction is preserved
	// so adding unmanaged-item listing later differentiates them.
	// A retained path is outside this apply: its managed items stay in the
	// cache with their previous hash, so the remove step below keeps them.
	// The retain and remove steps run only when the cache is known. An unknown
	// cache never deletes an item.
	if loadErr == nil {
		res.RemovalReached = true
		for path, h := range prev {
			if _, declared := next[path]; !declared && manifest.retains(path) {
				next[path] = h
			}
		}

		if strategy != string(RemoveNone) {
			if err := e.removeUndeclared(ctx, next, prev, res); err != nil {
				return abort(fmt.Errorf("remove undeclared: %w", err))
			}
		}

		res.CacheError = e.saveManaged(next)
	}
	return res, nil
}

// dropChangedHashes empties the hash of each managed item that the walk will
// write, in managed and on disk, before the first write. An aborted walk or a
// crash then leaves no hash that Jenkins does not hold, so the next walk writes
// the item again. The path stays, because the remove step reads it. An empty
// hash equals no config.
func (e *Engine) dropChangedHashes(items []ItemPath, managed map[string]string) error {
	changed := false
	for _, ip := range items {
		old, ok := managed[ip.Path]
		if !ok || old == "" {
			continue
		}
		configXML, err := GenerateConfigXML(ip.Item)
		if err != nil || hashConfig(configXML) == old {
			continue // the walk reports the generate error
		}
		managed[ip.Path] = ""
		changed = true
	}
	if !changed {
		return nil
	}
	return e.saveManaged(managed)
}

// DropHashes empties the hash of each managed item that yamlContent declares,
// so the next walk of yamlContent writes each of them again. Any other path
// keeps its hash, because that walk does not write it. A manifest that does not
// parse names no path, so every hash goes.
//
// A failed read is an error: the walk can read the old hashes after it. A
// missing or corrupt cache is none, because the walk then has no hash to use.
func (e *Engine) DropHashes(yamlContent string) error {
	managed, err := e.loadManaged()
	if pathErr := (*fs.PathError)(nil); errors.As(err, &pathErr) {
		return err
	}
	declared := map[string]bool{}
	manifest, parseErr := Parse(yamlContent)
	if parseErr == nil {
		for _, ip := range manifest.Flatten() {
			declared[ip.Path] = true
		}
	}
	changed := false
	for path, h := range managed {
		if h != "" && (parseErr != nil || declared[path]) {
			managed[path] = ""
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return e.saveManaged(managed)
}

// underFailedCreate reports whether path is a refused create or lies below one.
func underFailedCreate(path string, failedCreates []string) bool {
	for _, fc := range failedCreates {
		if path == fc || strings.HasPrefix(path, fc+"/") {
			return true
		}
	}
	return false
}

// keepPrevious copies the previous managed hash of path into next, when one
// exists. The remove step then keeps an item that the apply did not write.
func keepPrevious(next, prev map[string]string, path string) {
	if h, ok := prev[path]; ok {
		next[path] = h
	}
}

// removeUndeclared deletes managed items not in the current manifest.
// It mutates next and res IN PLACE — do NOT copy next defensively or
// the retention behavior for deferred deletions will be silently dropped.
func (e *Engine) removeUndeclared(ctx context.Context, next, prev map[string]string, res *ApplyResult) error {
	for path := range prev {
		if _, declared := next[path]; declared {
			continue
		}
		building, err := e.client.IsItemBuilding(ctx, path)
		if building {
			reason := "build in progress"
			if err != nil {
				reason = "build-state unknown: " + err.Error()
			}
			res.DeferredDeletions = append(res.DeferredDeletions, DeferredDeletion{Path: path, Reason: reason})
			next[path] = prev[path]
			continue
		}
		if err := e.client.DeleteItem(ctx, path); err != nil {
			if errors.Is(err, jenkins.ErrItemNotFound) {
				continue
			}
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}

// Forget removes path and every managed item below it from the managed-items
// cache. The mite calls it after an approved delete, so a later apply does not
// delete an item that a user creates again at that path. A failed read changes
// nothing. A path that is not in the cache writes nothing.
func (e *Engine) Forget(path string) error {
	m, err := e.loadManaged()
	if err != nil {
		return err
	}
	changed := false
	for p := range m {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(m, p)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return e.saveManaged(m)
}

// loadManaged reads the managed-items cache from disk. A missing file is an
// empty cache. Any other read failure, and any content that is not a JSON
// object of path-to-hash strings, is an error. A 0-byte file and a JSON null
// are errors.
func (e *Engine) loadManaged() (map[string]string, error) {
	data, err := os.ReadFile(e.managedFile)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read managed-items cache %s: %w", e.managedFile, err)
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("read managed-items cache %s: %w", e.managedFile, err)
	}
	if m == nil {
		return nil, fmt.Errorf("read managed-items cache %s: content is null, want a JSON object", e.managedFile)
	}
	return m, nil
}

// saveManaged replaces the managed-items cache on disk. It writes a temporary
// file in the same directory, syncs it, and renames it over the cache, so a
// failed write leaves the previous cache file in place. It returns every
// failure, wrapped with the cache path.
func (e *Engine) saveManaged(m map[string]string) error {
	wrap := func(err error) error {
		return fmt.Errorf("save managed-items cache %s: %w", e.managedFile, err)
	}
	dir := filepath.Dir(e.managedFile)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return wrap(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return wrap(err)
	}
	f, err := os.CreateTemp(dir, ".managed-items-*.tmp")
	if err != nil {
		return wrap(err)
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, e.managedFile)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return wrap(err)
	}
	return nil
}

// hashConfig returns the SHA-256 hex digest of configXML.
func hashConfig(xml string) string {
	sum := sha256.Sum256([]byte(xml))
	return hex.EncodeToString(sum[:])
}
