package bus

import (
	"encoding/base64"
	"testing"
)

// TestControllerLogReplyFitsTheListBudget pins that a full base64 log reply,
// with its JSON envelope, stays under the list page budget.
func TestControllerLogReplyFitsTheListBudget(t *testing.T) {
	if got := base64.StdEncoding.EncodedLen(ControllerLogReplyBytes) + 1024; got > ListPageBudget {
		t.Errorf("encoded log reply = %d bytes, want at most ListPageBudget %d", got, ListPageBudget)
	}
	if ControllerLogReplyBytes >= ControllerLogReadBytes {
		t.Errorf("ControllerLogReplyBytes = %d must be below ControllerLogReadBytes = %d",
			ControllerLogReplyBytes, ControllerLogReadBytes)
	}
}
