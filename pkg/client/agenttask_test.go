package client

import (
	"encoding/json"
	"testing"
)

// TestRunRequestOfAFollowUp proves that a generated request can name a pull
// request and ask for an update.
func TestRunRequestOfAFollowUp(t *testing.T) {
	number, update := 58, true
	for want, body := range map[string]RunAgentTaskJSONRequestBody{
		`{"pullRequest":58}`:               {PullRequest: &number},
		`{"pullRequest":58,"update":true}`: {PullRequest: &number, Update: &update},
	} {
		if got, err := json.Marshal(body); err != nil || string(got) != want {
			t.Errorf("request = %s, %v; want %s", got, err, want)
		}
	}
}
