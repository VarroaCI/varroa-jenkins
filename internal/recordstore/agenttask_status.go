package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// taskResultLimit bounds the encoded result in an answer. The encoded form
	// can be longer than the file of the task, because JSON escapes characters.
	taskResultLimit = 256 << 10
	// taskResultDepth bounds the levels of maps and lists in a result.
	taskResultDepth = 64

	taskResultTooLarge = "too_large"
	taskResultTooDeep  = "too_deep"
)

// TaskAnswer is what a build may know about a task run that it started. It holds
// no log, no transcript, no bundle, and no right of the task.
//
// A reader reads Admission first. Only an accepted admission gives State and the
// fields after it. A failed admission stays the answer for ever.
type TaskAnswer struct {
	Admission       string `json:"admission"`
	AdmissionReason string `json:"admission_reason,omitempty"`
	State           string `json:"state,omitempty"`
	// TaskRun is the id of the task run.
	TaskRun    string `json:"task_run,omitempty"`
	Task       string `json:"task,omitempty"`
	Tenant     string `json:"tenant,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	// Result is the JSON value of the result file of an ended run. JSON null is
	// a result, and an absent field is no result.
	Result json.RawMessage `json:"result,omitempty"`
	// ResultOmitted is too_large or too_deep when the run has a result that the
	// answer does not hold.
	ResultOmitted  string     `json:"result_omitted,omitempty"`
	PullRequestURL string     `json:"pull_request_url,omitempty"`
	URL            string     `json:"url,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
}

// taskStatus answers a poll. A plain poll writes nothing and takes no row lock, so
// it waits for no writer. One snapshot holds the owner and the link row: a cell that
// loses the run during the poll never reads the row of the new owner. A poll of a
// join takes the locks of a write, in taskJoinStatus.
func taskStatus(ctx context.Context, pool *pgxpool.Pool, deps AgentTaskDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	if refusal := taskRequestRefusal(deps, req); refusal != nil {
		return *refusal, nil
	}
	if req.Join {
		return taskJoinStatus(ctx, pool, deps, req)
	}
	var resp CrossTenantResponse
	err := inTaskTx(ctx, pool, oneSnapshot, func(tx pgx.Tx) (bool, error) {
		facts, refusal, err := taskCaller(ctx, tx, req)
		if err != nil {
			return false, err
		}
		if refusal == nil && facts.row == nil {
			refusal = taskRowMissing()
		}
		if refusal != nil {
			resp = *refusal
			return false, nil
		}
		resp.Task, err = taskAnswer(ctx, tx, deps, facts.row)
		return false, err
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	return resp, nil
}

// taskRowMissing refuses a key that has no row of the calling run.
func taskRowMissing() *CrossTenantResponse {
	return taskRefusal(ReasonNotFound, "this run started no task run with this step")
}

// present gives the state of the task run: the one of the session, or the copy
// of the row after the retention deleted the session.
func (r *taskLinkRow) present() taskEnd {
	if r.session != nil {
		return *r.session
	}
	return r.own
}

// ended reports a task run that has a final state.
func (e taskEnd) ended() bool {
	switch e.state {
	case "completed", "failed", "cancelled", "skipped", "expired":
		return true
	}
	return false
}

// taskAnswer builds the answer of one link row.
func taskAnswer(ctx context.Context, tx pgx.Tx, deps AgentTaskDeps, row *taskLinkRow) (*TaskAnswer, error) {
	answer := &TaskAnswer{
		Admission: row.admission, AdmissionReason: row.admissionReason,
		Task: row.taskName, Tenant: row.taskTenant,
	}
	if row.admission != taskAdmissionAccepted {
		return answer, nil
	}
	now := row.present()
	answer.State = now.state
	answer.ExitCode, answer.SkipReason, answer.ErrorCode = now.exitCode, now.skipReason, now.errorCode
	answer.PullRequestURL = now.pullRequestURL
	answer.StartedAt, answer.EndedAt = now.startedAt, now.endedAt
	if row.sessionID != nil {
		answer.TaskRun = row.sessionID.String()
		answer.URL = taskRunURL(deps.DashboardURL, row)
	}
	if !now.ended() {
		return answer, nil
	}

	raw, err := readTaskEnd(ctx, tx, row, answer)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return answer, nil
	}
	answer.Result, answer.ResultOmitted, err = boundTaskResult(raw)
	return answer, err
}

// taskResultEventSQL answers the result of the session with the id session, a
// column or a parameter. The result event of the git bundle has no key result.
func taskResultEventSQL(session string) string {
	return `
	SELECT e.payload->'result' FROM varroa.agent_session_events e
	 WHERE e.session_id = ` + session + ` AND e.type = 'result' AND e.payload ? 'result'
	 ORDER BY e.seq LIMIT 1`
}

// taskErrorCodeSQL answers the code of the last error event of the session $1.
const taskErrorCodeSQL = `
	SELECT COALESCE(payload->>'code', '') FROM varroa.agent_session_events
	 WHERE session_id = $1 AND type = 'error'
	 ORDER BY seq DESC LIMIT 1`

// taskResultCopySQL answers the result that the row of $1, the id of its
// session, keeps after the retention deleted the session.
const taskResultCopySQL = `
	SELECT result FROM varroa.run_agent_tasks WHERE session_id = $1 AND result IS NOT NULL LIMIT 1`

// readTaskEnd reads the result of an ended task run and sets the error code of a
// present session on answer. It answers nil for no result.
func readTaskEnd(ctx context.Context, tx pgx.Tx, row *taskLinkRow, answer *TaskAnswer) ([]byte, error) {
	if row.sessionID == nil {
		return nil, nil
	}
	query := taskResultCopySQL
	if row.session != nil {
		query = taskResultEventSQL("$1")
		code, err := optionalTaskValue(ctx, tx, taskErrorCodeSQL, *row.sessionID)
		if err != nil {
			return nil, fmt.Errorf("read the error code of a task run: %w", err)
		}
		answer.ErrorCode = string(code)
	}
	raw, err := optionalTaskValue(ctx, tx, query, *row.sessionID)
	if err != nil {
		return nil, fmt.Errorf("read the result of a task run: %w", err)
	}
	return raw, nil
}

// optionalTaskValue answers the one value of query, and nil for no row.
func optionalTaskValue(ctx context.Context, tx pgx.Tx, query string, sessionID uuid.UUID) ([]byte, error) {
	var value []byte
	err := tx.QueryRow(ctx, query, sessionID).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return value, err
}

// boundTaskResult answers the encoded result, or the cause that the answer holds
// none.
func boundTaskResult(raw []byte) (result json.RawMessage, omitted string, err error) {
	// The answer encodes the value again, so the size is the one of that form.
	encoded, err := json.Marshal(json.RawMessage(raw))
	if err != nil {
		return nil, "", errors.New("encode the result of a task run")
	}
	if len(encoded) > taskResultLimit {
		return nil, taskResultTooLarge, nil
	}
	depth, err := jsonDepth(encoded)
	if err != nil {
		return nil, "", errors.New("read the result of a task run")
	}
	if depth > taskResultDepth {
		return nil, taskResultTooDeep, nil
	}
	return encoded, "", nil
}

// jsonDepth answers the levels of maps and lists in one JSON value. A text, a
// number, a boolean, and null have no level.
func jsonDepth(raw []byte) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	level, deepest := 0, 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return deepest, nil
		}
		if err != nil {
			return 0, err
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			level++
			deepest = max(deepest, level)
		case json.Delim('}'), json.Delim(']'):
			level--
		}
	}
}

// taskDashboard answers the origin that starts each task link. It answers false
// for an address with another part, a path included, because each part can carry
// a credential and a build reads the link.
func taskDashboard(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(raw, "?#") {
		return "", false
	}
	if path := u.EscapedPath(); path != "" && path != "/" {
		return "", false
	}
	return strings.TrimSuffix(u.String(), "/"), true
}

// logTaskDashboard writes one line when the answers of the task kinds hold no
// link because of a wrong address. The line never holds the address.
func logTaskDashboard(logger *slog.Logger, deps AgentTaskDeps) {
	if !deps.AgentTasks || deps.DashboardURL == "" {
		return
	}
	if _, ok := taskDashboard(deps.DashboardURL); !ok {
		logger.Error("the dashboard address is no http or https address without user info, path, query, and fragment; " +
			"the answers of agent tasks hold no link")
	}
}

// taskRunURL gives the page of a task run in the dashboard. It is empty when
// taskDashboard refuses the address, and the answer then has no key url.
func taskRunURL(dashboardURL string, row *taskLinkRow) string {
	base, ok := taskDashboard(dashboardURL)
	if !ok {
		return ""
	}
	query := url.Values{"run": {row.sessionID.String()}}
	if row.taskNamespace != "" {
		query.Set("namespace", row.taskNamespace)
	}
	return base + "/pipelines/" + url.PathEscape(row.taskTenant) +
		"/tasks/" + url.PathEscape(row.taskName) + "?" + query.Encode()
}
