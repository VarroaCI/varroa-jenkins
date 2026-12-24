package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
)

func TestReview_ReadsOneReview(t *testing.T) {
	const comments = `[{"path":"a.go","line":3,"position":3,"body":"why"},{"path":"b.go","line":null,"original_line":9,"position":0,"original_position":9,"body":"old"}]`
	clients := pullClients(t, map[string]http.HandlerFunc{
		"GET /repos/o/r/pulls/7/reviews/11":          jsonReply(`{"id":11,"body":"text","html_url":"u","user":{"login":"bob"}}`),
		"GET /repos/o/r/pulls/7/reviews/11/comments": jsonReply(comments),
		"GET /repos/o/r/pulls/7/reviews": jsonReply(`[{"id":9,"state":"REQUEST_CHANGES","body":"older","user":{"login":"bob"}},
			{"id":11,"state":"REQUEST_CHANGES","body":"text","html_url":"u","user":{"login":"Bob"}},
			{"id":12,"state":"COMMENT","body":"no","user":{"login":"bob"}},{"id":13,"state":"REQUEST_CHANGES","body":"no","user":{"login":"ann"}}]`),
	})
	for kind, id := range map[Kind]int64{KindGitHub: 11, KindGitea: 0} {
		got, err := clients[kind].(ReviewReader).Review(context.Background(), testRepo, 7, id, "bob", 51)
		want := []ReviewComment{{Path: "a.go", Line: 3, Body: "why"}, {Path: "b.go", Line: 9, Body: "old"}}
		if err != nil || got.Body != "text" || got.URL != "u" || !reflect.DeepEqual(got.Comments, want) {
			t.Errorf("%s = %+v, %v", kind, got, err)
		}
	}
	if _, err := clients[KindGitea].(ReviewReader).Review(context.Background(), testRepo, 7, 0, "eve", 51); !errors.Is(err, ErrNotFound) {
		t.Errorf("no review of the person = %v", err)
	}
}

// TestReview_ReadsMorePages counts the requests that Review makes over the pages of the
// list of reviews. The list holds the review of the person on its first page or on a later one.
func TestReview_ReadsMorePages(t *testing.T) {
	for _, c := range []struct {
		name     string
		reviews  int
		personAt int // 1-based index of the review of the person in the list
		requests int64
	}{
		{"60 reviews, the person on page 2", 60, 55, 3},
		{"250 reviews, read 4 pages", 250, 1, 5},
	} {
		var calls atomic.Int64
		routes := map[string]http.HandlerFunc{
			"GET /repos/o/r/pulls/7/reviews": func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				page, err := strconv.Atoi(r.URL.Query().Get("page"))
				if err != nil {
					t.Errorf("page = %q", r.URL.Query().Get("page"))
				}
				rows := []map[string]any{}
				for i := (page - 1) * reviewPageSize; i < page*reviewPageSize && i < c.reviews; i++ {
					row := map[string]any{"id": i + 1, "state": "REQUEST_CHANGES", "body": "x", "user": map[string]any{"login": "ann"}}
					if i+1 == c.personAt {
						row["user"] = map[string]any{"login": "bob"}
						row["body"] = "text"
					}
					rows = append(rows, row)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rows)
			},
			"GET /repos/o/r/pulls/7/reviews/" + fmt.Sprint(c.personAt) + "/comments": func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = w.Write([]byte(`[]`))
			},
		}
		t.Run(c.name, func(t *testing.T) {
			clients := pullClients(t, routes)
			got, err := clients[KindGitea].(ReviewReader).Review(context.Background(), testRepo, 7, 0, "bob", 51)
			if err != nil || got.Body != "text" {
				t.Errorf("review = %+v, %v", got, err)
			}
			if n := calls.Load(); n != c.requests {
				t.Errorf("%d requests, want %d", n, c.requests)
			}
		})
	}
}
