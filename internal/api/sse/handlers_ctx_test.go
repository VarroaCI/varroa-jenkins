package sse

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// filledSource answers one channel that holds records frame-0 to frame-7.
type filledSource struct{ ch chan Record }

func newFilledSource() *filledSource {
	ch := make(chan Record, 8)
	for i := range 8 {
		ch <- Record{Event: "build", Data: map[string]string{"marker": "frame-" + string(rune('0'+i))}}
	}
	return &filledSource{ch: ch}
}

func (s *filledSource) Subscribe(string) <-chan Record    { return s.ch }
func (s *filledSource) SubscribeAll() <-chan Record       { return s.ch }
func (s *filledSource) Unsubscribe(string, <-chan Record) {}
func (s *filledSource) handler(h func(EventSource) http.HandlerFunc) http.HandlerFunc {
	return h(s)
}

// TestStreamHandlers_WriteNoRecordAfterTheContextEnds proves each stream
// handler writes no record that waits in its channel after the request
// context ends. The select of the loop picks a ready case at random, so the
// test runs each handler many times.
func TestStreamHandlers_WriteNoRecordAfterTheContextEnds(t *testing.T) {
	handlers := map[string]func(EventSource) http.HandlerFunc{
		"controller": func(src EventSource) http.HandlerFunc { return HandleControllerStream(src, "core/ns/c") },
		"brood":      HandleBroodStream,
		"mite":       func(src EventSource) http.HandlerFunc { return HandleMiteStream(src, "core", "ns", "c") },
	}
	for name, h := range handlers {
		t.Run(name, func(t *testing.T) {
			for range 32 {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				rec := httptest.NewRecorder()
				newFilledSource().handler(h)(rec, httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx))
				if body := rec.Body.String(); strings.Contains(body, "frame-") {
					t.Fatalf("the handler wrote a record after the context ended: %q", body)
				}
			}
		})
	}
}
