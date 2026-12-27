-- Migration 00058 adds the provenance record of a run and the table
-- "varroa.run_agent_tasks". The record table set grows from twenty-one to
-- twenty-two.
--
-- The six columns of "varroa.runs" hold the first "run.provenance" event of a
-- run: the class of its change, its branch, and its trusted revision. A run of
-- before this migration has no value in them. They have no default and no
-- CHECK, because each of the two can read every row of every partition under
-- the exclusive lock of the table. The ingest refuses each unknown value.
--
-- One row of "varroa.run_agent_tasks" links one start of a step to its task
-- run. Only the recorder writes it. A row with the admission "cancelled", no
-- "request", and no "start_mode" is a marker of a cancel that arrived before
-- its start. The table has no foreign key and no partition, because the
-- retention deletes a row with its run. "attempt", "state", and the reasons
-- have no CHECK, because the recorder owns their rules.
--
-- The unique index on "varroa.agent_sessions" allows one session for each
-- trigger key of a pipeline start. It holds no other key, because the trigger
-- key of another start can repeat after its window. The index build reads that
-- table one time and stops its writes for that time.
--
-- The "ALTER TABLE" is the last statement, so its exclusive lock on
-- "varroa.runs" is short. A request for that lock stops each later reader and
-- writer of the table while it waits, and the transaction still holds the lock
-- of the index build. The lock timeout bounds each wait. A timeout rolls the
-- whole file back, the recorder stops, and its next start runs the file again.

-- +goose Up

SET LOCAL lock_timeout = '5s';

CREATE TABLE varroa.run_agent_tasks (
    run_id              uuid        NOT NULL,
    run_created_at      timestamptz NOT NULL,
    step_id             text        NOT NULL,
    attempt             integer     NOT NULL,
    cluster             text        NOT NULL,
    tenant              text        NOT NULL,
    job_path            text        NOT NULL,
    stage_id            text        NOT NULL DEFAULT '',
    request             jsonb,
    evidence            jsonb,
    task_tenant         text        NOT NULL DEFAULT '',
    task_name           text        NOT NULL DEFAULT '',
    task_tenant_uid     text        NOT NULL DEFAULT '',
    admission           text        NOT NULL
        CHECK (admission IN ('pending', 'accepted', 'refused', 'start_lost', 'cancelled')),
    admission_reason    text        NOT NULL DEFAULT '',
    ask_deadline        timestamptz,
    ask_token           uuid,
    ask_leased_until    timestamptz,
    task_namespace      text        NOT NULL DEFAULT '',
    task_uid            text        NOT NULL DEFAULT '',
    session_id          uuid,
    session_started_at  timestamptz,
    start_mode          text        CHECK (start_mode IN ('waited', 'started')),
    waited              boolean     NOT NULL DEFAULT false,
    joins               jsonb       NOT NULL DEFAULT '[]',
    state               text,
    skip_reason         text,
    exit_code           integer,
    error_code          text,
    pull_request_url    text,
    started_at          timestamptz,
    ended_at            timestamptz,
    result              jsonb,
    next_check_at       timestamptz,
    key_scanned_at      timestamptz,
    cancel_requested_at timestamptz,
    cancel_reason       text,
    cancelled_by        text,
    cancel_audited_at   timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, step_id, attempt)
);
CREATE INDEX run_agent_tasks_ask_idx
    ON varroa.run_agent_tasks (ask_deadline) WHERE admission = 'pending';
CREATE INDEX run_agent_tasks_cancel_idx
    ON varroa.run_agent_tasks (next_check_at)
    WHERE cancel_requested_at IS NOT NULL AND ended_at IS NULL;
CREATE INDEX run_agent_tasks_session_idx
    ON varroa.run_agent_tasks (session_id) WHERE session_id IS NOT NULL;
CREATE INDEX run_agent_tasks_run_created_idx
    ON varroa.run_agent_tasks (run_created_at, run_id);

CREATE UNIQUE INDEX agent_sessions_pipeline_key_idx
    ON varroa.agent_sessions ((context->'trigger'->>'key'))
    WHERE context->'trigger'->>'key' LIKE 'pipeline:%';

ALTER TABLE varroa.runs
    ADD COLUMN build_class        text,
    ADD COLUMN source_branch      text,
    ADD COLUMN revision_decision  text,
    ADD COLUMN trusted_repository text,
    ADD COLUMN trusted_ref        text,
    ADD COLUMN trusted_commit     text;

-- +goose Down

SET LOCAL lock_timeout = '5s';

ALTER TABLE varroa.runs
    DROP COLUMN IF EXISTS trusted_commit,
    DROP COLUMN IF EXISTS trusted_ref,
    DROP COLUMN IF EXISTS trusted_repository,
    DROP COLUMN IF EXISTS revision_decision,
    DROP COLUMN IF EXISTS source_branch,
    DROP COLUMN IF EXISTS build_class;

DROP INDEX IF EXISTS varroa.agent_sessions_pipeline_key_idx;
DROP TABLE IF EXISTS varroa.run_agent_tasks;
