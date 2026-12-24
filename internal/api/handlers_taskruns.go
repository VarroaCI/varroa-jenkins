package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// The limits of the report routes. A body holds data that Varroa does not trust.
const (
	taskOutputMaxBody  = 64 << 10
	taskResultMaxBody  = 64 << 10
	taskUsageMaxBody   = 16 << 10
	taskExitMaxBody    = 1 << 10
	taskFileMaxBytes   = 256 << 10
	taskOutputMaxTotal = 8 << 20
	// taskOutputMaxChunks bounds the event rows of a run. The shim sends at most
	// one chunk each second for each of its two streams, and more only for a full
	// chunk. A run of 4 hours that always prints sends about 29000.
	taskOutputMaxChunks = 1 << 16
	// taskOutputMaxSeq is the largest number that a JSON number of the run context
	// keeps exact. A larger one would make the report of the run unreadable.
	taskOutputMaxSeq = 1 << 53
)

// taskProbeGoal replaces the goal of a probe run. The run checks the image, so
// the work of the task must not start.
const taskProbeGoal = "This run is a check of the image. Write one short line of text to standard output. Then stop. Do no other work."

// TaskFile is the file that a run reads its task from. It holds no credential:
// ReachEnv names the variables that get a placeholder value.
type TaskFile struct {
	Goal        string                   `json:"goal"`
	Model       string                   `json:"model"`
	Trigger     TaskFileTrigger          `json:"trigger"`
	Inputs      map[string]any           `json:"inputs"`
	Limits      v1alpha1.AgentTaskLimits `json:"limits"`
	Probe       bool                     `json:"probe"`
	Workspace   *TaskFileWorkspace       `json:"workspace"`
	PullRequest bool                     `json:"pullRequest"`
	ReachEnv    []string                 `json:"reachEnv"`
	// PrivateCanaryHost is a host that the sandbox must not reach. Only the file
	// of a probe run holds it.
	PrivateCanaryHost string `json:"privateCanaryHost,omitempty"`
	// FollowUp tells the command why it changes a pull request. A first run has none.
	FollowUp *TaskFileFollowUp `json:"followUp,omitempty"`
}

// TaskFileFollowUp names the pull request that a follow-up changes.
type TaskFileFollowUp struct {
	Cause       string              `json:"cause"`
	Round       int                 `json:"round"`
	PullRequest TaskFilePullRequest `json:"pullRequest"`
	// TargetBranch is the branch of the workspace that holds the target head.
	TargetBranch string `json:"targetBranch"`
	// Build is the failed build of the cause build_failed.
	Build *snapshot.FailedBuild `json:"build,omitempty"`
	// Review is the review of the cause changes_requested.
	Review *snapshot.Review `json:"review,omitempty"`
}

// TaskFilePullRequest is the pull request of a follow-up.
type TaskFilePullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
}

// TaskFileTrigger is the trigger that started the run.
type TaskFileTrigger struct {
	Type string `json:"type"`
}

// TaskFileWorkspace is the workspace of a task file. FetchRef is empty when the
// base commit is enough.
type TaskFileWorkspace struct {
	Repository string `json:"repository"`
	FetchRef   string `json:"fetchRef"`
	// TargetCommit is the target head of a follow-up.
	TargetCommit string `json:"targetCommit,omitempty"`
}

// taskReporter returns the run of a report route. Only the session token of the
// run itself passes. It writes the refusal and answers false for each other caller.
func (s *Server) taskReporter(w http.ResponseWriter, r *http.Request) (store.Store, uuid.UUID, bool) {
	cred, _ := auth.CredentialFrom(r.Context())
	session, _ := auth.AgentSessionFrom(r.Context())
	run := r.PathValue("run")
	id, ok := sessionUUID(run)
	if cred.Kind != auth.CredentialAgentTask || !ok || session != run {
		s.writeJSONError(w, http.StatusForbidden, "only the run itself can report")
		return nil, id, false
	}
	if s.deps.Assistant == nil {
		s.writeServiceError(w, &ServiceError{Status: http.StatusServiceUnavailable, Code: assistantErrDisabled, Message: "the assistant is not enabled"})
		return nil, id, false
	}
	return s.deps.Assistant.Store, id, true
}

// taskReport records the time of an accepted report. It writes the refusal and
// answers false when the run is not running.
func (s *Server) taskReport(w http.ResponseWriter, r *http.Request, st store.Store, id uuid.UUID) bool {
	return s.taskReportOK(w, st.Report(r.Context(), id, time.Now()))
}

// taskReportOK writes the refusal of a store error and answers false for one.
func (s *Server) taskReportOK(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrConflict):
		s.writeJSONError(w, http.StatusConflict, "the run is not running")
	default:
		s.writeServiceError(w, s.assistantStoreFault(err))
	}
	return false
}

// taskBody reads one JSON value of at most limit bytes into out. It writes the
// refusal and answers false for a body that is larger or that is no JSON value.
func (s *Server) taskBody(w http.ResponseWriter, r *http.Request, limit int64, out any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		s.writeJSONError(w, http.StatusRequestEntityTooLarge, "the body is too large")
		return false
	case err != nil:
		s.writeJSONError(w, http.StatusBadRequest, "cannot read the body")
		return false
	}
	if json.Unmarshal(raw, out) != nil {
		s.writeJSONError(w, http.StatusUnprocessableEntity, "the body is not valid JSON for this route")
		return false
	}
	return true
}

// handleGetTaskFile serves GET /task-runs/{run}/task.
func (s *Server) handleGetTaskFile(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok || !s.taskReport(w, r, st, id) {
		return
	}
	sess, err := st.GetSession(r.Context(), id)
	if err != nil {
		s.writeServiceError(w, s.assistantStoreFault(err))
		return
	}
	snap, err := snapshot.Read(sess)
	if err != nil {
		s.deps.Logger.Error("task file", "run", id, "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "read the run failed")
		return
	}
	if err := snapshot.Known(sess); err != nil {
		// The program tries again, and a newer replica can answer.
		s.deps.Logger.Warn("task file", "run", id, "error", err)
		s.writeJSONError(w, http.StatusServiceUnavailable, "a newer version of Varroa started this run; try again")
		return
	}
	file := taskFileOf(snap, s.deps.AgentTaskProbeCanaryHost)
	raw, err := json.Marshal(file)
	if err != nil || len(raw) > taskFileMaxBytes {
		s.deps.Logger.Error("task file", "run", id, "bytes", len(raw), "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "the task file is too large")
		return
	}
	s.writeJSON(w, http.StatusOK, file)
}

func taskFileOf(snap snapshot.Snapshot, canaryHost string) TaskFile {
	out := TaskFile{
		Goal: snap.Goal, Model: snap.Model, Trigger: TaskFileTrigger{Type: snap.Trigger.Type}, Inputs: snap.Inputs,
		Limits: snap.Limits, Probe: snap.Probe, PullRequest: snap.Outputs.PullRequest != nil && !snap.Fork, ReachEnv: []string{},
	}
	if snap.Probe {
		out.Goal, out.PrivateCanaryHost = taskProbeGoal, canaryHost
	}
	if out.Inputs == nil {
		out.Inputs = map[string]any{}
	}
	if snap.Workspace != nil {
		_, fetchRef, _ := snap.PullRequestHead()
		out.Workspace = &TaskFileWorkspace{Repository: snap.Workspace.Repository, FetchRef: fetchRef}
	}
	if snap.IsFollowUp() && out.Workspace != nil {
		p := snap.PullRequest
		out.Workspace.TargetCommit = p.TargetHead
		out.FollowUp = &TaskFileFollowUp{
			Cause: snap.Cause, Round: p.Round, TargetBranch: taskbundle.TargetBranch,
			PullRequest: TaskFilePullRequest{Number: p.Number, URL: p.URL, Branch: p.Branch, Base: p.Base},
		}
		if snap.Event != nil {
			out.FollowUp.Build, out.FollowUp.Review = snap.Event.Build, snap.Event.Review
		}
	}
	for _, reach := range snap.Reach {
		if reach.Env != "" && !slices.Contains(out.ReachEnv, reach.Env) {
			out.ReachEnv = append(out.ReachEnv, reach.Env)
		}
	}
	return out
}

// handleTaskOutput serves POST /task-runs/{run}/output. The text goes only into
// the transcript of the run, never into a log line.
func (s *Server) handleTaskOutput(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok {
		return
	}
	var body struct {
		Seq    int64  `json:"seq"`
		Stream string `json:"stream"`
		Text   string `json:"text"`
	}
	if !s.taskBody(w, r, taskOutputMaxBody, &body) {
		return
	}
	if body.Seq < 1 || body.Seq > taskOutputMaxSeq || body.Text == "" || (body.Stream != "stdout" && body.Stream != "stderr") {
		s.writeJSONError(w, http.StatusUnprocessableEntity, "a chunk needs a seq from 1 to 2^53, a text, and the stream stdout or stderr")
		return
	}
	if !s.taskReport(w, r, st, id) {
		return
	}
	text, _ := snapshot.WithoutNUL(body.Text).(string)
	if _, _, err := st.AppendOutput(r.Context(), id, body.Seq, body.Stream, text, store.OutputLimit{Bytes: taskOutputMaxTotal, Chunks: taskOutputMaxChunks}); !s.taskReportOK(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTaskHeartbeat serves POST /task-runs/{run}/heartbeat.
func (s *Server) handleTaskHeartbeat(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok || !s.taskReport(w, r, st, id) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTaskResult serves PUT /task-runs/{run}/result.
func (s *Server) handleTaskResult(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok {
		return
	}
	var body any
	if !s.taskBody(w, r, taskResultMaxBody, &body) {
		return
	}
	ev, err := agent.NewEvent(agent.EventResult, agent.ResultPayload{Result: snapshot.WithoutNUL(body)})
	if err != nil {
		s.writeJSONError(w, http.StatusUnprocessableEntity, "the body is not valid JSON for this route")
		return
	}
	if !s.taskReport(w, r, st, id) {
		return
	}
	first, err := st.MarkOnce(r.Context(), id, agent.ReportResultSet, ev)
	s.taskOnce(w, first, err, "the run has a result")
}

// handleTaskUsage serves PUT /task-runs/{run}/usage. No budget reads the value.
func (s *Server) handleTaskUsage(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok {
		return
	}
	var body any
	if !s.taskBody(w, r, taskUsageMaxBody, &body) || !s.taskReport(w, r, st, id) {
		return
	}
	first, err := st.MarkOnce(r.Context(), id, agent.ReportUsageSet)
	if err == nil && first {
		err = st.SetTaskContext(r.Context(), id, []string{agent.CtxReport, agent.ReportUsage}, snapshot.WithoutNUL(body))
	}
	s.taskOnce(w, first, err, "the run has a usage report")
}

// handleTaskExit serves POST /task-runs/{run}/exit.
func (s *Server) handleTaskExit(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok {
		return
	}
	var body struct {
		Code *int `json:"code"`
	}
	if !s.taskBody(w, r, taskExitMaxBody, &body) {
		return
	}
	if body.Code == nil || *body.Code < 0 || *body.Code > 255 {
		s.writeJSONError(w, http.StatusUnprocessableEntity, "code must be a number from 0 to 255")
		return
	}
	if !s.taskReport(w, r, st, id) {
		return
	}
	set, err := st.SetExitCode(r.Context(), id, *body.Code, time.Now())
	s.taskOnce(w, set, err, "the run has an exit code")
}

// taskOnce answers a report that a run sends one time.
func (s *Server) taskOnce(w http.ResponseWriter, first bool, err error, repeated string) {
	switch {
	case !s.taskReportOK(w, err):
	case !first:
		s.writeJSONError(w, http.StatusConflict, repeated)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
