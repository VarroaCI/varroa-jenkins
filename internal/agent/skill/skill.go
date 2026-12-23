// Package skill holds the Agent Skill that teaches a client the work with
// Varroa. skills/varroa/SKILL.md is the source. skill.txt is its byte copy, and
// a test fails when the two differ.
package skill

import (
	_ "embed"
	"strings"
)

// Name is the name of the skill and of its directory.
const Name = "varroa"

// URI is the MCP resource URI of the skill. The form is the one of the MCP
// skills extension.
const URI = "skill://" + Name + "/SKILL.md"

// Text is the skill file, frontmatter included.
//
//go:embed skill.txt
var Text string

// Description is the description of the frontmatter. A client reads it to
// decide when to load the skill.
func Description() string {
	return field("description")
}

// field returns a one-line value of the frontmatter, or an empty string.
func field(key string) string {
	for i, line := range strings.Split(Text, "\n") {
		if i > 0 && line == "---" {
			break
		}
		if v, ok := strings.CutPrefix(line, key+": "); ok {
			return v
		}
	}
	return ""
}
