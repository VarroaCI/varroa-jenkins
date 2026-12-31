package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// assistantKeepalive is how often an idle stream sends a comment line and
// rereads its session.
const assistantKeepalive = 15 * time.Second

// handleStreamAssistantEvents serves GET /assistant/sessions/{id}/events as
// server-sent events. Each event carries its sequence number as its id, so a
// reconnect with Last-Event-ID resumes after the last event the client read.
func (s *Server) handleStreamAssistantEvents(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	rt, sess, ok := s.assistantStreamSession(w, r, claims, r.PathValue("id"))
	if !ok {
		return
	}
	after, err := streamCursor(r)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "after must be a whole number")
		return
	}
	if s.deps.Broadcaster == nil {
		writeAssistantError(s, w, http.StatusServiceUnavailable, assistantErrDisabled, "the event stream is not configured")
		return
	}

	full := s.transcriptFull(r.Context(), claims, sess)
	w, r, stop := s.watchGrant(w, r, "assistant events", s.assistantStreamCheck(claims, sess, full))
	defer stop()
	ctx := r.Context()

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	key := sse.AgentSessionKeyPrefix + sess.ID.String()
	ch := s.deps.Broadcaster.Subscribe(key)
	defer s.deps.Broadcaster.Unsubscribe(key, ch)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// A new projection for each event reads the build again, so a stream that stays
	// open follows a change of the right on it.
	view := func(e agent.Event) agent.Event { return s.newTaskProjection(claims).projectTaskEvent(ctx, sess, e) }
	last, done, err := writeAssistantEvents(ctx, rt, w, sess.ID, after, full, view)
	if err != nil {
		return
	}
	flusher.Flush()
	ticker := time.NewTicker(assistantKeepalive)
	defer ticker.Stop()
	for !done {
		select {
		case <-ctx.Done():
			return
		case _, open := <-ch:
			if !open {
				return
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
		}
		last, done, err = writeAssistantEvents(ctx, rt, w, sess.ID, last, full, view)
		if err != nil {
			return
		}
		flusher.Flush()
	}
}

// assistantStreamSession is the one gate of the assistant: stream scope. The
// ticket mint and GET /assistant/sessions/{id}/events call it, so the two
// answer the same. It applies the assistant gate and the view rule of
// sessionDecision. It answers 503 when the assistant is off, the store
// answers the error of assistantStoreError, and a view that cannot be
// decided now answers 503. Every refusal answers 404, so the answer never
// confirms that another user's session exists. It writes the refusal and
// returns false.
func (s *Server) assistantStreamSession(w http.ResponseWriter, r *http.Request, claims *auth.Claims, rawID string) (*AssistantRuntime, agent.Session, bool) {
	rt, ok := s.assistantOrDisabled(w)
	if !ok {
		return nil, agent.Session{}, false
	}
	id, ok := sessionUUID(rawID)
	if !ok {
		s.writeJSONError(w, http.StatusNotFound, "not found")
		return nil, agent.Session{}, false
	}
	sess, err := rt.Store.GetSession(r.Context(), id)
	if err != nil {
		s.assistantStoreError(w, err)
		return nil, agent.Session{}, false
	}
	d := grantRefused
	if s.assistantGateAllows(claims, sess) {
		d = s.sessionDecision(r.Context(), claims, sess, sessionView)
	}
	switch d {
	case grantAllowed:
		return rt, sess, true
	case grantUnknown:
		s.writeJSONError(w, http.StatusServiceUnavailable, "cannot check the session access now; try again")
	default:
		s.writeJSONError(w, http.StatusNotFound, "not found")
	}
	return nil, agent.Session{}, false
}

// assistantStreamCheck is the grant check of an open transcript stream. It
// applies the gate of assistantStreamSession to the session read at open.
// It also refuses when the view of tool result content differs from full,
// the view of the stream, so the client opens the stream again with the
// present view.
func (s *Server) assistantStreamCheck(claims *auth.Claims, sess agent.Session, full bool) func(context.Context) grantDecision {
	return func(ctx context.Context) grantDecision {
		if !s.assistantGateAllows(claims, sess) {
			return grantRefused
		}
		if d := s.sessionDecision(ctx, claims, sess, sessionView); d != grantAllowed {
			return d
		}
		d := s.transcriptFullDecision(ctx, claims, sess)
		if d == grantUnknown {
			return grantUnknown
		}
		if (d == grantAllowed) != full {
			return grantRefused
		}
		return grantAllowed
	}
}

// streamCursor reads the resume point from Last-Event-ID, or from the after
// query value. It answers zero when neither is set.
func streamCursor(r *http.Request) (int, error) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("after")
	}
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad cursor")
	}
	return n, nil
}

// writeAssistantEvents writes every event after the cursor and reports the
// new cursor, and whether the last event written is a done event. An earlier
// done event does not end the write, so a replay of a session with several
// runs arrives in one burst. full selects whether tool result content is
// written; see assistantEventFrame. view gives each event as the reader can see it.
func writeAssistantEvents(ctx context.Context, rt *AssistantRuntime, w io.Writer, id uuid.UUID, after int, full bool, view func(agent.Event) agent.Event) (int, bool, error) {
	last := after
	ended := false
	for {
		page, err := rt.Store.Events(ctx, id, last, 500)
		if err != nil {
			return last, false, err
		}
		if len(page) == 0 {
			return last, ended, nil
		}
		for _, e := range page {
			frame, err := assistantEventFrame(view(e), full)
			if err != nil {
				return last, false, err
			}
			if _, err := w.Write(frame); err != nil {
				return last, false, err
			}
			last = e.Seq
			ended = e.Type == agent.EventDone
		}
	}
}

// assistantEventFrame encodes one event as an SSE frame. The created_at
// time joins the payload, and the sequence number is the frame id. When full
// is false, a tool_result frame keeps call_id, name, and is_error, but its
// content is empty and withheld is true.
func assistantEventFrame(e agent.Event, full bool) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		payload = map[string]any{}
	}
	if !full && e.Type == agent.EventToolResult {
		payload["content"] = ""
		payload["withheld"] = true
	}
	payload["created_at"] = e.CreatedAt.UTC().Format(time.RFC3339Nano)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, body)), nil
}
