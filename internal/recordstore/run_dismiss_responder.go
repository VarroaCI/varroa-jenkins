// Package recordstore: the run dismiss writer. The BFF asks the recorder to
// dismiss a failed run from the Needs attention list, or to restore it. The
// recorder is the only writer of runs.dismissed_by and runs.dismissed_at.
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

// runDismissQueueGroup is the queue group the dismiss responder subscribes
// with, so one recorder replica answers each request.
const runDismissQueueGroup = "recorder"

// runDismissTimeout bounds one dismiss request's database work.
const runDismissTimeout = 4 * time.Second

// The error codes a dismiss request answers. Each one is a fixed string, so
// the BFF maps it to an HTTP status without reading a message.
const (
	RunDismissErrInvalidRequest = "invalid_request"
	RunDismissErrNotFound       = "not_found"
	RunDismissErrNotFailed      = "not_failed"
	RunDismissErrInternal       = "internal"
)

// RunDismissRequest is the request body on bus.RunDismissSubject. Actor is
// the person the record names. Restore clears the record instead of setting
// it.
type RunDismissRequest struct {
	RunID   string `json:"run_id"`
	Actor   string `json:"actor"`
	Restore bool   `json:"restore,omitempty"`
}

// RunDismissResponse is the reply body. Changed is true when the write
// changed the row. DismissedBy and DismissedAt hold the stored record after
// the write, and both are absent when the run holds none. Cluster, Tenant,
// and JobPath name the run. Error is set for a refusal or a fault.
type RunDismissResponse struct {
	Changed     bool       `json:"changed"`
	DismissedBy string     `json:"dismissed_by,omitempty"`
	DismissedAt *time.Time `json:"dismissed_at,omitempty"`
	Cluster     string     `json:"cluster,omitempty"`
	Tenant      string     `json:"tenant,omitempty"`
	JobPath     string     `json:"job_path,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// RegisterRunDismissResponder answers dismiss requests on the dismiss
// subject. notifier publishes one run notification for each changed row. A
// nil notifier publishes nothing.
func RegisterRunDismissResponder(conn *bus.Conn, pool *pgxpool.Pool, notifier *RunNotifier,
	logger *slog.Logger) (*bus.Responder, error) {
	if logger == nil {
		logger = slog.Default()
	}
	handler := func(data []byte) []byte {
		return handleRunDismiss(pool, notifier, logger, data)
	}
	return conn.ServeRequests(bus.RunDismissSubject, runDismissQueueGroup, handler)
}

// handleRunDismiss decodes one request, writes the record, and answers the
// reply body. A request that fails validation writes nothing.
func handleRunDismiss(pool *pgxpool.Pool, notifier *RunNotifier, logger *slog.Logger, data []byte) []byte {
	var req RunDismissRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("run dismiss request decode failed", "error", err)
		return marshalRunDismiss(logger, RunDismissResponse{Error: RunDismissErrInvalidRequest})
	}
	if _, err := uuid.Parse(req.RunID); err != nil || req.Actor == "" {
		return marshalRunDismiss(logger, RunDismissResponse{Error: RunDismissErrInvalidRequest})
	}

	ctx, cancel := context.WithTimeout(context.Background(), runDismissTimeout)
	defer cancel()
	resp, err := DismissRun(ctx, pool, req)
	if err != nil {
		logger.Error("run dismiss write failed", "run_id", req.RunID, "restore", req.Restore, "error", err)
		return marshalRunDismiss(logger, RunDismissResponse{Error: RunDismissErrInternal})
	}
	if resp.Changed {
		notifier.Notify(RunNotification{Kind: "run", Cluster: resp.Cluster, Tenant: resp.Tenant,
			JobPath: resp.JobPath, RunID: req.RunID})
	}
	logger.Info("run dismiss", "run_id", req.RunID, "restore", req.Restore, "actor", req.Actor,
		"changed", resp.Changed, "error", resp.Error)
	return marshalRunDismiss(logger, resp)
}

// DismissRun writes or clears the dismiss record of one run in one
// transaction. It locks the newest row of the run id first. A dismiss needs
// a FAILURE result, and it keeps an existing record, so a repeat changes
// nothing and answers the first person. A restore clears any record. A run
// the store does not hold answers not_found.
func DismissRun(ctx context.Context, pool *pgxpool.Pool, req RunDismissRequest) (RunDismissResponse, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return RunDismissResponse{}, fmt.Errorf("begin run dismiss: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var resp RunDismissResponse
	var createdAt time.Time
	var result, dismissedBy *string
	err = tx.QueryRow(ctx, `
		SELECT created_at, cluster, tenant, job_path, result, dismissed_by, dismissed_at
		FROM varroa.runs WHERE run_id = $1
		ORDER BY created_at DESC LIMIT 1
		FOR UPDATE
	`, req.RunID).Scan(&createdAt, &resp.Cluster, &resp.Tenant, &resp.JobPath, &result,
		&dismissedBy, &resp.DismissedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunDismissResponse{Error: RunDismissErrNotFound}, nil
	}
	if err != nil {
		return RunDismissResponse{}, fmt.Errorf("read run for dismiss: %w", err)
	}
	if dismissedBy != nil {
		resp.DismissedBy = *dismissedBy
	}

	switch {
	case req.Restore:
		if resp.DismissedAt == nil {
			return resp, nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE varroa.runs SET dismissed_by = NULL, dismissed_at = NULL
			WHERE run_id = $1 AND created_at = $2
		`, req.RunID, createdAt); err != nil {
			return RunDismissResponse{}, fmt.Errorf("restore run: %w", err)
		}
		resp.DismissedBy, resp.DismissedAt = "", nil
	case result == nil || *result != "FAILURE":
		resp.Error = RunDismissErrNotFailed
		return resp, nil
	case resp.DismissedAt != nil:
		return resp, nil
	default:
		var at time.Time
		if err := tx.QueryRow(ctx, `
			UPDATE varroa.runs SET dismissed_by = $3, dismissed_at = now()
			WHERE run_id = $1 AND created_at = $2
			RETURNING dismissed_at
		`, req.RunID, createdAt, req.Actor).Scan(&at); err != nil {
			return RunDismissResponse{}, fmt.Errorf("dismiss run: %w", err)
		}
		resp.DismissedBy, resp.DismissedAt = req.Actor, &at
	}
	if err := tx.Commit(ctx); err != nil {
		return RunDismissResponse{}, fmt.Errorf("commit run dismiss: %w", err)
	}
	resp.Changed = true
	return resp, nil
}

// marshalRunDismiss encodes a reply body. An encode failure answers a fixed
// error body, so the requester never waits for a timeout.
func marshalRunDismiss(logger *slog.Logger, resp RunDismissResponse) []byte {
	data, err := json.Marshal(resp)
	if err != nil {
		logger.Error("run dismiss reply encode failed", "error", err)
		return []byte(`{"error":"internal"}`)
	}
	return data
}
