package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The classes of a build. The class says whose change the build runs.
const (
	buildClassFork             = "fork"
	buildClassUnknown          = "unknown"
	buildClassChangeRequest    = "change_request"
	buildClassNotChangeRequest = "not_change_request"
)

// buildClassRank orders the classes from the lowest one. A run that copies a
// script takes the lowest class of its source runs.
var buildClassRank = map[string]int{
	buildClassFork:             0,
	buildClassUnknown:          1,
	buildClassChangeRequest:    2,
	buildClassNotChangeRequest: 3,
}

// The decisions about the revision of a build.
const (
	revisionDecisionTrusted = "trusted"
	revisionDecisionNone    = "none"
)

// errProvenanceMissing means that the run has no provenance record yet. A
// caller must make no decision about the run without the record.
var errProvenanceMissing = errors.New("the run has no provenance record")

// Provenance is what a decision about an agent task may use from the record
// of a run.
type Provenance struct {
	// Class is one of the four build classes.
	Class string
	// Trusted is nil when the run has no trusted revision.
	Trusted *Revision
	// Cause says why a source run or a changed script makes the class
	// unknown. It is empty in each other case.
	Cause string
}

// Revision is one commit of a repository that the job itself names.
type Revision struct {
	Repository string
	Ref        string
	Commit     string
}

// The largest sizes of the text fields of a record, in bytes. The commit bound
// is the length of a SHA-256 identifier.
const (
	maxProvenanceText   = 2048
	maxProvenanceCommit = 64
)

// validateProvenance refuses a record that applyRunProvenance must not store.
// The first record of a run wins, so a wrong one would hold the columns for
// ever. An error names a field, gives a length where a length matters, and never
// holds the text of a field, because the consumer logs the error.
func validateProvenance(p RunProvenancePayload) error {
	if _, ok := buildClassRank[p.BuildClass]; !ok {
		return fmt.Errorf("build_class of %d bytes is not a known class", len(p.BuildClass))
	}
	trusted := p.RevisionDecision == revisionDecisionTrusted
	if !trusted && p.RevisionDecision != revisionDecisionNone {
		return fmt.Errorf("revision_decision of %d bytes is not a known decision", len(p.RevisionDecision))
	}
	if trusted && buildClassRank[p.BuildClass] <= buildClassRank[buildClassUnknown] {
		return errors.New("revision_decision is trusted for a build_class that allows no trusted revision")
	}
	if len(p.SourceBranch) > maxProvenanceText {
		return fmt.Errorf("source_branch has %d bytes, more than %d", len(p.SourceBranch), maxProvenanceText)
	}
	for _, f := range []struct {
		name, value string
		limit       int
	}{
		{"trusted_repository", p.TrustedRepository, maxProvenanceText},
		{"trusted_ref", p.TrustedRef, maxProvenanceText},
		{"trusted_commit", p.TrustedCommit, maxProvenanceCommit},
	} {
		switch {
		case len(f.value) > f.limit:
			return fmt.Errorf("%s has %d bytes, more than %d", f.name, len(f.value), f.limit)
		case trusted && f.value == "":
			return fmt.Errorf("%s is empty for the decision trusted", f.name)
		case !trusted && f.value != "":
			return fmt.Errorf("%s has %d bytes for the decision none", f.name, len(f.value))
		}
	}
	return nil
}

// senderIsNamedOwner reports whether the sender of env is the controller and
// the instance that the intent names. senderOwnsRun also admits a sender with no
// instance and a run with no owner, and it compares the instance alone. A mite
// states its own instance, but the gateway takes the controller from the
// verified certificate. The record later decides about a credential, so it
// needs each of the values.
func senderIsNamedOwner(intent *intentRow, env IngestEnvelope) bool {
	return env.CellInstance != "" && env.CellInstance == intent.cellInstanceValue() &&
		env.Cluster == intent.cluster && env.Namespace == intent.namespace && env.Cell == intent.cellValue()
}

// applyRunProvenance stores the provenance record of a run in its six
// columns. It is the only writer of them. The first record wins, so the
// condition on build_class makes a later record and a second delivery change
// nothing. A record that finds no runs row inserts a QUEUED placeholder row.
//
// A record that validateProvenance refuses is a malformed envelope. The columns
// have no CHECK, so that test is the only one.
//
// dispatchKind calls senderOwnsRun and senderIsNamedOwner first, so an envelope
// from another cell never reaches this write.
func applyRunProvenance(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope) error {
	var payload RunProvenancePayload
	if json.Unmarshal(env.Payload, &payload) != nil {
		// The decoder error can hold a value of the payload.
		return fmt.Errorf("%w: the run.provenance payload is not an object of text fields", ErrMalformedEnvelope)
	}
	if err := validateProvenance(payload); err != nil {
		return fmt.Errorf("%w: run.provenance: %w", ErrMalformedEnvelope, err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO varroa.runs (
			run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path,
			status, build_class, source_branch, revision_decision,
			trusted_repository, trusted_ref, trusted_commit, payload
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			'QUEUED', $9, NULLIF($10, ''), $11,
			NULLIF($12, ''), NULLIF($13, ''), NULLIF($14, ''), '{}'::jsonb
		)
		ON CONFLICT (created_at, run_id) DO UPDATE SET
			build_class        = EXCLUDED.build_class,
			source_branch      = EXCLUDED.source_branch,
			revision_decision  = EXCLUDED.revision_decision,
			trusted_repository = EXCLUDED.trusted_repository,
			trusted_ref        = EXCLUDED.trusted_ref,
			trusted_commit     = EXCLUDED.trusted_commit,
			payload            = COALESCE(runs.payload, '{}'::jsonb) `+acceptedPayloadKeysSQL+`
		 WHERE runs.build_class IS NULL
	`,
		intent.runID, intent.createdAt, intent.intentKey, intent.cluster, intent.namespace,
		intent.cellValue(), intent.tenant, intent.jobPath,
		payload.BuildClass, payload.SourceBranch, payload.RevisionDecision,
		payload.TrustedRepository, payload.TrustedRef, payload.TrustedCommit,
	); err != nil {
		return fmt.Errorf("store the run.provenance record: %w", err)
	}
	return nil
}

// provenanceChainSQL answers one row for the run $1 and one for each run that
// it copies its script from, at any depth. UNION removes a run that the walk
// already holds, so a loop in the data ends. The row of the partitioned table is
// found through the intent, which holds its created_at.
//
// The sources of a run are replay_of, restart_of, and the run that its replay
// or restart key names. The ledger never changes the key of a run, and a later
// run.started can change the two columns. So the key keeps its source in the
// walk. A retry key names no source, because a retry reads its script from the
// job. A replay or restart key whose source sourceRunSQL cannot read names a
// source that is not available.
const provenanceChainSQL = `
	WITH RECURSIVE chain AS (
		SELECT $1::uuid AS run_id
		UNION
		SELECT source.run_id
		  FROM chain w
		  JOIN varroa.run_intents c ON c.run_id = w.run_id
		  JOIN varroa.runs r ON r.run_id = c.run_id AND r.created_at = c.created_at
		 CROSS JOIN LATERAL unnest(` + provenanceSourcesSQL + `) AS source(run_id)
	)
	SELECT w.run_id, r.run_id IS NOT NULL, COALESCE(r.build_class, ''),
	       COALESCE(c.script_replaced, false),
	       r.replay_of IS NOT NULL OR r.restart_of IS NOT NULL,
	       COALESCE(` + provenanceSourcesSQL + `, '{}'),
	       COALESCE(c.intent_key ~ '^(replay|restart):' AND ` + sourceRunSQL + ` IS NULL, false),
	       COALESCE(r.revision_decision, ''), COALESCE(r.trusted_repository, ''),
	       COALESCE(r.trusted_ref, ''), COALESCE(r.trusted_commit, '')
	  FROM chain w
	  LEFT JOIN varroa.run_intents c ON c.run_id = w.run_id
	  LEFT JOIN varroa.runs r ON r.run_id = c.run_id AND r.created_at = c.created_at`

// provenanceSourcesSQL answers the source runs of the intent c and its run r.
const provenanceSourcesSQL = `array_remove(ARRAY[r.replay_of, r.restart_of,
	CASE WHEN c.intent_key NOT LIKE 'retry:%' THEN ` + sourceRunSQL + ` END], NULL)`

// provenanceNode is one run of the walk.
type provenanceNode struct {
	exists         bool
	class          string // empty for a run with no record
	scriptReplaced bool
	linked         bool // replay_of or restart_of is set
	sources        []uuid.UUID
	keyUnreadable  bool // the key is of a replay or a restart and names no valid run
	decision       string
	revision       Revision
}

// effectiveProvenance answers the class and the trusted revision that a
// decision about an agent task uses for the run of intent. It changes no
// stored value, and it answers errProvenanceMissing for a run with no record.
//
// The class of a run is unknown when one of its source runs is gone or has no
// record, when its key names a source that is no valid run, and when its script is replaced with no replay_of and no restart_of.
// This applies also to a run whose own class is fork. The class of each other
// run is the lowest one of its own class and the classes that this rule gives
// for its source runs.
//
// Only a run that read its script from its job has a trusted revision. A
// replay, a restart, and a run with a replaced script have none.
func effectiveProvenance(ctx context.Context, tx pgx.Tx, intent *intentRow) (Provenance, error) {
	nodes, err := readProvenanceChain(ctx, tx, intent.runID)
	if err != nil {
		return Provenance{}, err
	}
	root := nodes[intent.runID]
	if root.class == "" {
		return Provenance{}, errProvenanceMissing
	}

	// A run with a cause ends the walk on its branch. The lowest class of the
	// runs that the walk reaches is then the class that the rule gives.
	out := Provenance{Class: root.class}
	seen := map[uuid.UUID]bool{intent.runID: true}
	for queue := []uuid.UUID{intent.runID}; len(queue) > 0; queue = queue[1:] {
		node := nodes[queue[0]]
		class, cause := node.class, unknownCause(queue[0], node, nodes)
		if cause != "" {
			class = buildClassUnknown
			if queue[0] == intent.runID {
				return Provenance{Class: class, Cause: cause}, nil
			}
		}
		switch rank, lowest := buildClassRank[class], buildClassRank[out.Class]; {
		case rank < lowest:
			out.Class, out.Cause = class, cause
		case rank == lowest && out.Cause == "":
			out.Cause = cause
		}
		if cause != "" {
			continue
		}
		for _, source := range node.sources {
			if !seen[source] {
				seen[source] = true
				queue = append(queue, source)
			}
		}
	}
	if root.decision == revisionDecisionTrusted && len(root.sources) == 0 && !root.scriptReplaced {
		out.Trusted = &root.revision
	}
	return out, nil
}

// unknownCause says why the rule of effectiveProvenance makes the class of a
// run unknown. It is empty when the class comes from the records.
func unknownCause(runID uuid.UUID, node provenanceNode, nodes map[uuid.UUID]provenanceNode) string {
	for _, source := range node.sources {
		switch {
		case !nodes[source].exists:
			return fmt.Sprintf("the source run %s is gone", source)
		case nodes[source].class == "":
			return fmt.Sprintf("the source run %s has no provenance record", source)
		}
	}
	if node.keyUnreadable {
		return fmt.Sprintf("the key of the run %s names no valid source run", runID)
	}
	if node.scriptReplaced && !node.linked {
		return fmt.Sprintf("the run %s did not read its script from its job", runID)
	}
	return ""
}

// readProvenanceChain reads the rows of provenanceChainSQL.
func readProvenanceChain(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (map[uuid.UUID]provenanceNode, error) {
	rows, err := tx.Query(ctx, provenanceChainSQL, runID)
	if err != nil {
		return nil, fmt.Errorf("read the provenance of a run: %w", err)
	}
	defer rows.Close()
	nodes := map[uuid.UUID]provenanceNode{}
	for rows.Next() {
		var id uuid.UUID
		var n provenanceNode
		if err := rows.Scan(&id, &n.exists, &n.class, &n.scriptReplaced, &n.linked, &n.sources, &n.keyUnreadable,
			&n.decision, &n.revision.Repository, &n.revision.Ref, &n.revision.Commit); err != nil {
			return nil, fmt.Errorf("scan the provenance of a run: %w", err)
		}
		nodes[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the provenance of a run: %w", err)
	}
	return nodes, nil
}
