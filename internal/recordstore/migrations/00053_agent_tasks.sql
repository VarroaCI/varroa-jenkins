-- Migration 00053 prepares the agent tables for the runs of agent tasks.
-- A run is one agent_sessions row of the kind agent_task. The new columns
-- hold the time of the last report of the sandbox, the exit code of the
-- command, and the time when an approver claims a push. The migration
-- widens four checks and adds no table. The goose transaction holds an
-- ACCESS EXCLUSIVE lock on these agent tables until it commits, so reads and
-- writes of the agent tables wait for the migration. The tables are small, and
-- the assistant already answers 503 during an upgrade. The down step deletes the
-- agent_task rows first, because the narrower checks refuse them.

-- +goose Up

ALTER TABLE varroa.agent_sessions
  ADD COLUMN reported_at timestamptz,
  ADD COLUMN exit_code integer;
ALTER TABLE varroa.agent_approvals ADD COLUMN claimed_at timestamptz;

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_kind_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_kind_check
  CHECK (kind IN ('assistant','tenant_agent','agent_task'));

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_key_source_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_key_source_check
  CHECK (key_source IN ('chart','user','tenant'));

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_skip_reason_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_skip_reason_check
  CHECK (skip_reason IN ('budget_day','kill_switch','data_sharing_none','provider_unavailable',
                         'sandbox_unavailable','concurrency','runs_day','fork','not_permitted'));

ALTER TABLE varroa.agent_session_events DROP CONSTRAINT agent_session_events_type_check;
ALTER TABLE varroa.agent_session_events ADD CONSTRAINT agent_session_events_type_check
  CHECK (type IN ('user','assistant','tool_call','tool_result',
                  'approval_requested','approval_resolved','error','done',
                  'task_status','output','result'));

-- +goose Down

DELETE FROM varroa.agent_approvals a USING varroa.agent_sessions s
  WHERE a.session_id = s.id AND s.kind = 'agent_task';
DELETE FROM varroa.agent_session_events e USING varroa.agent_sessions s
  WHERE e.session_id = s.id AND s.kind = 'agent_task';
DELETE FROM varroa.agent_sessions WHERE kind = 'agent_task';

ALTER TABLE varroa.agent_session_events DROP CONSTRAINT agent_session_events_type_check;
ALTER TABLE varroa.agent_session_events ADD CONSTRAINT agent_session_events_type_check
  CHECK (type IN ('user','assistant','tool_call','tool_result',
                  'approval_requested','approval_resolved','error','done'));

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_skip_reason_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_skip_reason_check
  CHECK (skip_reason IN ('budget_day','kill_switch','data_sharing_none','provider_unavailable'));

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_key_source_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_key_source_check
  CHECK (key_source IN ('chart','user'));

ALTER TABLE varroa.agent_sessions DROP CONSTRAINT agent_sessions_kind_check;
ALTER TABLE varroa.agent_sessions ADD CONSTRAINT agent_sessions_kind_check
  CHECK (kind IN ('assistant','tenant_agent'));

ALTER TABLE varroa.agent_approvals DROP COLUMN claimed_at;
ALTER TABLE varroa.agent_sessions
  DROP COLUMN exit_code,
  DROP COLUMN reported_at;
