package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// TestCutNoteBody keeps a short body whole and cuts a long one at a rune
// boundary, inside the note limit with the marker at the end.
func TestCutNoteBody(t *testing.T) {
	t.Parallel()
	short := "a short answer"
	if got := cutNoteBody(short); got != short {
		t.Fatalf("short body changed: %q", got)
	}
	long := strings.Repeat("é", recordstore.RunNoteMaxBytes)
	got := cutNoteBody(long)
	if len(got) > recordstore.RunNoteMaxBytes {
		t.Fatalf("cut body is %d bytes, want at most %d", len(got), recordstore.RunNoteMaxBytes)
	}
	if !strings.HasSuffix(got, noteTruncMarker) {
		t.Fatalf("cut body lacks the marker: %q", got[len(got)-40:])
	}
	if !utf8.ValidString(got) {
		t.Fatal("cut body splits a rune")
	}
}

// TestNewestFinalTurnPagesEvents seeds more events than one page holds and
// asserts the answer is the highest final turn, with every chunk joined.
func TestNewestFinalTurnPagesEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := store.NewMemory(store.Options{Now: time.Now})
	id, err := agent.NewID()
	if err != nil {
		t.Fatal(err)
	}
	sess := agent.Session{
		ID: id, Kind: agent.KindAssistant, Principal: "u", Cluster: "core",
		Trigger: agent.TriggerManual, Provider: "p", Model: "m",
		KeySource: agent.KeySourceChart, DataSharing: agent.DataLogs,
		State: agent.StateCompleted,
	}
	var events []agent.EventInput
	for i := 0; i < 1200; i++ {
		ev, err := agent.NewEvent(agent.EventAssistant, agent.AssistantPayload{Turn: 1, Text: "old"})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	for _, p := range []agent.AssistantPayload{{Turn: 2, Text: "new "}, {Turn: 2, Text: "answer", Final: true}} {
		ev, err := agent.NewEvent(agent.EventAssistant, p)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	if _, _, err := mem.CreateSession(ctx, sess, events); err != nil {
		t.Fatal(err)
	}
	got, err := newestFinalTurn(ctx, mem, id)
	if err != nil {
		t.Fatalf("newestFinalTurn: %v", err)
	}
	if got != "new answer" {
		t.Fatalf("answer = %q, want %q", got, "new answer")
	}
}

// createNoteRequest builds a POST /runs/{run}/notes request for claims.
func createNoteRequest(t *testing.T, body any) *http.Request {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/r1/notes", strings.NewReader(string(data)))
	req.SetPathValue("run", "r1")
	claims := &auth.Claims{Subject: "alice", PreferredUsername: "alice", IssuedAt: time.Now()}
	return req.WithContext(auth.ContextWithClaims(context.Background(), claims))
}

// TestCreateRunNoteRefusesMalformedBodies asserts a body that sets both or
// neither of body and sessionId is a plain 400, before any lookup.
func TestCreateRunNoteRefusesMalformedBodies(t *testing.T) {
	t.Parallel()
	srv := &Server{deps: &Dependencies{RecordStore: newFakeRecordReader(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	body := "x"
	session := "0190a1f0-0000-7000-8000-000000000001"
	cases := map[string]any{
		"neither": map[string]any{},
		"both":    map[string]any{"body": body, "sessionId": session},
	}
	for name, payload := range cases {
		rec := httptest.NewRecorder()
		srv.handleCreateRunNote(rec, createNoteRequest(t, payload))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

// fakeRunNotePoster records each post and answers resp, or err.
type fakeRunNotePoster struct {
	reqs []recordstore.RunNotePostRequest
	resp recordstore.RunNotePostResponse
	err  error
}

func (f *fakeRunNotePoster) PostRunNote(_ context.Context,
	req recordstore.RunNotePostRequest) (recordstore.RunNotePostResponse, error) {
	f.reqs = append(f.reqs, req)
	return f.resp, f.err
}

// TestRunNoteJSONCarriesTheDismissal asserts the API shape carries the author,
// and carries the dismissal only when the note holds a dismiss record.
func TestRunNoteJSONCarriesTheDismissal(t *testing.T) {
	t.Parallel()
	author := "Alice Example"
	by := "bob"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	plain := toRunNoteJSON(recordstore.RunNote{ID: uuid.Must(uuid.NewV7()), Author: &author})
	if plain.Dismissal != nil || plain.Author == nil || *plain.Author != author {
		t.Fatalf("plain note = %+v, want the author and no dismissal", plain)
	}
	dismissed := toRunNoteJSON(recordstore.RunNote{ID: uuid.Must(uuid.NewV7()), DismissedBy: &by, DismissedAt: &at})
	if dismissed.Dismissal == nil || dismissed.Dismissal.Actor != "bob" || !dismissed.Dismissal.At.Equal(at) {
		t.Fatalf("dismissed note = %+v, want the dismissal of bob", dismissed)
	}
}

// TestCreateRunNoteSendsTheActor asserts a human note reaches the recorder
// with the caller's readable name as the actor.
func TestCreateRunNoteSendsTheActor(t *testing.T) {
	t.Parallel()
	reader := newFakeRecordReader()
	failure := "FAILURE"
	reader.runs["r1"] = recordstore.Run{
		RunID: "r1", Cluster: "core", Namespace: "test-ns", Cell: "ci", Tenant: "test-ns/ci",
		JobPath: "svc/main", Status: "COMPLETED", Result: &failure,
	}
	srv := writeTestServerWithVerbs(reader, nil, []string{"read", "write"})
	poster := &fakeRunNotePoster{resp: recordstore.RunNotePostResponse{Created: true,
		Note: &recordstore.RunNote{ID: uuid.Must(uuid.NewV7())}}}
	srv.deps.RunNotePoster = poster

	req := doWriteRequest("/runs/r1/notes", map[string]string{"run": "r1"}, testClaims(), map[string]any{"body": "looks flaky"})
	rec := httptest.NewRecorder()
	srv.handleCreateRunNote(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s, want 201", rec.Code, rec.Body.String())
	}
	if len(poster.reqs) != 1 || poster.reqs[0].Actor != ActorFrom(testClaims()) || poster.reqs[0].Principal != "u" {
		t.Fatalf("requests = %+v, want one post with the caller as the actor", poster.reqs)
	}
}
