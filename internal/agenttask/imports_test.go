package agenttask_test

import (
	"os/exec"
	"strings"
	"testing"
)

// TestAgentTaskImportsNoMCPOrAPI proves that the packages of a task stay below
// the MCP and HTTP layers. The operator and the agent runner import them, and
// those components serve no route.
func TestAgentTaskImportsNoMCPOrAPI(t *testing.T) {
	const module = "github.com/varroaci/varroa-jenkins"
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, module+"/internal/agenttask/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	seen := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		seen++
		for _, imp := range fields[1:] {
			for _, banned := range []string{module + "/internal/mcp", module + "/internal/api"} {
				if imp == banned || strings.HasPrefix(imp, banned+"/") {
					t.Errorf("%s imports %s", fields[0], imp)
				}
			}
		}
	}
	if seen < 2 {
		t.Errorf("go list named %d packages, so this test checks the wrong path", seen)
	}
}
