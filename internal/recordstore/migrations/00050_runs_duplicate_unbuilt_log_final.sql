-- Migration 00050 finalizes the log summary of each DUPLICATE run that
-- never built and that the recorder ended before it wrote one. The table
-- set and the column set do not change.
--
-- The duplicate claim mark and the accepted trigger of a taken intent key
-- end a run that never builds, so its log is complete and holds no chunk.
-- The recorder now writes the summary {"finalized": true} in both writes.
-- An earlier write stored no summary. The log stream of such a run never
-- sent end, and the log-finalization sweep later wrote the reason
-- "not-finalized". The build page then showed the log as incomplete.
--
-- The predicate names only a DUPLICATE row that still holds the accepted
-- keys. Every write of a real build removes the accepted keys, so a
-- DUPLICATE run with a build never matches, and its real log stays. The
-- update changes a matching row only when it holds no summary, or holds
-- exactly the sweep's mark with no other field. The update also removes
-- the sweep's failed-read time.
--
-- The update cannot be reversed. The down step keeps the schema at this
-- version and restores no summary.

-- +goose Up

UPDATE varroa.runs
   SET payload = (payload - 'log_index_read_failed_unix_ms')
                 || jsonb_build_object('log_summary', '{"finalized": true}'::jsonb)
 WHERE status = 'DUPLICATE'
   AND COALESCE(payload ? 'accepted_at', false)
   AND (payload->'log_summary' IS NULL
        OR payload->'log_summary' = '{"finalized": true, "incomplete": true, "incomplete_reason": "not-finalized"}'::jsonb);

-- +goose Down

SELECT 1;
