-- Migration 00057 adds "script_replaced" to "varroa.run_intents". The mark
-- says that the run did not read its script from the definition of its job.
-- The ledger writes it with the intent and never changes it.
--
-- The up step marks each present "replay:" and "restart:" intent. A restart
-- copies the script of its source run, and an old source can be gone, so each
-- present restart gets the mark. No row says that a person replayed a run in
-- the Jenkins page, so such a run stays unmarked.
--
-- A recorder replica of an earlier version names no "script_replaced" in its
-- insert, so its new intents get the default.
--
-- The file runs with no transaction, because such a replica serves claims
-- during the migration. The exclusive table lock of the "ALTER TABLE" ends
-- before the "UPDATE" starts, and the "UPDATE" locks only the rows that it
-- marks. A recorder that stops between the two runs the file again, so each
-- statement accepts a second run.

-- +goose NO TRANSACTION

-- +goose Up

ALTER TABLE varroa.run_intents ADD COLUMN IF NOT EXISTS script_replaced boolean NOT NULL DEFAULT false;

UPDATE varroa.run_intents SET script_replaced = true
    WHERE intent_key LIKE 'replay:%' OR intent_key LIKE 'restart:%';

-- +goose Down

ALTER TABLE varroa.run_intents DROP COLUMN IF EXISTS script_replaced;
