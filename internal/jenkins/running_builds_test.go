package jenkins

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestGetRunningBuilds verifies both counts, and that an answer with no count
// is an error. A caller releases the pod on a zero.
func TestGetRunningBuilds(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   RunningBuilds
		wantOK bool
	}{
		"both counts":    {http.StatusOK, `{"running_builds":3,"restart_blocking_builds":1}`, RunningBuilds{3, 1}, true},
		"no build":       {http.StatusOK, `{"running_builds":0,"restart_blocking_builds":0}`, RunningBuilds{}, true},
		"a missing part": {http.StatusOK, `{"running_builds":3}`, RunningBuilds{}, false},
		"another shape":  {http.StatusOK, `{}`, RunningBuilds{}, false},
		"no JSON":        {http.StatusOK, `<html></html>`, RunningBuilds{}, false},
		"a refusal":      {http.StatusForbidden, `Forbidden`, RunningBuilds{}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/varroa-activity/running-builds" {
					t.Errorf("request = %s %s, want GET /varroa-activity/running-builds", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			got, err := NewClient(srv.URL, "varroa-mite", "token").GetRunningBuilds(context.Background())
			if got != tc.want || (err == nil) != tc.wantOK {
				t.Fatalf("GetRunningBuilds = %+v, %v, want %+v and ok=%v", got, err, tc.want, tc.wantOK)
			}
		})
	}
}
