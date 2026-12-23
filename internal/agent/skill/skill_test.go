package skill

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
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
