package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// taskRun is what a task call reads from the runs row of its build.
type taskRun struct {
	exists bool
	status string
	// provisionalEnd is true for a start-lost mark and for a heartbeat-lost
	// mark that no later event superseded.
	provisionalEnd bool
	// provenance is true after the provenance record of the run arrived.
	provenance bool
	branch     string
	mesh       *runMeshRecord
}

// readTaskRun reads the runs row of intent. A missing row answers a taskRun with
// exists false. lock takes the row FOR SHARE, which orders the caller against
// the writers of an end that lock no intent.
func readTaskRun(ctx context.Context, tx pgx.Tx, intent *intentRow, lock bool) (taskRun, error) {
	query := `
		SELECT status, ` + provisionalEndRunSQL + `, build_class IS NOT NULL, COALESCE(source_branch, ''), payload->'mesh'
		  FROM varroa.runs
		 WHERE run_id = $1 AND created_at = $2`
	if lock {
		query += " FOR SHARE"
	}
	var mesh json.RawMessage
	run := taskRun{exists: true}
	err := tx.QueryRow(ctx, query, intent.runID, intent.createdAt).
		Scan(&run.status, &run.provisionalEnd, &run.provenance, &run.branch, &mesh)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return taskRun{}, nil
	case err != nil:
		return taskRun{}, fmt.Errorf("read the run of a task call: %w", err)
	}
	run.mesh = decodeMeshRecord(mesh)
	return run, nil
}

// taskRunState decides by the state of the run. It answers an empty string when
// the call passes, and else ReasonNotReady or ReasonRunEnded.
//
// A final end comes first, also for a run with no provenance record. NOT_READY
// would hold the cancel of such a run for ever, and the run can never pass.
//
// A provisional end admits no new start. Its build can still live, so each other
// call passes.
func taskRunState(run taskRun, intent *intentRow, newStart bool) string {
	ended := run.status == StatusCompleted || run.status == StatusDuplicate
	switch {
	case !run.exists:
		return ReasonNotReady
	case ended && !run.provisionalEnd:
		return ReasonRunEnded
	case run.status == StatusQueued, !run.provenance, intent.startMarkedAt == nil:
		return ReasonNotReady
	case run.provisionalEnd && newStart:
		return ReasonRunEnded
	default:
		return ""
	}
}

// taskStartClass refuses a new start by the class of the run, and answers the
// provenance that the reservation stores.
//
// The message names a cause that only the ledger knows. For the own class of the
// run it says only that the class is unknown, because the step knows the
// configuration of the job and adds the remedy.
func taskStartClass(ctx context.Context, tx pgx.Tx, intent *intentRow) (Provenance, *CrossTenantResponse, error) {
	prov, err := effectiveProvenance(ctx, tx, intent)
	if errors.Is(err, errProvenanceMissing) {
		return Provenance{}, taskRefusal(ReasonNotReady, "the provenance record of run %s is not stored yet", intent.runID), nil
	}
	if err != nil {
		return Provenance{}, nil, err
	}
	switch {
	case prov.Class == buildClassFork:
		return prov, taskRefusal(ReasonFork, "a build of a fork starts no agent task"), nil
	case prov.Class == buildClassUnknown && prov.Cause != "":
		return prov, taskRefusal(ReasonBuildClassUnknown, "the class of this build is unknown: %s", prov.Cause), nil
	case prov.Class == buildClassUnknown:
		return prov, taskRefusal(ReasonBuildClassUnknown, "the class of this build is unknown"), nil
	}
	return prov, nil, nil
}
