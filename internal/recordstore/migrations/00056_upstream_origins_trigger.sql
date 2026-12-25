-- Migration 00056 records the last trigger of each upstream key on its
-- "varroa.upstream_origins" row. run_id is the run identifier that each
-- trigger_run action of the key carries. actor is the actor of that action.
-- namespace and cell name the controller of the last published action, and
-- both are empty before the first publish. The backstop round and the
-- cross-tenant status read compare that controller with the present home of
-- the job, because a command to a cell that the job left never starts it.
--
-- run_id stays NULL on a row of an earlier version. No reader judges the
-- trigger of such a row, because its controller is unknown.
--
-- The partial index on "runs (intent_key)" finds a queued run whose cell died
-- before the first claim. The run holds no run_intents row, and the
-- cross-tenant status read names it by its key. A query must name the same
-- literal predicate to use the index.

-- +goose Up

ALTER TABLE varroa.upstream_origins
    ADD COLUMN run_id    uuid,
    ADD COLUMN actor     text NOT NULL DEFAULT '',
    ADD COLUMN namespace text NOT NULL DEFAULT '',
    ADD COLUMN cell      text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS runs_interrupted_queued_intent_key_idx
    ON varroa.runs (intent_key)
    WHERE result = 'INTERRUPTED' AND build_number IS NULL;

-- +goose Down

DROP INDEX IF EXISTS varroa.runs_interrupted_queued_intent_key_idx;

ALTER TABLE varroa.upstream_origins
    DROP COLUMN run_id,
    DROP COLUMN actor,
    DROP COLUMN namespace,
    DROP COLUMN cell;
