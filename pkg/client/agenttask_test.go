package client

import (
	"encoding/json"
	"testing"
)

// TestRunRequestOfAFollowUp checks the JSON of a run request with a pull request number.
func TestRunRequestOfAFollowUp(t *testing.T) {
	number := 58
	raw, err := json.Marshal(RunAgentTaskJSONRequestBody{PullRequest: &number})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"pullRequest":58}` {
		t.Errorf("body = %s, want {\"pullRequest\":58}", raw)
	}
}
