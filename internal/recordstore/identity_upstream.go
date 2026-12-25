package recordstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// maxRunSources is the number of source runs that a walk follows.
const maxRunSources = 8

// sourceRunSQL answers the run that a retry, a restart, or a replay key of the
// row c names, and NULL for each other key. A cell sends its own key, so the
// pattern accepts only a complete identifier, and the cast never fails.
const sourceRunSQL = `substring(c.intent_key from
	'^(?:retry:(?=[^:]*$)|(?:replay|restart):)([0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})(?::|$)')::uuid`

// runSourcesSQL starts at the run $1 and follows the sources, with at most
// maxRunSources of them. A row of another cluster, tenant, or job counts as
// missing. follow is a condition on the row c that a step needs.
func runSourcesSQL(follow string) string {
	return fmt.Sprintf(`
		WITH RECURSIVE chain AS (
			SELECT intent_key, script_replaced, cluster, tenant, job_path, 0 AS depth
			  FROM varroa.run_intents WHERE run_id = $1
			UNION ALL
			SELECT s.intent_key, s.script_replaced, s.cluster, s.tenant, s.job_path, c.depth + 1
			  FROM chain c
			  JOIN varroa.run_intents s ON s.run_id = %s
			   AND s.cluster = c.cluster AND s.tenant = c.tenant AND s.job_path = c.job_path
			 WHERE c.depth < %d AND %s
		)
		SELECT intent_key, script_replaced, cluster, tenant, job_path
		  FROM chain ORDER BY depth DESC LIMIT 1`, sourceRunSQL, maxRunSources, follow)
}

var (
	upstreamSourcesSQL = runSourcesSQL(`c.intent_key ~ '^(retry|replay|restart):'`)
	markedSourcesSQL   = runSourcesSQL(`NOT c.script_replaced AND c.intent_key LIKE 'restart:%'`)
)

// lastSource is the row where a walk ends.
type lastSource struct {
	intentKey      string
	scriptReplaced bool
	cluster        string
	tenant         string
	jobPath        string
}

// readLastSource runs a walk. found is false when the first run has no row.
func readLastSource(ctx context.Context, db livenessQuerier, query string, runID uuid.UUID) (last lastSource, found bool, err error) {
	err = db.QueryRow(ctx, query, runID).Scan(&last.intentKey, &last.scriptReplaced, &last.cluster, &last.tenant, &last.jobPath)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return lastSource{}, false, nil
	case err != nil:
		return lastSource{}, false, fmt.Errorf("follow the sources of a run: %w", err)
	}
	return last, true, nil
}

// upstreamTenantOf answers the tenant that started runID. A retry, a restart, and
// a replay have the starter of their source. It answers identity.UnknownTenant
// when a row is missing, when there are too many sources, and when the recorder
// did not start the run that an upstream key names. A key alone proves nothing,
// because a cell sends its own key.
func upstreamTenantOf(ctx context.Context, db livenessQuerier, runID uuid.UUID) (string, error) {
	last, found, err := readLastSource(ctx, db, upstreamSourcesSQL, runID)
	if err != nil || !found {
		return identity.UnknownTenant, err
	}
	scheme, err := ParseIntentKey(last.intentKey)
	if err != nil {
		return identity.UnknownTenant, nil //nolint:nilerr // A key with no known form proves no starter.
	}
	switch scheme {
	case IntentSchemeUpstream:
		return producerTenant(ctx, db, last)
	case IntentSchemeRetry, IntentSchemeReplay, IntentSchemeRestart:
		// The walk ended at a key that still names a source.
		return identity.UnknownTenant, nil
	default:
		return last.tenant, nil
	}
}

// producerTenant answers the tenant of the run that the upstream key of child
// names. The producer can belong to another tenant, so its row is read by the
// identifier alone. The origin row that the recorder wrote is the proof.
func producerTenant(ctx context.Context, db livenessQuerier, child lastSource) (string, error) {
	producer, _, ok := upstreamRunFromIntentKey(child.intentKey)
	if !ok {
		return identity.UnknownTenant, nil
	}
	matches, err := upstreamOriginMatches(ctx, db, child.intentKey, child.cluster, child.tenant, child.jobPath)
	if err != nil || !matches {
		return identity.UnknownTenant, err
	}
	var tenant string
	err = db.QueryRow(ctx, `SELECT tenant FROM varroa.run_intents WHERE run_id = $1`, producer).Scan(&tenant)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return identity.UnknownTenant, nil
	case err != nil:
		return identity.UnknownTenant, fmt.Errorf("read the producer of a run: %w", err)
	}
	return tenant, nil
}

// scriptMarked reports whether runID runs a replaced script. The mark of the row
// can be false for a run that an earlier recorder granted, so the key also
// decides: a replay counts, and a restart has the mark of its source. A missing
// source and a walk that is too long count as replaced, which is the safe side.
func scriptMarked(ctx context.Context, db livenessQuerier, runID uuid.UUID) (bool, error) {
	last, found, err := readLastSource(ctx, db, markedSourcesSQL, runID)
	if err != nil || !found {
		return true, err
	}
	return last.scriptReplaced ||
		strings.HasPrefix(last.intentKey, string(IntentSchemeReplay)+":") ||
		strings.HasPrefix(last.intentKey, string(IntentSchemeRestart)+":"), nil
}
