package api

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// localTargetCall matches a call to a constructor that makes a local target.
var localTargetCall = regexp.MustCompile(`\bLocal(ControllerTarget|Target)\(`)

// localTargetFiles lists the production files that may call LocalTarget or
// LocalControllerTarget. Each entry is a path under internal/. Every file here
// serves the local cluster alone, or defines the constructor. A member
// controller must never get a local target, because its labels live on its
// own cluster. Add a file here only when its path is local by construction.
var localTargetFiles = map[string]bool{
	"api/authorizer.go":            true, // defines LocalTarget and the activity check of the local cluster
	"api/controller_target.go":     true, // the local branch of ControllerTarget
	"api/handlers_fleetplugins.go": true, // local rows of the fleet plugin read only
	"mcp/proxy.go":                 true, // reads deps.Store, which holds local controllers only
	"mcp/tools_controllers.go":     true, // get_controller_logs reads deps.Store only
	"rbac/controller_target.go":    true, // defines LocalControllerTarget
	"rbac/resolver.go":             true, // the resolver's own informer and the operator's own cluster
}

// TestLocalTargetOnlyInLocalFiles fails when a file outside localTargetFiles
// calls LocalTarget or LocalControllerTarget. It also fails when a listed file
// no longer calls one, so the list stays exact.
func TestLocalTargetOnlyInLocalFiles(t *testing.T) {
	dirs := []string{".", "../mcp", "../rbac"}
	found := map[string]bool{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("read %s/%s: %v", dir, name, err)
			}
			if !localTargetCall.Match(src) {
				continue
			}
			key := filepath.Base(dir) + "/" + name
			if dir == "." {
				key = "api/" + name
			}
			found[key] = true
			if !localTargetFiles[key] {
				t.Errorf("%s calls LocalTarget or LocalControllerTarget; a member controller must never get a local target. Use ControllerTarget, ObjectTarget, or NamespaceTarget instead, or list the file in localTargetFiles if it is local by construction", key)
			}
		}
	}
	var stale []string
	for key := range localTargetFiles {
		if !found[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	for _, key := range stale {
		t.Errorf("localTargetFiles lists %s, which no longer calls a local target; remove it", key)
	}
}
