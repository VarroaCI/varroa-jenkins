-- Migration 00054 stores the pull request of an agent task run. The column
-- pull_request holds the number, and context.pull_request holds the record. The
-- index serves the read of the newest row of one pull request. The migration
-- widens the check of the skip reasons. The goose transaction holds an ACCESS
-- EXCLUSIVE lock on agent_sessions until it commits, so reads and writes of that
-- table wait for the migration. The down step deletes the rows with a new skip
-- reason first, because the narrower check refuses them.

-- +goose Up

ALTER TABLE varroa.agent_sessions ADD COLUMN pull_request integer;
CREATE INDEX agent_sessions_pull_request_idx
  ON varroa.agent_sessions (principal, pull_request, started_at DESC)
  WHERE pull_request IS NOT NULL;

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_skip_reason_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_skip_reason_check
  CHECK (skip_reason IN ('budget_day','kill_switch','data_sharing_none','provider_unavailable',
                         'sandbox_unavailable','concurrency','runs_day','fork','not_permitted',
                         'not_own_pull_request','pull_request_closed','pull_request_busy','follow_up_limit'));

-- +goose Down

DELETE FROM varroa.agent_session_events e USING varroa.agent_sessions s
  WHERE e.session_id = s.id AND s.skip_reason IN
    ('not_own_pull_request','pull_request_closed','pull_request_busy','follow_up_limit');
DELETE FROM varroa.agent_sessions WHERE skip_reason IN
    ('not_own_pull_request','pull_request_closed','pull_request_busy','follow_up_limit');

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_skip_reason_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_skip_reason_check
  CHECK (skip_reason IN ('budget_day','kill_switch','data_sharing_none','provider_unavailable',
                         'sandbox_unavailable','concurrency','runs_day','fork','not_permitted'));

DROP INDEX varroa.agent_sessions_pull_request_idx;
ALTER TABLE varroa.agent_sessions DROP COLUMN pull_request;
