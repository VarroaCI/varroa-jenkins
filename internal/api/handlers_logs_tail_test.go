package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// tailTestServer returns a server whose user may read team-a, with one
// controller ctrl1 in team-a and a recording log client.
func tailTestServer(t *testing.T) (*Server, *podNameRecordingClient) {
	t.Helper()
	role, binding := namespaceScopedRoleBinding()
	r := testResolver([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	cr := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "ctrl1", Namespace: "team-a", UID: "abcdef12-0000-0000-0000-000000000000"}}
	rc := &podNameRecordingClient{cr: cr}
	st := crdstore.NewFake()
	crdstore.MustSeed(st, cr)
	srv := NewServer(&Dependencies{
		Authorizer: NewAuthorizer(r, false),
		Brood:      newStoreBrood(nil),
		Client:     rc,
		Store:      st,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return srv, rc
}

func TestControllerLogsTailParameter(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantCode int
		wantTail int64
		wantErr  string
	}{
		{name: "no tail keeps the one-shot default", query: "", wantCode: http.StatusOK, wantTail: 500},
		{name: "a valid tail replaces the default", query: "?tail=25", wantCode: http.StatusOK, wantTail: 25},
		{name: "the upper bound is allowed", query: "?tail=500", wantCode: http.StatusOK, wantTail: 500},
		{name: "zero is refused", query: "?tail=0", wantCode: http.StatusBadRequest, wantErr: "tail must be an integer from 1 to 500"},
		{name: "above the bound is refused", query: "?tail=501", wantCode: http.StatusBadRequest, wantErr: "tail must be an integer from 1 to 500"},
		{name: "a non-number is refused", query: "?tail=x", wantCode: http.StatusBadRequest, wantErr: "tail must be an integer from 1 to 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rc := tailTestServer(t)
			req := httptest.NewRequest(http.MethodGet, "/clusters/core/controllers/team-a/ctrl1/logs"+tc.query, nil).
				WithContext(authContext(userAClaims()))
			w := httptest.NewRecorder()
			srv.handleControllerLogs(w, req, "core", "team-a", "ctrl1")

			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantCode, w.Body.String())
			}
			if tc.wantErr != "" {
				var body map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode error body: %v", err)
				}
				if body["error"] != tc.wantErr {
					t.Errorf("error = %q, want %q", body["error"], tc.wantErr)
				}
				if len(rc.gotOpts) != 0 {
					t.Errorf("StreamPodLogs called %d times on a refused request, want 0", len(rc.gotOpts))
				}
				return
			}
			if len(rc.gotOpts) == 0 {
				t.Fatal("StreamPodLogs was never called")
			}
			for _, opts := range rc.gotOpts {
				if opts.TailLines == nil || *opts.TailLines != tc.wantTail {
					t.Errorf("TailLines = %v, want %d", opts.TailLines, tc.wantTail)
				}
			}
		})
	}
}

func TestControllerLogsPreviousReadsTheJenkinsPreviousInstance(t *testing.T) {
	srv, rc := tailTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/controllers/team-a/ctrl1/logs?previous=true&tail=25", nil).
		WithContext(authContext(userAClaims()))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "core", "team-a", "ctrl1")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if len(rc.gotOpts) != 1 {
		t.Fatalf("StreamPodLogs calls = %d, want 1 (the jenkins container only)", len(rc.gotOpts))
	}
	opts := rc.gotOpts[0]
	if !opts.Previous || opts.Container != "jenkins" {
		t.Errorf("options previous/container = %v/%q, want true/jenkins", opts.Previous, opts.Container)
	}
	if opts.TailLines == nil || *opts.TailLines != 25 {
		t.Errorf("TailLines = %v, want 25", opts.TailLines)
	}
	if !strings.Contains(w.Body.String(), `"items"`) {
		t.Errorf("body %s is not an items envelope", w.Body.String())
	}
}

func TestControllerLogsPreviousWithFollowIsRefused(t *testing.T) {
	srv, rc := tailTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/controllers/team-a/ctrl1/logs?previous=true&follow=true", nil).
		WithContext(authContext(userAClaims()))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "core", "team-a", "ctrl1")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if len(rc.gotOpts) != 0 {
		t.Errorf("StreamPodLogs called %d times on a refused request, want 0", len(rc.gotOpts))
	}
}

func TestControllerLogsPreviousWithoutAPreviousInstanceIsEmpty(t *testing.T) {
	srv, rc := tailTestServer(t)
	rc.streamErr = errors.New(`previous terminated container "jenkins" in pod "ctrl1-abc-0" not found`)
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/controllers/team-a/ctrl1/logs?previous=true", nil).
		WithContext(authContext(userAClaims()))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "core", "team-a", "ctrl1")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Items == nil || len(body.Items) != 0 {
		t.Errorf("items = %v, want an empty list", body.Items)
	}
}

func TestLogCursorReadOptionsUsesTheFirstTail(t *testing.T) {
	var cur logCursor
	opts := cur.readOptions("jenkins", 500)
	if opts.TailLines == nil || *opts.TailLines != 500 {
		t.Fatalf("first read TailLines = %v, want 500", opts.TailLines)
	}
	if opts.SinceTime != nil {
		t.Errorf("first read SinceTime = %v, want nil", opts.SinceTime)
	}
}

func TestControllerDetailCarriesConditions(t *testing.T) {
	srv := NewServer(&Dependencies{Store: crdstore.NewFake(), Brood: newStoreBrood(nil), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	at := time.Date(2026, 12, 4, 5, 36, 24, 0, time.FixedZone("CET", 3600))
	cr := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl1", Namespace: "team-a"},
		Status: v1alpha1.ControllerStatus{
			Phase: v1alpha1.ControllerPhaseProvisioning,
			Conditions: []v1alpha1.ControllerCondition{
				{Type: v1alpha1.ConditionJenkinsBootFailed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonJenkinsBootFailed, Message: "cause\nstate", LastTransitionTime: metav1.NewTime(at)},
				{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse},
			},
		},
	}

	resp := srv.controllerDetail(context.Background(), cr, "core")

	if len(resp.Conditions) != 2 {
		t.Fatalf("Conditions = %d, want 2", len(resp.Conditions))
	}
	first := resp.Conditions[0]
	if first.Type != string(v1alpha1.ConditionJenkinsBootFailed) || first.Status != "True" {
		t.Errorf("first condition = %+v", first)
	}
	if first.LastTransitionTime != "2026-12-04T04:36:24Z" {
		t.Errorf("LastTransitionTime = %q, want RFC 3339 UTC", first.LastTransitionTime)
	}
	if first.Message != "cause\nstate" || first.Reason != v1alpha1.ReasonJenkinsBootFailed {
		t.Errorf("reason/message not carried: %+v", first)
	}

	raw, err := json.Marshal(resp.Conditions[1])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "lastTransitionTime") {
		t.Errorf("zero time was not omitted: %s", raw)
	}
}
