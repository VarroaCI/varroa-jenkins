package triggerwait

import "testing"

// TestRecordBoundMatchesTheDocs pins the bound that docs/varroactl.md
// names. A change to a budget fails here, so the docs change with it.
func TestRecordBoundMatchesTheDocs(t *testing.T) {
	if got, want := RecordBound.String(), "7m30s"; got != want {
		t.Fatalf("RecordBound = %s, want %s", got, want)
	}
	if RecordBound <= ReadyWait+NotFoundWait {
		t.Fatalf("RecordBound %s must exceed ReadyWait+NotFoundWait %s", RecordBound, ReadyWait+NotFoundWait)
	}
}
