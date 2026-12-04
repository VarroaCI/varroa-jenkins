// Package recordstore: the run note dismiss writer. The BFF asks the recorder
// to hide a note from the build page, or to restore it. The recorder is the
// only writer of the dismiss columns of varroa.run_notes.
package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// runNoteDismissQueueGroup is the queue group the note dismiss responder
// subscribes with, so one recorder replica answers each request.
const runNoteDismissQueueGroup = "recorder"

// runNoteDismissTimeout bounds one note dismiss request's database work.
const runNoteDismissTimeout = 4 * time.Second

// The error codes a note dismiss request answers. Each one is a fixed
// string, so the BFF maps it to an HTTP status without reading a message.
const (
	RunNoteDismissErrInvalidRequest = "invalid_request"
	RunNoteDismissErrNotFound       = "not_found"
	RunNoteDismissErrInternal       = "internal"
)

// RunNoteDismissRequest is the request body on bus.RunNoteDismissSubject.
// Actor is the person the record names. Restore clears the record instead
// of setting it.
type RunNoteDismissRequest struct {
	NoteID  string `json:"note_id"`
	RunID   string `json:"run_id"`
	Actor   string `json:"actor"`
	Restore bool   `json:"restore,omitempty"`
}

// RunNoteDismissResponse is the reply body. Changed is true when the write
// changed the row. Note holds the stored row after the write. Error is set
// for a refusal or a fault.
type RunNoteDismissResponse struct {
	Changed bool     `json:"changed"`
	Note    *RunNote `json:"note,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// RegisterRunNoteDismissResponder answers note dismiss requests on the dismiss
// subject.
func RegisterRunNoteDismissResponder(conn *bus.Conn, pool *pgxpool.Pool, logger *slog.Logger) (*bus.Responder, error) {
	if logger == nil {
		logger = slog.Default()
	}
	handler := func(data []byte) []byte {
		return handleRunNoteDismiss(pool, logger, data)
	}
	return conn.ServeRequests(bus.RunNoteDismissSubject, runNoteDismissQueueGroup, handler)
}

// handleRunNoteDismiss decodes one request, writes the record, and answers
// the reply body. A request that fails validation writes nothing.
func handleRunNoteDismiss(pool *pgxpool.Pool, logger *slog.Logger, data []byte) []byte {
	var req RunNoteDismissRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("run note dismiss request decode failed", "error", err)
		return marshalRunNoteDismiss(logger, RunNoteDismissResponse{Error: RunNoteDismissErrInvalidRequest})
	}
	if _, err := uuid.Parse(req.NoteID); err != nil {
		return marshalRunNoteDismiss(logger, RunNoteDismissResponse{Error: RunNoteDismissErrInvalidRequest})
	}
	if _, err := uuid.Parse(req.RunID); err != nil || req.Actor == "" {
		return marshalRunNoteDismiss(logger, RunNoteDismissResponse{Error: RunNoteDismissErrInvalidRequest})
	}

	ctx, cancel := context.WithTimeout(context.Background(), runNoteDismissTimeout)
	defer cancel()
	resp, err := DismissRunNote(ctx, pool, req)
	if err != nil {
		logger.Error("run note dismiss write failed", "note_id", req.NoteID, "restore", req.Restore, "error", err)
		return marshalRunNoteDismiss(logger, RunNoteDismissResponse{Error: RunNoteDismissErrInternal})
	}
	logger.Info("run note dismiss", "note_id", req.NoteID, "run_id", req.RunID, "restore", req.Restore,
		"actor", req.Actor, "changed", resp.Changed, "error", resp.Error)
	return marshalRunNoteDismiss(logger, resp)
}

// DismissRunNote writes or clears the dismiss record of one note in one
// transaction. It locks the note row first and checks that the note belongs
// to the named run. A dismiss keeps an existing record, so a repeat changes
// nothing and answers the first person. A restore with no record changes
// nothing. A note the store does not hold on that run answers not_found.
func DismissRunNote(ctx context.Context, pool *pgxpool.Pool, req RunNoteDismissRequest) (RunNoteDismissResponse, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return RunNoteDismissResponse{}, fmt.Errorf("begin run note dismiss: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	note, err := scanOneRunNote(tx.QueryRow(ctx, `
		SELECT `+runNoteColumns+` FROM varroa.run_notes
		WHERE id = $1 AND run_id = $2
		FOR UPDATE
	`, req.NoteID, req.RunID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RunNoteDismissResponse{Error: RunNoteDismissErrNotFound}, nil
	}
	if err != nil {
		return RunNoteDismissResponse{}, fmt.Errorf("read run note for dismiss: %w", err)
	}

	switch {
	case req.Restore:
		if note.DismissedAt == nil {
			return RunNoteDismissResponse{Note: &note}, nil
		}
		note, err = scanOneRunNote(tx.QueryRow(ctx, `
			UPDATE varroa.run_notes SET dismissed_by = NULL, dismissed_at = NULL
			WHERE id = $1
			RETURNING `+runNoteColumns, req.NoteID))
	case note.DismissedAt != nil:
		return RunNoteDismissResponse{Note: &note}, nil
	default:
		note, err = scanOneRunNote(tx.QueryRow(ctx, `
			UPDATE varroa.run_notes SET dismissed_by = $2, dismissed_at = now()
			WHERE id = $1
			RETURNING `+runNoteColumns, req.NoteID, req.Actor))
	}
	if err != nil {
		return RunNoteDismissResponse{}, fmt.Errorf("write run note dismiss: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return RunNoteDismissResponse{}, fmt.Errorf("commit run note dismiss: %w", err)
	}
	return RunNoteDismissResponse{Changed: true, Note: &note}, nil
}

// marshalRunNoteDismiss encodes a reply body. An encode failure answers a
// fixed error body, so the requester never waits for a timeout.
func marshalRunNoteDismiss(logger *slog.Logger, resp RunNoteDismissResponse) []byte {
	data, err := json.Marshal(resp)
	if err != nil {
		logger.Error("run note dismiss reply encode failed", "error", err)
		return []byte(`{"error":"internal"}`)
	}
	return data
}
