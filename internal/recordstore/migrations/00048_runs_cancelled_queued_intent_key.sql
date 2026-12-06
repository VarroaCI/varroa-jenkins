-- Migration 00048 adds a partial index on "runs (intent_key)" for rows
-- whose result is ABORTED and whose build number is NULL. This migration
-- adds no table, so the table count does not change.
--
-- A queued cancel of a run that never claimed ends its row with the
-- result ABORTED, and the run holds no run_intents row. The cross-tenant
-- status read by intent key finds such a run through this index. A build
-- that Jenkins stopped holds a build number, so the predicate keeps the
-- index small. A query must name the same literal predicate to use the
-- index.

-- +goose Up

CREATE INDEX IF NOT EXISTS runs_cancelled_queued_intent_key_idx
    ON varroa.runs (intent_key)
    WHERE result = 'ABORTED' AND build_number IS NULL;

-- +goose Down

DROP INDEX IF EXISTS varroa.runs_cancelled_queued_intent_key_idx;
