package agent_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestAgentImportsNoMCPOrAPI proves the agent packages stay below the MCP and
// HTTP layers. The loop reaches a tool only through its ToolHost, so an import
// of mcp or api would let the loop bypass the host and the grant check.
func TestAgentImportsNoMCPOrAPI(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`,
		"github.com/varroaci/varroa-jenkins/internal/agent/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	banned := []string{
		"github.com/varroaci/varroa-jenkins/internal/mcp",
		"github.com/varroaci/varroa-jenkins/internal/api",
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		for _, imp := range fields[1:] {
			for _, b := range banned {
				if strings.HasPrefix(imp, b) {
					t.Errorf("%s imports %s", fields[0], imp)
				}
			}
		}
	}
}

// TestSubstrateClientImports proves that only the sandbox adapter imports the
// copied Agent Substrate client in non-test code, and that no file imports the
// upstream module. The upstream module moves the Kubernetes and gRPC versions
// of this repository.
func TestSubstrateClientImports(t *testing.T) {
	const (
		module   = "github.com/varroaci/varroa-jenkins"
		adapter  = module + "/internal/agent/sandbox/substrate"
		client   = adapter + "/ateapi"
		upstream = "go.ate.dev/substrate"
	)
	// The -e flag keeps the package in the list when an import does not resolve.
	out, err := exec.Command("go", "list", "-e", "-f",
		`{{.ImportPath}}|{{join .Imports " "}}|{{join .TestImports " "}} {{join .XTestImports " "}}`, module+"/...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	adapterSeen := false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			t.Fatalf("go list printed %q", line)
		}
		pkg, imports, testImports := parts[0], strings.Fields(parts[1]), strings.Fields(parts[2])
		if slices.Contains(imports, client) {
			if pkg == adapter {
				adapterSeen = true
			} else if !strings.HasPrefix(pkg, adapter+"/") {
				t.Errorf("%s imports %s", pkg, client)
			}
		}
		for _, imp := range append(imports, testImports...) {
			if imp == upstream || strings.HasPrefix(imp, upstream+"/") {
				t.Errorf("%s imports %s", pkg, imp)
			}
		}
	}
	if !adapterSeen {
		t.Errorf("%s does not import %s, so this test checks the wrong path", adapter, client)
	}
}
