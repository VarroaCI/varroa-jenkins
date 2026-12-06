-- Migration 00047 adds "cancelled_by" to "runs". This migration adds no
-- table, so the table count does not change.
--
-- The column names the actor of the Varroa cancel that stopped a run: a
-- person, an API key owner, a Tenant agent, or the recorder service. The
-- owner run.completed write is its only writer. It sets the column from
-- the completion payload, and a completion with no canceller clears it.
--
-- The column is nullable and carries no default. A run that no Varroa
-- cancel stopped keeps NULL. The value goes with its run row, so no
-- retention step names it.
--
-- The column carries no index and no CHECK constraint. A CHECK on the
-- partitioned table scans every partition. Every reader resolves the
-- column from a row it has already found.

-- +goose Up

ALTER TABLE varroa.runs
    ADD COLUMN cancelled_by text;

-- +goose Down

ALTER TABLE varroa.runs
    DROP COLUMN IF EXISTS cancelled_by;
