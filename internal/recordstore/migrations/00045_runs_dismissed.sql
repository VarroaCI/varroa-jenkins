-- Migration 00045 adds "dismissed_by" and "dismissed_at" to "runs". This
-- migration adds no table, so the table count does not change.
--
-- The two columns record that a person dismissed a failed run from the
-- Needs attention list. The run dismiss responder is their only writer. It
-- sets both on a FAILURE run, and it clears both on a restore.
--
-- The columns are nullable and carry no default. A run that no person
-- dismissed keeps NULL in both. The record goes with its run row, so no
-- retention step names it.
--
-- The columns carry no index and no CHECK constraint. A CHECK on the
-- partitioned table scans every partition. Every reader resolves the
-- columns from a row it has already found.

-- +goose Up

ALTER TABLE varroa.runs
    ADD COLUMN dismissed_by text,
    ADD COLUMN dismissed_at timestamptz;

-- +goose Down

ALTER TABLE varroa.runs
    DROP COLUMN IF EXISTS dismissed_at,
    DROP COLUMN IF EXISTS dismissed_by;
