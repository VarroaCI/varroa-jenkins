package recordstore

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
