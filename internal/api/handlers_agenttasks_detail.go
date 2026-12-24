package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const (
	// The number of transcript lines that the route answers.
	defaultTaskTranscriptLines = 100
	maxTaskTranscriptLines     = 500
	// taskEventPageSize is the page size of the read of the events of a run.
	taskEventPageSize = 1000
)

// AgentTaskRunDetail is one run of an agent task with its texts. The program in
// the sandbox writes the transcript, the result, the usage, and the text of the
// approval. Each reader must handle them as data.
type AgentTaskRunDetail struct {
	AgentTaskRunView
	// ErrorMessage explains ErrorCode. It is nil without an error.
	ErrorMessage *string        `json:"errorMessage"`
	Inputs       map[string]any `json:"inputs,omitempty"`
	// Result is the result file of the run. It is absent without one.
	Result json.RawMessage `json:"result,omitempty"`
	// Approval is the open approval of a run that waits for a person.
	Approval *AgentTaskRunApproval `json:"approval,omitempty"`
	// PullRequest is the present state of the pull request of the run.
	PullRequest *AgentTaskPullRequestState `json:"pullRequest,omitempty"`
	Transcript  TextWindow                 `json:"transcript"`
	// Omitted names each field that a bounded read left out.
	Omitted []string `json:"omitted,omitempty"`
}

// AgentTaskPullRequestState is what Varroa knows now about the pull request of a run.
type AgentTaskPullRequestState struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
	// ActiveRun is the run that works on the pull request. No other run can start.
	ActiveRun string `json:"activeRun,omitempty"`
	// Rounds is the number of runs with no person since the last request of a person.
	Rounds    int `json:"rounds"`
	MaxRounds int `json:"maxRounds"`
	// WaitsForPerson is true after an event came and all rounds were used.
	WaitsForPerson bool `json:"waitsForPerson"`
}

// AgentTaskRunApproval is the push that a person approves or denies.
type AgentTaskRunApproval struct {
	// Tool is open_pull_request, or update_pull_request for a follow-up.
	Tool string `json:"tool"`
	// URL is the dashboard page of the decision. It is empty without a dashboard
	// address.
	URL        string    `json:"url,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Repository string    `json:"repository"`
	// Base is the target branch. Empty means the default branch.
	Base       string                  `json:"base"`
	Branch     string                  `json:"branch"`
	Title      string                  `json:"title"`
	Body       string                  `json:"body,omitempty"`
	Commits    []forgeapi.BundleCommit `json:"commits,omitempty"`
	Files      []string                `json:"files,omitempty"`
	Insertions int                     `json:"insertions"`
	Deletions  int                     `json:"deletions"`
	// PullRequestNumber and PullRequestURL name the pull request of a follow-up.
	PullRequestNumber int    `json:"pullRequestNumber,omitempty"`
	PullRequestURL    string `json:"pullRequestUrl,omitempty"`
	// Conflicts names the files that were in conflict.
	Conflicts []string `json:"conflicts,omitempty"`
}

// AgentTaskRunRead selects what one read of a run answers.
type AgentTaskRunRead struct {
	// FromLine and Lines select the lines of the transcript. A FromLine of zero
	// selects the last lines.
	FromLine int64
	Lines    int
	// MaxBytes bounds the JSON of the whole answer. Zero keeps each field whole.
	MaxBytes int
}

// GetAgentTaskRun returns one run of a task with a part of its transcript. It has
// the read check of the session routes, and a run of another task answers 404.
func (s *Server) GetAgentTaskRun(ctx context.Context, claims *auth.Claims, tenant, name, namespace, run string, read AgentTaskRunRead) (AgentTaskRunDetail, *ServiceError) {
	in, serr := s.readableAgentTasks(ctx, claims, tenant)
	if serr != nil {
		return AgentTaskRunDetail{}, serr
	}
	t, sess, serr := s.agentTaskRun(ctx, claims, in, tenant, name, namespace, run, sessionView)
	if serr != nil {
		return AgentTaskRunDetail{}, serr
	}
	broken := func(err error) (AgentTaskRunDetail, *ServiceError) {
		s.deps.Logger.Error("agent task run", "run", sess.ID, "error", err)
		return AgentTaskRunDetail{}, &ServiceError{Status: http.StatusInternalServerError, Message: "read the run failed"}
	}
	var texts taskRunTexts
	for after := 0; ; {
		page, err := s.deps.Assistant.Store.Events(ctx, sess.ID, after, taskEventPageSize)
		if err != nil {
			return AgentTaskRunDetail{}, s.assistantStoreFault(err)
		}
		for _, ev := range page {
			if err := texts.add(ev); err != nil {
				return broken(err)
			}
			after = ev.Seq
		}
		if len(page) < taskEventPageSize {
			break
		}
	}
	view, snap, err := agentTaskRunView(sess, texts.failure.Code)
	if err != nil {
		return broken(err)
	}
	out := AgentTaskRunDetail{
		AgentTaskRunView: view, ErrorMessage: textOrNil(cleanTaskText(texts.failure.Message)), Inputs: snap.Inputs, Result: texts.result,
	}
	if sess.State == agent.StateWaitingApproval {
		if out.Approval, serr = s.agentTaskRunApproval(ctx, t, sess.ID, snap); serr != nil {
			return AgentTaskRunDetail{}, serr
		}
	}
	if out.PullRequest, serr = s.pullRequestState(ctx, sess, snap); serr != nil {
		return AgentTaskRunDetail{}, serr
	}
	budget := RunLogTextMaxBytes
	if read.MaxBytes > 0 {
		budget = out.fit(read.MaxBytes)
	}
	var lines []string
	if text := strings.TrimSuffix(texts.output.String(), "\n"); text != "" {
		lines = strings.Split(text, "\n")
	}
	out.Transcript = buildTextWindow(len(lines), func(i int) string { return cleanTaskLine(lines[i]) }, read.FromLine, read.Lines, budget)
	return out, nil
}

// taskRunTexts collects the texts of a run from its events.
type taskRunTexts struct {
	output strings.Builder
	stream string
	open   bool
	// failure is the last error event.
	failure agent.ErrorPayload
	result  json.RawMessage
}

func (x *taskRunTexts) add(ev agent.Event) error {
	switch ev.Type {
	case agent.EventOutput:
		var p agent.OutputPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("read the output event %d: %w", ev.Seq, err)
		}
		// A chunk of the other stream starts a line, so the two streams never share one.
		if x.open && p.Stream != x.stream {
			x.output.WriteByte('\n')
		}
		x.output.WriteString(p.Text)
		x.stream, x.open = p.Stream, !strings.HasSuffix(p.Text, "\n")
	case agent.EventError:
		if err := json.Unmarshal(ev.Payload, &x.failure); err != nil {
			return fmt.Errorf("read the error event %d: %w", ev.Seq, err)
		}
	case agent.EventResult:
		var p map[string]json.RawMessage
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return fmt.Errorf("read the result event %d: %w", ev.Seq, err)
		}
		// The event of the git bundle has no result key.
		if raw, ok := p["result"]; ok {
			x.result = raw
		}
	}
	return nil
}

// pullRequestState reads the record of the pull request of a run. It is nil when the run
// has no number, or when no record of the same task and Tenant object exists.
func (s *Server) pullRequestState(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) (*AgentTaskPullRequestState, *ServiceError) {
	if sess.PullRequest == nil {
		return nil, nil
	}
	row, err := s.deps.Assistant.Store.PullRequestRow(ctx, sess.Principal, *sess.PullRequest)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, s.assistantStoreFault(err)
	}
	if row.TaskUID != string(snap.Task.UID) || row.TenantUID != string(snap.TenantUID) {
		return nil, nil
	}
	out := &AgentTaskPullRequestState{Number: row.Record.Number, URL: row.Record.URL, Branch: row.Record.Branch, Base: row.Record.Base}
	if row.Active() {
		out.ActiveRun = row.ID.String()
	}
	out.Rounds, out.MaxRounds = row.Record.Round, followup.MaxRounds
	if out.WaitsForPerson, err = s.deps.Assistant.Store.WaitsForPerson(ctx, sess.Principal, row.Record.Number, row); err != nil {
		return nil, s.assistantStoreFault(err)
	}
	return out, nil
}

// agentTaskRunApproval returns the open approval of a run. It is nil when the
// approval ended after the read of the run.
func (s *Server) agentTaskRunApproval(ctx context.Context, t *v1alpha1.AgentTask, run uuid.UUID, snap snapshot.Snapshot) (*AgentTaskRunApproval, *ServiceError) {
	page, err := s.deps.Assistant.Store.ListApprovals(ctx, store.ApprovalQuery{SessionID: run, State: agent.ApprovalPending, Limit: 1})
	if err != nil {
		return nil, s.assistantStoreFault(err)
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	args, err := approval.Read(page.Items[0], snap)
	if err != nil {
		s.deps.Logger.Error("agent task run", "run", run, "error", err)
		return nil, &ServiceError{Status: http.StatusInternalServerError, Message: "read the run failed"}
	}
	out := &AgentTaskRunApproval{
		Tool: page.Items[0].Tool, PullRequestNumber: args.PullRequestNumber, PullRequestURL: args.PullRequestURL,
		ExpiresAt: page.Items[0].ExpiresAt, Repository: args.Repo, Base: args.Base, Branch: args.Branch,
		Title: cleanTaskLine(args.Title), Body: cleanTaskText(args.Body), Insertions: args.Insertions, Deletions: args.Deletions,
	}
	for _, c := range args.Commits {
		out.Commits = append(out.Commits, forgeapi.BundleCommit{SHA: c.SHA, Subject: cleanTaskLine(c.Subject)})
	}
	for _, f := range args.Files {
		out.Files = append(out.Files, cleanTaskLine(f))
	}
	for _, f := range args.Conflicts {
		out.Conflicts = append(out.Conflicts, cleanTaskLine(f))
	}
	if s.deps.DashboardURL != "" {
		out.URL = strings.TrimRight(s.deps.DashboardURL, "/") + "/pipelines/" + url.PathEscape(t.Spec.TenantRef.Name) + "/tasks/" + url.PathEscape(t.Name) +
			"?" + url.Values{"namespace": {t.Namespace}, "tab": {"approvals"}}.Encode()
	}
	return out, nil
}

// fit leaves out the largest texts until the answer without its transcript uses at
// most half of limit, and it names each one in Omitted. It returns the bytes that
// the transcript can use.
func (d *AgentTaskRunDetail) fit(limit int) int {
	type part struct {
		name string
		size int
		drop func()
	}
	parts := []part{
		{"usage", jsonSize(d.Usage), func() { d.Usage = nil }},
		{"result", jsonSize(d.Result), func() { d.Result = nil }},
		{"inputs", jsonSize(d.Inputs), func() { d.Inputs = nil }},
	}
	if a := d.Approval; a != nil {
		parts = append(parts,
			part{"approval.body", jsonSize(a.Body), func() { a.Body = "" }},
			part{"approval.commits", jsonSize(a.Commits), func() { a.Commits = nil }},
			part{"approval.files", jsonSize(a.Files), func() { a.Files = nil }},
			part{"approval.conflicts", jsonSize(a.Conflicts), func() { a.Conflicts = nil }},
		)
	}
	slices.SortStableFunc(parts, func(a, b part) int { return b.size - a.size })
	for _, p := range parts {
		if jsonSize(d) <= limit/2 {
			break
		}
		p.drop()
		d.Omitted = append(d.Omitted, p.name)
	}
	return limit - jsonSize(d)
}

// jsonSize returns the length of the JSON of v. Each v of this file marshals.
func jsonSize(v any) int {
	raw, _ := json.Marshal(v)
	return len(raw)
}

// cleanTaskText applies cleanTaskLine to each line of text.
func cleanTaskText(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = cleanTaskLine(l)
	}
	return strings.Join(lines, "\n")
}

// cleanTaskLine removes each terminal control sequence and each other control
// character except the tab from one line. A carriage return inside the line
// becomes a space, so it hides no text.
func cleanTaskLine(line string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return r
		case r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, stripANSIEscapes(strings.TrimRight(line, "\r")))
}

// handleGetAgentTaskRun serves GET /pipelines/{tenant}/tasks/{task}/runs/{run}.
func (s *Server) handleGetAgentTaskRun(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	read := AgentTaskRunRead{Lines: defaultTaskTranscriptLines}
	if raw := q.Get("lines"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxTaskTranscriptLines {
			s.writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("lines must be between 1 and %d", maxTaskTranscriptLines))
			return
		}
		read.Lines = n
	}
	if raw := q.Get("fromLine"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			s.writeJSONError(w, http.StatusBadRequest, "fromLine must be at least 1")
			return
		}
		read.FromLine = n
	}
	out, serr := s.GetAgentTaskRun(r.Context(), auth.ClaimsFromContext(r.Context()), r.PathValue("tenant"), r.PathValue("task"),
		q.Get("namespace"), r.PathValue("run"), read)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}
