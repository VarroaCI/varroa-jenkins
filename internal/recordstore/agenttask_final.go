package recordstore

import (
	"fmt"
	"time"
)

// taskFailedRowHold is the time after the deadline of a failed start at which one
// more scan proves that the start has no session.
const taskFailedRowHold = time.Hour

// runEndedForGoodSQL matches a run that no later event can bring back. It reads
// the joined rows varroa.runs AS runs and varroa.run_intents AS run_intents.
// grace is the SQL text of an interval: the age of a confirmation of
// confirmedGoneSQL.
//
//   - A completion with a result other than INTERRUPTED is the end of its owner.
//   - A DUPLICATE row never changes its status again.
//   - An INTERRUPTED mark is final, because the resume guard writes it only when no
//     resume is possible. The marks start-lost and heartbeat-lost are the two
//     exceptions: the owner can still speak. Each of them is final only after the
//     operator proved that the pod of the owner is gone.
//
// The proof needs no lock of the placement row. An instance is one pod, and a
// pod that is gone never comes back, so a proof that one statement read stays
// true.
func runEndedForGoodSQL(grace string) string {
	return `(runs.status = '` + StatusDuplicate + `'
		OR (runs.status = '` + StatusCompleted + `' AND (NOT ` + provisionalEndRunSQL + ` OR EXISTS (
			SELECT 1 FROM varroa.tenant_placements AS placed
			 WHERE placed.cluster = run_intents.cluster AND placed.tenant = run_intents.tenant
			   AND ` + confirmedGoneSQL("placed.dead_instances", "run_intents.cell_instance", grace) + `))))`
}

// sqlInterval is d as the SQL text of an interval.
func sqlInterval(d time.Duration) string {
	return fmt.Sprintf("interval '%d milliseconds'", d.Milliseconds())
}

// taskScanProvedSQL is true for a link row t after a scan by its key that ran
// taskFailedRowHold after its deadline and found no session. A marker row has no
// deadline, and its time counts from its creation. The value is null for a row
// that no scan read.
var taskScanProvedSQL = `(t.key_scanned_at > COALESCE(t.ask_deadline, t.created_at) + ` + sqlInterval(taskFailedRowHold) + `)`

// taskRowFinalSQL is true for a link row t that needs no more work, and it is
// never null. The run of the row has ended for good, and one of two cases holds:
//
//   - The task run of the row has ended, and the row owes no audit event. The row
//     itself holds the end, so a session that ended after the last follow does not
//     count.
//   - The start failed, and a scan proved that it has no session.
//
// The retention deletes a run and its evidence only when each link row of the run
// is final.
func taskRowFinalSQL(grace time.Duration) string {
	return `(EXISTS (
			SELECT 1 FROM varroa.runs AS runs
			  LEFT JOIN varroa.run_intents AS run_intents ON run_intents.run_id = runs.run_id
			 WHERE runs.run_id = t.run_id AND runs.created_at = t.run_created_at
			   AND ` + runEndedForGoodSQL(sqlInterval(grace)) + `)
		AND CASE WHEN t.session_id IS NOT NULL
		         THEN t.ended_at IS NOT NULL AND ` + taskAuditOwedSQL + ` IS NOT TRUE
		         ELSE t.admission IN ('` + taskAdmissionRefused + `', '` + taskAdmissionStartLost + `', '` + taskAdmissionCancelled + `')
		              AND ` + taskScanProvedSQL + ` IS TRUE END)`
}

// taskRunHeldSQL matches the run with the id run, a column or a parameter, while
// one of its link rows is not final.
func taskRunHeldSQL(run string, grace time.Duration) string {
	return `EXISTS (SELECT 1 FROM varroa.run_agent_tasks t WHERE t.run_id = ` + run + ` AND NOT ` + taskRowFinalSQL(grace) + `)`
}
