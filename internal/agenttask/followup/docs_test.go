package followup

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// notOfARun lists the skip reasons that no door of this version writes to a run.
var notOfARun = []string{"budget_day", "data_sharing_none", "provider_unavailable", "follow_up_limit"}

// TestDocsNameEachRefusal checks that the pages name each skip reason of a run and each
// code that a push can end with. A reason or a code that a page omits fails the test.
func TestDocsNameEachRefusal(t *testing.T) {
	runs := readDoc(t, "docs/agents/agent-task-runs.md")
	pulls := readDoc(t, "docs/agents/agent-task-pull-requests.md")
	for _, reason := range agent.SkipReasons() {
		if slices.Contains(notOfARun, string(reason)) {
			continue
		}
		if quoted := "`" + string(reason) + "`"; !strings.Contains(runs, quoted) && !strings.Contains(pulls, quoted) {
			t.Errorf("no page names the skip reason %s in backticks", reason)
		}
	}
	for _, code := range agent.ErrorCodes() {
		if _, _, ok := PushEnd(string(code)); !ok {
			continue
		}
		if !strings.Contains(pulls, "`"+string(code)+"`") {
			t.Errorf("docs/agents/agent-task-pull-requests.md does not name the push code %s in backticks", code)
		}
	}
}

// readDoc reads one page of the repository. The test runs in its package directory.
func readDoc(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
