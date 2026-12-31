package recordstore

import "strings"

// runHoldsCheckpoint tests the checkpoint of req, which a new start and a new join
// need. The caller holds the locks of the intent and of the run.
func runHoldsCheckpoint(facts callerFacts, req CrossTenantRequest) bool {
	return facts.run.mesh != nil &&
		meshHoldsCheckpoint(*facts.run.mesh, facts.intent.cellInstanceValue(), req.StateEpoch, req.StateGeneration)
}

// meshHoldsCheckpoint reports whether the stored state of a run holds the step
// that asks for a start or a join. The flow program holds its execution, and the
// build record holds its wait entry. Each of the two files must be a push of
// owner, of the process epoch, and of generation or a later one.
//
// The epoch is not enough. The files of an earlier owner can have the epoch of
// the request, and they do not always hold the step. An entry with no instance
// is older than the owner rule and does not count.
//
// The state cap deletes the stored objects and keeps their entries. So no entry
// counts while the record has no state_at or has a rejected_reason.
func meshHoldsCheckpoint(rec runMeshRecord, owner string, epoch, generation int64) bool {
	if owner == "" || epoch <= 0 || generation <= 0 {
		return false
	}
	if rec.StateAt == nil || rec.RejectedReason != "" {
		return false
	}
	for _, suffix := range []string{flowProgramSuffix, buildRecordSuffix} {
		if !meshFileHolds(rec.Files, suffix, owner, epoch, generation) {
			return false
		}
	}
	return true
}

// meshFileHolds tests the entries whose relpath ends with suffix.
func meshFileHolds(files []runStateFile, suffix, owner string, epoch, generation int64) bool {
	for _, f := range files {
		if strings.HasSuffix(f.RelPath, suffix) && f.Instance == owner && f.Epoch == epoch && f.StateGen >= generation {
			return true
		}
	}
	return false
}
