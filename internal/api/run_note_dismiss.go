package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// runNoteDismissWait bounds one note dismiss request's wait for the
// recorder's reply. The recorder's own database budget is shorter.
const runNoteDismissWait = 5 * time.Second

// The activity types of a note dismiss and a note restore. Each one names
// the run's cell, so the run's readers read it.
const (
	NoteDismissedType = "pipeline.note_dismissed"
	NoteRestoredType  = "pipeline.note_restored"
)

// ErrRunNoteDismissNotDelivered reports that no record store answered the
// note dismiss request. The record did not change.
var ErrRunNoteDismissNotDelivered = errors.New("no record store received the run note dismiss")

// RunNoteDismisser sends one dismiss or restore request for a run note to
// the recorder and answers its reply. The recorder owns every write to the
// dismiss columns of varroa.run_notes.
type RunNoteDismisser interface {
	DismissNote(ctx context.Context, req recordstore.RunNoteDismissRequest) (recordstore.RunNoteDismissResponse, error)
}

// busRunNoteDismisser is the RunNoteDismisser over the core NATS
// request-reply subject bus.RunNoteDismissSubject.
type busRunNoteDismisser struct {
	conn *bus.Conn
}

// NewBusRunNoteDismisser answers a RunNoteDismisser over conn.
func NewBusRunNoteDismisser(conn *bus.Conn) RunNoteDismisser {
	return &busRunNoteDismisser{conn: conn}
}

// DismissNote encodes req, sends it, and decodes the reply. A request with
// no responder answers an error that wraps ErrRunNoteDismissNotDelivered.
func (b *busRunNoteDismisser) DismissNote(ctx context.Context,
	req recordstore.RunNoteDismissRequest) (recordstore.RunNoteDismissResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return recordstore.RunNoteDismissResponse{}, fmt.Errorf("encode run note dismiss: %w", err)
	}
	msg, err := b.conn.RequestWithContext(ctx, bus.RunNoteDismissSubject, data, runNoteDismissWait)
	if err != nil {
		if bus.IsNoResponder(err) {
			return recordstore.RunNoteDismissResponse{}, fmt.Errorf("%w: %v", ErrRunNoteDismissNotDelivered, err)
		}
		return recordstore.RunNoteDismissResponse{}, fmt.Errorf("request run note dismiss: %w", err)
	}
	var resp recordstore.RunNoteDismissResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return recordstore.RunNoteDismissResponse{}, fmt.Errorf("decode run note dismiss reply: %w", err)
	}
	return resp, nil
}

// DismissRunNote hides one note of a run from every reader, or restores it
// when restore is set. The route pair and the two MCP tools call it, so
// they authorize and refuse alike. The caller needs the tenant write check
// on the run's job, as for a human note. The returned event is nil when the
// write changed nothing; otherwise the caller publishes it with its own
// source and actor.
func (s *Server) DismissRunNote(ctx context.Context, claims *auth.Claims, runID, noteID string,
	restore bool) (RunNoteView, *activity.Event, *ServiceError) {
	if s.deps.RecordStore == nil {
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, _, serr := s.runForWrite(ctx, claims, runID)
	if serr != nil {
		return runNoteJSON{}, nil, serr
	}
	id, err := uuid.Parse(noteID)
	if err != nil {
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusNotFound, Message: "note not found"}
	}
	if s.deps.RunNoteDismisser == nil {
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	waitCtx, cancel := context.WithTimeout(ctx, runNoteDismissWait)
	defer cancel()
	resp, err := s.deps.RunNoteDismisser.DismissNote(waitCtx, recordstore.RunNoteDismissRequest{
		NoteID: id.String(), RunID: run.RunID, Actor: ActorFrom(claims), Restore: restore,
	})
	switch {
	case err != nil:
		s.deps.Logger.Error("run note dismiss", "run", run.RunID, "note", id.String(), "restore", restore, "error", err)
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	case resp.Error == recordstore.RunNoteDismissErrNotFound:
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusNotFound, Message: "note not found"}
	case resp.Error != "", resp.Note == nil:
		s.deps.Logger.Error("run note dismiss refused", "run", run.RunID, "note", id.String(), "code", resp.Error)
		return runNoteJSON{}, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store refused the dismiss"}
	}

	note := toRunNoteJSON(*resp.Note)
	if !resp.Changed {
		return note, nil, nil
	}
	ev := runNoteDismissEvent(run, restore)
	return note, &ev, nil
}

// RunNoteView is one note in the API shape that the note dismiss service
// answers.
type RunNoteView = runNoteJSON

// runNoteDismissEvent builds the activity event of one changed note. It
// names the run's cell, as the run dismiss event does. Source, actor, and
// severity stay empty for the caller.
func runNoteDismissEvent(run recordstore.Run, restore bool) activity.Event {
	label := run.JobPath
	e := activity.Event{
		Type: NoteDismissedType, Cluster: run.Cluster, Namespace: run.Namespace,
		Controller: run.Cell, ItemPath: run.JobPath, Tenant: activity.PipelinesTenant(run.Tenant),
	}
	if run.BuildNumber != nil {
		e.BuildNumber = *run.BuildNumber
		label = fmt.Sprintf("%s #%d", run.JobPath, *run.BuildNumber)
	}
	e.Message = fmt.Sprintf("Note on %s dismissed", label)
	if restore {
		e.Type = NoteRestoredType
		e.Message = fmt.Sprintf("Note on %s restored", label)
	}
	return e
}

// handleDismissRunNote serves POST /runs/{run}/notes/{note}/dismiss.
func (s *Server) handleDismissRunNote(w http.ResponseWriter, r *http.Request) {
	s.serveRunNoteDismiss(w, r, false)
}

// handleRestoreRunNote serves DELETE /runs/{run}/notes/{note}/dismiss.
func (s *Server) handleRestoreRunNote(w http.ResponseWriter, r *http.Request) {
	s.serveRunNoteDismiss(w, r, true)
}

// serveRunNoteDismiss runs DismissRunNote for the route pair and publishes
// the activity event of a changed note with the user source.
func (s *Server) serveRunNoteDismiss(w http.ResponseWriter, r *http.Request, restore bool) {
	claims := auth.ClaimsFromContext(r.Context())
	note, ev, serr := s.DismissRunNote(r.Context(), claims, r.PathValue("run"), r.PathValue("note"), restore)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	if ev != nil {
		ev.Source, ev.Severity, ev.Actor = "user", "info", ActorFrom(claims)
		s.notifyActivity(*ev)
	}
	s.writeJSON(w, http.StatusOK, note)
}
