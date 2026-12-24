package startreq

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// The forge events that can start a run. The rules of a task accept the same
// names in a forge trigger.
const (
	EventPullRequestOpened      = "pull_request.opened"
	EventPullRequestSynchronize = "pull_request.synchronize"
	EventPullRequestReopened    = "pull_request.reopened"
	EventIssueCommentCreated    = "issue_comment.created"
	EventPush                   = "push"
)

// maxPrompt is the largest part of a prompt that a run gets.
const maxPrompt = 4 << 10

// ForgeInputs is the inputs object of a run that a forge event starts. Each key
// is always present. A comment event has no commit until the start check reads
// the pull request.
type ForgeInputs struct {
	Forge      string `json:"forge"`
	Repository string `json:"repository"`
	Event      string `json:"event"`
	Number     int    `json:"number"`
	HeadSHA    string `json:"head_sha"`
	HeadRef    string `json:"head_ref"`
	BaseSHA    string `json:"base_sha"`
	BaseRef    string `json:"base_ref"`
	Sender     string `json:"sender"`
	Fork       bool   `json:"fork"`
	// Prompt is the text below the command line of a comment.
	Prompt   string `json:"prompt"`
	Delivery string `json:"delivery"`
}

// Map returns the inputs of a start request. It cuts the prompt at 4 KiB.
func (f ForgeInputs) Map() (map[string]any, error) {
	f.Prompt = cutPrompt(f.Prompt)
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("encode the forge inputs: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("encode the forge inputs: %w", err)
	}
	return out, nil
}

// ReadForgeInputs decodes the inputs of a forge start request. Its error holds no
// input value.
func ReadForgeInputs(inputs map[string]any) (ForgeInputs, error) {
	var out ForgeInputs
	raw, err := json.Marshal(inputs)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		return ForgeInputs{}, fmt.Errorf("the forge inputs do not decode")
	}
	return out, nil
}

// CutText returns the first 4 KiB of a text of a person.
func CutText(s string) string { return cutPrompt(s) }

func cutPrompt(s string) string {
	if len(s) <= maxPrompt {
		return s
	}
	n := maxPrompt
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
