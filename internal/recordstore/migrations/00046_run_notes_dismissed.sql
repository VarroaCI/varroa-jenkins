-- Migration 00046 adds "dismissed_by", "dismissed_at", and "author" to
-- "run_notes". This migration adds no table, so the table count does not
-- change.
--
-- The dismiss columns record that a person hid a note from the build page
-- and the job page. The run note dismiss responder is their only writer. The
-- note post responder also dismisses the same principal's earlier session
-- notes on the run. It sets both columns and writes no event for that act.
--
-- "author" holds the readable name of the person or the agent that wrote a
-- note. The note post responder sets it from the request actor. A note with
-- no actor keeps NULL, and the reader then shows the principal.
--
-- The columns are nullable and carry no default. The pair constraint keeps
-- the two dismiss columns set together or unset together. The record goes
-- with its run row, so no retention step names these columns.

-- +goose Up

ALTER TABLE varroa.run_notes
    ADD COLUMN dismissed_by text,
    ADD COLUMN dismissed_at timestamptz,
    ADD COLUMN author text,
    ADD CONSTRAINT run_notes_dismissed_pair CHECK ((dismissed_by IS NULL) = (dismissed_at IS NULL));

-- +goose Down

ALTER TABLE varroa.run_notes
    DROP CONSTRAINT IF EXISTS run_notes_dismissed_pair,
    DROP COLUMN IF EXISTS author,
    DROP COLUMN IF EXISTS dismissed_at,
    DROP COLUMN IF EXISTS dismissed_by;
