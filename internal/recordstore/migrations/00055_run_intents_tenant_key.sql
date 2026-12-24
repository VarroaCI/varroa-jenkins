-- Migration 00055 makes an intent key unique for one tenant of one cluster.
-- Two controllers that hold a job with the same path claim the same "cron:"
-- or "scm:" key. The primary key was the intent key alone, so one of the two
-- builds never ran. intent_key stays the first column, so the primary key
-- index also serves a read by the key alone.
--
-- The ALTER holds an ACCESS EXCLUSIVE lock on run_intents until the goose
-- transaction commits, so each claim waits for the index build. A recorder
-- replica of an earlier version names "ON CONFLICT (intent_key)". Postgres
-- refuses that statement after this migration, and the plugin keeps the build
-- in the queue and claims again until the new replica answers.
--
-- The down step keeps the oldest intent of each key, because the narrower
-- primary key refuses the others. The newer run of each pair loses its intent.
-- Run the down step only while no recorder replica runs and no such build is
-- active. The lock stops a writer from inserting a new pair between the
-- DELETE and the ALTER.

-- +goose Up

ALTER TABLE varroa.run_intents
    DROP CONSTRAINT run_intents_pkey,
    ADD CONSTRAINT run_intents_pkey PRIMARY KEY (intent_key, tenant, cluster);

-- +goose Down

LOCK TABLE varroa.run_intents IN ACCESS EXCLUSIVE MODE;

DELETE FROM varroa.run_intents newer USING varroa.run_intents older
    WHERE newer.intent_key = older.intent_key
      AND (newer.created_at, newer.run_id) > (older.created_at, older.run_id);

ALTER TABLE varroa.run_intents
    DROP CONSTRAINT run_intents_pkey,
    ADD CONSTRAINT run_intents_pkey PRIMARY KEY (intent_key);
