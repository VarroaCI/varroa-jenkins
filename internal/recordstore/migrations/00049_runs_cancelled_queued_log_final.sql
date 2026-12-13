-- Migration 00049 finalizes the log summary of each run that a queued
-- cancel ended before the recorder wrote one. The table set and the
-- column set do not change.
--
-- A queued cancel ends a run that never built, so its log is complete and
-- holds no chunk. The recorder now writes the summary {"finalized": true}
-- in the cancel itself. An earlier cancel wrote no summary. The log stream
-- of such a run never sent end, and the log-finalization sweep later wrote
-- the reason "not-finalized". The build page then showed the log as
-- incomplete.
--
-- The predicate names only a row that a queued cancel ended: status
-- COMPLETED, result ABORTED, no build number, and the accepted keys. Every
-- write of a real build removes the accepted keys, so a real incomplete
-- log never matches. The update changes such a row only when it holds no
-- summary, or holds exactly the sweep's mark with no other field. The
-- result and build number tests match the partial index
-- runs_cancelled_queued_intent_key_idx. The update also removes the
-- sweep's failed-read time.
--
-- The update cannot be reversed. The down step keeps the schema at this
-- version and restores no summary.

-- +goose Up

UPDATE varroa.runs
   SET payload = (payload - 'log_index_read_failed_unix_ms')
                 || jsonb_build_object('log_summary', '{"finalized": true}'::jsonb)
 WHERE result = 'ABORTED' AND build_number IS NULL
   AND status = 'COMPLETED'
   AND COALESCE(payload ? 'accepted_at', false)
   AND (payload->'log_summary' IS NULL
        OR payload->'log_summary' = '{"finalized": true, "incomplete": true, "incomplete_reason": "not-finalized"}'::jsonb);

-- +goose Down

SELECT 1;
