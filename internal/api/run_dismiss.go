package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// runDismissWait bounds one dismiss request's wait for the recorder's
// reply. The recorder's own database budget is shorter.
const runDismissWait = 5 * time.Second

// The activity types of a dismiss and a restore. Each one names the run's
// cell, so the run's readers read it.
const (
	FailureDismissedType = "pipeline.failure_dismissed"
	FailureRestoredType  = "pipeline.failure_restored"
)

// ErrRunDismissNotDelivered reports that no record store answered the
// dismiss request. The record did not change.
var ErrRunDismissNotDelivered = errors.New("no record store received the run dismiss")

// RunDismisser sends one dismiss request to the recorder and answers its
// reply. The recorder owns every write to the dismiss record of a run.
type RunDismisser interface {
	DismissRun(ctx context.Context, req recordstore.RunDismissRequest) (recordstore.RunDismissResponse, error)
}

// busRunDismisser is the RunDismisser over the core NATS request-reply
// subject bus.RunDismissSubject.
type busRunDismisser struct {
	conn *bus.Conn
}

// NewBusRunDismisser answers a RunDismisser over conn.
func NewBusRunDismisser(conn *bus.Conn) RunDismisser {
	return &busRunDismisser{conn: conn}
}

// DismissRun encodes req, sends it, and decodes the reply. A request with no
// responder answers an error that wraps ErrRunDismissNotDelivered.
func (b *busRunDismisser) DismissRun(ctx context.Context,
	req recordstore.RunDismissRequest) (recordstore.RunDismissResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return recordstore.RunDismissResponse{}, fmt.Errorf("encode run dismiss: %w", err)
	}
	msg, err := b.conn.RequestWithContext(ctx, bus.RunDismissSubject, data, runDismissWait)
	if err != nil {
		if bus.IsNoResponder(err) {
			return recordstore.RunDismissResponse{}, fmt.Errorf("%w: %v", ErrRunDismissNotDelivered, err)
		}
		return recordstore.RunDismissResponse{}, fmt.Errorf("request run dismiss: %w", err)
	}
	var resp recordstore.RunDismissResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return recordstore.RunDismissResponse{}, fmt.Errorf("decode run dismiss reply: %w", err)
	}
	return resp, nil
}

// RunDismissal names the person who dismissed a failed run from the Needs
// attention list, and when (components/schemas.yaml#RunDismissal).
type RunDismissal struct {
	Actor string    `json:"actor"`
	At    time.Time `json:"at"`
}

// runDismissalOf answers the stored dismiss record of a run, or nil.
func runDismissalOf(run recordstore.Run) *RunDismissal {
	if run.DismissedBy == nil || run.DismissedAt == nil {
		return nil
	}
	return &RunDismissal{Actor: *run.DismissedBy, At: *run.DismissedAt}
}

// RunDismissState is the body that POST and DELETE /runs/{run}/dismiss
// answer (components/schemas.yaml#RunDismissState). Dismissal is absent
// when the run holds no record.
type RunDismissState struct {
	RunID     string        `json:"runId"`
	Dismissal *RunDismissal `json:"dismissal,omitempty"`
}

// DismissRunFailure dismisses the failure of one run from the Needs
// attention list, or restores it when restore is set. The route pair and
// the two MCP tools call it, so they authorize and refuse alike. The caller
// needs the tenant write check on the run's job. A dismiss needs a FAILURE
// run. The returned event is nil when the write changed nothing; otherwise
// the caller publishes it with its own source and actor.
func (s *Server) DismissRunFailure(ctx context.Context, claims *auth.Claims, runID string,
	restore bool) (RunDismissState, *activity.Event, *ServiceError) {
	if s.deps.RecordStore == nil {
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, _, serr := s.runForWrite(ctx, claims, runID)
	if serr != nil {
		return RunDismissState{}, nil, serr
	}
	if !restore && (run.Result == nil || *run.Result != "FAILURE") {
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusConflict, Message: "only a failed run can be dismissed"}
	}
	if s.deps.RunDismisser == nil {
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	waitCtx, cancel := context.WithTimeout(ctx, runDismissWait)
	defer cancel()
	resp, err := s.deps.RunDismisser.DismissRun(waitCtx, recordstore.RunDismissRequest{
		RunID: run.RunID, Actor: ActorFrom(claims), Restore: restore,
	})
	switch {
	case err != nil:
		s.deps.Logger.Error("run dismiss", "run", run.RunID, "restore", restore, "error", err)
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	case resp.Error == recordstore.RunDismissErrNotFound:
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusNotFound, Message: "run not found"}
	case resp.Error == recordstore.RunDismissErrNotFailed:
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusConflict, Message: "only a failed run can be dismissed"}
	case resp.Error != "":
		s.deps.Logger.Error("run dismiss refused", "run", run.RunID, "code", resp.Error)
		return RunDismissState{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store refused the dismiss"}
	}

	state := RunDismissState{RunID: run.RunID}
	if resp.DismissedAt != nil {
		state.Dismissal = &RunDismissal{Actor: resp.DismissedBy, At: *resp.DismissedAt}
	}
	if !resp.Changed {
		return state, nil, nil
	}
	ev := runDismissEvent(run, restore)
	return state, &ev, nil
}

// runDismissEvent builds the activity event of one changed record. It names
// the run's cell, as the recorder's build.failed event does, so the readers
// of the cell read it. Source, actor, and severity stay empty for the
// caller.
func runDismissEvent(run recordstore.Run, restore bool) activity.Event {
	label := run.JobPath
	e := activity.Event{
		Type: FailureDismissedType, Cluster: run.Cluster, Namespace: run.Namespace,
		Controller: run.Cell, ItemPath: run.JobPath, Tenant: activity.PipelinesTenant(run.Tenant),
	}
	if run.BuildNumber != nil {
		e.BuildNumber = *run.BuildNumber
		label = fmt.Sprintf("%s #%d", run.JobPath, *run.BuildNumber)
	}
	e.Message = fmt.Sprintf("Failure of %s dismissed from Needs attention", label)
	if restore {
		e.Type = FailureRestoredType
		e.Message = fmt.Sprintf("Failure of %s restored to Needs attention", label)
	}
	return e
}

// handleDismissRun serves POST /runs/{run}/dismiss.
func (s *Server) handleDismissRun(w http.ResponseWriter, r *http.Request) {
	s.serveRunDismiss(w, r, false)
}

// handleRestoreRun serves DELETE /runs/{run}/dismiss.
func (s *Server) handleRestoreRun(w http.ResponseWriter, r *http.Request) {
	s.serveRunDismiss(w, r, true)
}

// serveRunDismiss runs DismissRunFailure for the route pair and publishes
// the activity event of a changed record with the user source.
func (s *Server) serveRunDismiss(w http.ResponseWriter, r *http.Request, restore bool) {
	claims := auth.ClaimsFromContext(r.Context())
	state, ev, serr := s.DismissRunFailure(r.Context(), claims, r.PathValue("run"), restore)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	if ev != nil {
		ev.Source, ev.Severity, ev.Actor = "user", "info", ActorFrom(claims)
		s.notifyActivity(*ev)
	}
	s.writeJSON(w, http.StatusOK, state)
}
