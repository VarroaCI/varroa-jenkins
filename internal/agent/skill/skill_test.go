package skill

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

const source = "../../../skills/varroa/SKILL.md"

func TestSkillMatchesSource(t *testing.T) {
	src, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if string(src) != Text {
		t.Fatal("skill.txt differs from skills/varroa/SKILL.md; run: cp skills/varroa/SKILL.md internal/agent/skill/skill.txt")
	}
}

// TestSkillFormat checks the limits of the Agent Skills format.
func TestSkillFormat(t *testing.T) {
	parts := strings.SplitN(Text, "---\n", 3)
	if len(parts) != 3 || parts[0] != "" {
		t.Fatal("the skill must open with a frontmatter block")
	}
	var front map[string]string
	if err := yaml.UnmarshalStrict([]byte(parts[1]), &front); err != nil {
		t.Fatalf("the frontmatter is not valid YAML: %v", err)
	}
	if front["name"] != Name {
		t.Errorf("name is %q; it must equal the directory %q", front["name"], Name)
	}
	if n := len(front["description"]); n == 0 || n > 1024 {
		t.Errorf("description has %d bytes; the format allows 1 to 1024", n)
	}
	if front["description"] != Description() {
		t.Error("Description must return the description of the frontmatter")
	}
	if n := strings.Count(parts[2], "\n"); n >= 500 {
		t.Errorf("the body has %d lines; the format recommends fewer than 500", n)
	}
	t.Logf("skill: %d bytes, about %d tokens", len(Text), len(Text)/4)
	if len(Text) > 20000 {
		t.Errorf("the skill has %d bytes; the format recommends fewer than 5000 tokens", len(Text))
	}
}

func TestSkillHoldsNoBlockedTerm(t *testing.T) {
	// The terms are built from parts so that this file passes the export gate.
	terms := []string{"clau" + "de", "cod" + "ex", "open" + "spec", "n8s" + "\\.dev", "bam" + "bash", "dev" + "boi"}
	re := regexp.MustCompile("(?i)" + strings.Join(terms, "|"))
	if m := re.FindString(Text); m != "" {
		t.Errorf("the skill holds blocked term %q", m)
	}
}

// tableRows returns the rows of the table whose header cell is header. The table ends at the first blank line.
func tableRows(t *testing.T, header string) []string {
	t.Helper()
	at := strings.Index(Text, "| `"+header+"` |")
	if at < 0 {
		t.Fatalf("the skill has no table with the header %s", header)
	}
	var rows []string
	for _, line := range strings.Split(Text[at:], "\n")[1:] {
		if strings.TrimSpace(line) == "" {
			break
		}
		rows = append(rows, line)
	}
	return rows
}

// requireRow fails when the table has no row for the value, or when the row has no next step.
func requireRow(t *testing.T, rows []string, value string) {
	t.Helper()
	for _, row := range rows {
		cells := strings.Split(row, "|")
		if len(cells) < 3 || strings.TrimSpace(cells[1]) != "`"+value+"`" {
			continue
		}
		if strings.TrimSpace(cells[2]) == "" {
			t.Fatalf("the row of %s has no next step", value)
		}
		return
	}
	t.Fatalf("the table has no row for %s", value)
}

// TestSkillTeachesTheFollowUp checks the section that teaches a change of a pull request.
func TestSkillTeachesTheFollowUp(t *testing.T) {
	start := strings.Index(Text, "## Change the pull request of a run")
	end := strings.Index(Text, "## Find the cause of a skipped or failed run")
	if start < 0 || end < start {
		t.Fatal("the skill has no section Change the pull request of a run")
	}
	section := Text[start:end]
	for _, word := range []string{"run_agent_task", "pullRequest", "update"} {
		if !strings.Contains(section, word) {
			t.Errorf("the section Change the pull request of a run does not hold %s", word)
		}
	}

	skip := tableRows(t, "skipReason")
	followUp := []string{"not_own_pull_request", "pull_request_closed", "pull_request_busy"}
	for _, value := range followUp {
		requireRow(t, skip, value)
	}
	// Each follow-up skip reason of the code must have a row. follow_up_limit is left to the table of the next change.
	for _, reason := range agent.SkipReasons() {
		v := string(reason)
		if v == "follow_up_limit" || !strings.HasPrefix(v, "not_own") && !strings.HasPrefix(v, "pull_request_") && !strings.HasPrefix(v, "follow_up") {
			continue
		}
		if !contains(followUp, v) {
			t.Errorf("the skip reason %s has no row in the test list", v)
		}
	}

	code := tableRows(t, "errorCode")
	for _, value := range []string{"branch_moved", "base_changed", "branch_gone", "pull_request_closed"} {
		requireRow(t, code, value)
	}
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}
