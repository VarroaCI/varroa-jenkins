package recordstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestHandleRunNoteDismissRefusesAMalformedRequest asserts a request with no
// valid note id, no valid run id, or no actor answers invalid_request before
// any database call, so the test needs no Postgres.
func TestHandleRunNoteDismissRefusesAMalformedRequest(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	for name, body := range map[string]string{
		"not json":    `{`,
		"bad note id": `{"note_id":"nope","run_id":"` + uuid.NewString() + `","actor":"alice"}`,
		"bad run id":  `{"note_id":"` + uuid.NewString() + `","run_id":"nope","actor":"alice"}`,
		"no actor":    `{"note_id":"` + uuid.NewString() + `","run_id":"` + uuid.NewString() + `"}`,
		"empty input": `{}`,
	} {
		var resp RunNoteDismissResponse
		if err := json.Unmarshal(handleRunNoteDismiss(nil, logger, []byte(body)), &resp); err != nil {
			t.Fatalf("%s: decode reply: %v", name, err)
		}
		if resp.Error != RunNoteDismissErrInvalidRequest || resp.Changed {
			t.Errorf("%s: reply = %+v, want invalid_request and no change", name, resp)
		}
	}
}

// TestDismissRunNoteKeepsTheFirstRecord asserts a dismiss writes the actor
// and a time, and a repeat by another person changes nothing.
func TestDismissRunNoteKeepsTheFirstRecord(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	runID, _ := seedNoteRun(t, db, time.Now().UTC())
	posted, err := PostRunNote(ctx, pool, RunNotePostRequest{RunID: runID.String(), Principal: "alice", Body: "note"})
	if err != nil || posted.Note == nil {
		t.Fatalf("post note = %+v, %v", posted, err)
	}
	noteID := posted.Note.ID.String()

	first, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: noteID, RunID: runID.String(), Actor: "bob"})
	if err != nil {
		t.Fatalf("first dismiss: %v", err)
	}
	if !first.Changed || first.Note == nil || first.Note.DismissedBy == nil || *first.Note.DismissedBy != "bob" || first.Note.DismissedAt == nil {
		t.Fatalf("first dismiss = %+v, want a record for bob", first)
	}

	again, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: noteID, RunID: runID.String(), Actor: "carol"})
	if err != nil {
		t.Fatalf("repeat dismiss: %v", err)
	}
	if again.Changed || again.Note == nil || *again.Note.DismissedBy != "bob" {
		t.Fatalf("repeat dismiss = %+v, want no change and bob kept", again)
	}
}

// TestRestoreRunNoteClearsTheRecord asserts a restore clears the record, and
// a restore of a note with no record changes nothing.
func TestRestoreRunNoteClearsTheRecord(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	runID, _ := seedNoteRun(t, db, time.Now().UTC())
	posted, err := PostRunNote(ctx, pool, RunNotePostRequest{RunID: runID.String(), Principal: "alice", Body: "note"})
	if err != nil || posted.Note == nil {
		t.Fatalf("post note = %+v, %v", posted, err)
	}
	noteID := posted.Note.ID.String()
	if _, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: noteID, RunID: runID.String(), Actor: "bob"}); err != nil {
		t.Fatalf("dismiss: %v", err)
	}

	restored, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: noteID, RunID: runID.String(), Actor: "bob", Restore: true})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !restored.Changed || restored.Note == nil || restored.Note.DismissedBy != nil || restored.Note.DismissedAt != nil {
		t.Fatalf("restore = %+v, want the record cleared", restored)
	}

	noRecord, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: noteID, RunID: runID.String(), Actor: "bob", Restore: true})
	if err != nil {
		t.Fatalf("restore with no record: %v", err)
	}
	if noRecord.Changed || noRecord.Note == nil {
		t.Fatalf("restore with no record = %+v, want no change", noRecord)
	}
}

// TestDismissRunNoteRefusesANoteOfAnotherRun asserts the note must belong to
// the named run. A note id on another run answers not_found and writes
// nothing.
func TestDismissRunNoteRefusesANoteOfAnotherRun(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	runA, _ := seedNoteRun(t, db, time.Now().UTC())
	runB, _ := seedNoteRun(t, db, time.Now().UTC())
	posted, err := PostRunNote(ctx, pool, RunNotePostRequest{RunID: runA.String(), Principal: "alice", Body: "note"})
	if err != nil || posted.Note == nil {
		t.Fatalf("post note = %+v, %v", posted, err)
	}

	resp, err := DismissRunNote(ctx, pool, RunNoteDismissRequest{NoteID: posted.Note.ID.String(), RunID: runB.String(), Actor: "bob"})
	if err != nil {
		t.Fatalf("dismiss on another run: %v", err)
	}
	if resp.Error != RunNoteDismissErrNotFound || resp.Changed {
		t.Fatalf("dismiss on another run = %+v, want not_found", resp)
	}
}
