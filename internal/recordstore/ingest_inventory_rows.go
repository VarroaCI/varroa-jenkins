package recordstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// maxLoggedJobPathBytes is the most bytes of a refused job path that a log
// line holds. A refused path can have thousands of bytes. The line also
// holds the full length.
const maxLoggedJobPathBytes = 256

// RefusedInventoryRow names one row of a job inventory envelope that
// Postgres refused for its data. TriggerType is empty for a job.branches
// project. Err is the Postgres error.
type RefusedInventoryRow struct {
	Tenant      string
	JobPath     string
	TriggerType string
	Err         error
}

// inventoryRowWriter writes the rows of one inventory envelope. With isolate
// set, each row runs in its own savepoint, and a row that Postgres refuses
// for its data is recorded in refused and left out.
type inventoryRowWriter struct {
	isolate bool
	refused []RefusedInventoryRow
}

// write runs fn for the row that id names. fn must run each statement on the
// transaction it receives. An error that a later attempt can clear is
// returned, so the whole envelope rolls back and is retried.
func (w *inventoryRowWriter) write(ctx context.Context, tx pgx.Tx, id RefusedInventoryRow, fn func(pgx.Tx) error) error {
	if !w.isolate {
		return fn(tx)
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("open the inventory row savepoint: %w", err)
	}
	if err := fn(savepoint); err != nil {
		if !isPermanentDataError(err) {
			return err
		}
		if rbErr := savepoint.Rollback(ctx); rbErr != nil {
			return fmt.Errorf("roll back the inventory row savepoint: %w", rbErr)
		}
		id.Err = err
		w.refused = append(w.refused, id)
		return nil
	}
	if err := savepoint.Commit(ctx); err != nil {
		return fmt.Errorf("release the inventory row savepoint: %w", err)
	}
	return nil
}

// applyInventorySet runs apply for one inventory envelope in one
// transaction. An envelope holds the rows of every tenant of a cell, so one
// row that Postgres refuses must not stop the rows of the other tenants.
//
// The first attempt opens no savepoint, because an envelope can hold
// thousands of rows and nearly every envelope has no refused row. When
// Postgres refuses the data, a second attempt in a new transaction gives
// each row its own savepoint. That attempt runs every guard again, so an
// envelope that another replica applied in between is stale for this one. An
// error outside a row write fails the second attempt too and is returned.
func applyInventorySet(ctx context.Context, pool *pgxpool.Pool, kind string,
	apply func(pgx.Tx, *inventoryRowWriter) (ApplyResult, error)) (ApplyResult, error) {
	result, err := applyInventorySetOnce(ctx, pool, kind, &inventoryRowWriter{}, apply)
	if !isPermanentDataError(err) {
		return result, err
	}
	return applyInventorySetOnce(ctx, pool, kind, &inventoryRowWriter{isolate: true}, apply)
}

// applyInventorySetOnce runs one attempt of applyInventorySet and commits it.
func applyInventorySetOnce(ctx context.Context, pool *pgxpool.Pool, kind string, rows *inventoryRowWriter,
	apply func(pgx.Tx, *inventoryRowWriter) (ApplyResult, error)) (ApplyResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("begin %s transaction: %w", kind, err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	result, err := apply(tx, rows)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("commit %s transaction: %w", kind, err)
	}
	result.RefusedRows = rows.refused
	return result, nil
}

// cutLogValue answers at most maxLoggedJobPathBytes bytes of value. The cut
// never leaves a part of a character.
func cutLogValue(value string) string {
	if len(value) <= maxLoggedJobPathBytes {
		return value
	}
	return strings.ToValidUTF8(value[:maxLoggedJobPathBytes], "")
}
