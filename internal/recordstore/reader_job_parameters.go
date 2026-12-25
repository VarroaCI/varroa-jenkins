package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// jobParameterRuns bounds the recent runs that JobParameterDefinitions reads
// before the newest passed run.
const jobParameterRuns = 10

// JobParameterDefinitions answers the recorded parameter definitions of one
// job through readJobParameterDefinitions.
func (r *pgReader) JobParameterDefinitions(ctx context.Context, cluster, tenant, jobPath string, notBefore time.Time) ([]StoredRunInputParameter, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	return readJobParameterDefinitions(ctx, r.pool, cluster, tenant, jobPath, notBefore)
}

// readJobParameterDefinitions answers the recorded parameter definitions of
// one job: the definitions of the newest completed run first, then each one
// that only an older run recorded, down to the newest passed run. A run
// created before a notBefore that is not zero adds nothing.
//
// A run that passed read its whole Jenkinsfile, so its list is complete and
// ends the walk. A run that failed can end before the Jenkinsfile declares a
// parameter. On a new cell pod such a run records none, or only those of the
// item, so its list alone would hide the other parameters of the job.
func readJobParameterDefinitions(ctx context.Context, q rowQuerier, cluster, tenant, jobPath string, notBefore time.Time) ([]StoredRunInputParameter, error) {
	const scope = `
			SELECT run_id, created_at
			FROM varroa.runs
			WHERE cluster = $1 AND tenant = $2 AND job_path = $3 AND ` + historyRunSQL + `
				AND status = '` + StatusCompleted + `'
				AND ($4::timestamptz IS NULL OR created_at >= $4)`
	const newest = `
			ORDER BY created_at DESC, run_id DESC`
	rows, err := q.Query(ctx, `
		WITH chosen AS (
			(`+scope+newest+` LIMIT $5)
			UNION
			(`+scope+` AND result IN ('SUCCESS', 'UNSTABLE')`+newest+` LIMIT 1)
		)
		SELECT COALESCE(r.result IN ('SUCCESS', 'UNSTABLE'), false),
			r.payload->'run.completed'->'payload'->'parameter_definitions'
		FROM chosen
		JOIN varroa.runs r ON r.run_id = chosen.run_id AND r.created_at = chosen.created_at
		ORDER BY r.created_at DESC, r.run_id DESC
	`, cluster, tenant, jobPath, nullableTime(notBefore), jobParameterRuns)
	if err != nil {
		return nil, fmt.Errorf("read job parameter definitions: %w", err)
	}
	defer rows.Close()

	var definitions []StoredRunInputParameter
	seen := map[string]bool{}
	for rows.Next() {
		var passed bool
		var raw []byte
		if err := rows.Scan(&passed, &raw); err != nil {
			return nil, fmt.Errorf("scan job parameter definitions: %w", err)
		}
		var recorded []StoredRunInputParameter
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &recorded); err != nil {
				return nil, fmt.Errorf("decode job parameter definitions: %w", err)
			}
		}
		for _, d := range recorded {
			if !seen[d.Name] {
				seen[d.Name] = true
				definitions = append(definitions, d)
			}
		}
		if passed {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read job parameter definitions: %w", err)
	}
	return definitions, nil
}

// readActionParameterDefinitions answers the definitions that a retry_run or
// trigger_run action carries for params, a JSON object of name to value. It
// reads no run from before the present Tenant object of that name. It reads
// nothing when params names no parameter.
func readActionParameterDefinitions(ctx context.Context, q restoreQuerier, cluster, tenant, jobPath string, params json.RawMessage) ([]StoredRunInputParameter, error) {
	values := actionParameterValues(params)
	if len(values) == 0 {
		return nil, nil
	}
	fence, err := crossTenantRunFence(ctx, q, tenant)
	if err != nil {
		return nil, err
	}
	recorded, err := readJobParameterDefinitions(ctx, q, cluster, tenant, jobPath, fence)
	if err != nil {
		return nil, err
	}
	return SuppliedParameterDefinitions(recorded, values), nil
}

// actionParameterValues decodes the parameters of an action. Text that is not
// a JSON object names no parameter.
func actionParameterValues(params json.RawMessage) map[string]json.RawMessage {
	var values map[string]json.RawMessage
	if json.Unmarshal(params, &values) != nil {
		return nil
	}
	return values
}

// SuppliedParameterDefinitions answers the definitions of the names that a
// start command supplies, in their recorded order. Each one carries the name,
// the type, and the choices alone, because a cell binds a value with these.
func SuppliedParameterDefinitions[V any](recorded []StoredRunInputParameter, supplied map[string]V) []StoredRunInputParameter {
	var out []StoredRunInputParameter
	for _, d := range recorded {
		if _, ok := supplied[d.Name]; ok {
			out = append(out, StoredRunInputParameter{Name: d.Name, Type: d.Type, Choices: d.Choices})
		}
	}
	return out
}
