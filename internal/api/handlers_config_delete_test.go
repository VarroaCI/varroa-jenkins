package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// missingConfigBrood answers not_found for every config delete, as an operator
// does for a name that does not exist.
type missingConfigBrood struct{ ConfigBrood }

func (missingConfigBrood) DeleteComposedBundle(_ context.Context, _, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "bundle not found"}
}

func (missingConfigBrood) DeleteCatalogSource(_ context.Context, _, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "catalogsource not found"}
}

func (missingConfigBrood) DeleteJenkinsRole(_ context.Context, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "jenkinsrole not found"}
}

func (missingConfigBrood) DeleteJenkinsRoleBinding(_ context.Context, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "jenkinsrolebinding not found"}
}

func (missingConfigBrood) DeleteVersionProfile(_ context.Context, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "jenkinsversionprofile not found"}
}

// missingBrood answers not_found for a controller delete.
type missingBrood struct{ Brood }

func (missingBrood) LocalCluster() string { return "core" }

func (missingBrood) Delete(_ context.Context, _, _, _ string) error {
	return &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
}

// TestConfigDeleteRoutesNotFound_404NoActivity pins that a config delete of a
// missing name answers 404 with the operator text and publishes no event.
func TestConfigDeleteRoutesNotFound_404NoActivity(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		call    func(*Server, http.ResponseWriter, *http.Request)
		wantErr string
	}{
		{"composedbundle", "/clusters/core/composedbundles/team-a/nope",
			func(s *Server, w http.ResponseWriter, r *http.Request) {
				s.dispatchComposedBundles(w, r, "core", []string{"team-a", "nope"})
			}, "bundle not found"},
		{"catalogsource", "/clusters/core/catalogsources/team-a/nope",
			func(s *Server, w http.ResponseWriter, r *http.Request) {
				s.dispatchCatalogSources(w, r, "core", []string{"team-a", "nope"})
			}, "catalogsource not found"},
		{"jenkinsrole", "/clusters/core/jenkinsroles/nope",
			func(s *Server, w http.ResponseWriter, r *http.Request) {
				s.dispatchJenkinsRoles(w, r, "core", []string{"nope"})
			}, "jenkinsrole not found"},
		{"jenkinsrolebinding", "/clusters/core/jenkinsrolebindings/nope",
			func(s *Server, w http.ResponseWriter, r *http.Request) {
				s.dispatchJenkinsRoleBindings(w, r, "core", []string{"nope"})
			}, "jenkinsrolebinding not found"},
		{"versionprofile", "/clusters/core/version-profiles/nope",
			func(s *Server, w http.ResponseWriter, r *http.Request) {
				s.dispatchVersionProfiles(w, r, "core", []string{"nope"})
			}, "jenkinsversionprofile not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingActivitySink{}
			srv := NewServer(&Dependencies{
				Authorizer:        adminAuthorizer(),
				ConfigBrood:       missingConfigBrood{},
				ActivityPublisher: sink,
				Logger:            slog.Default(),
				OperatorNamespace: "varroa-system",
			})
			w := httptest.NewRecorder()
			tc.call(srv, w, withClaims(httptest.NewRequest(http.MethodDelete, tc.path, nil)))
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body %s", w.Code, w.Body.String())
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", w.Body.String(), err)
			}
			if body.Error != tc.wantErr {
				t.Errorf("error = %q, want %q", body.Error, tc.wantErr)
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// TestDeleteControllerNotFound_404NoActivity pins that a controller delete of a
// missing name answers 404 and publishes no event.
func TestDeleteControllerNotFound_404NoActivity(t *testing.T) {
	sink := &recordingActivitySink{}
	srv := NewServer(&Dependencies{
		Authorizer:        adminAuthorizer(),
		Brood:             missingBrood{},
		ActivityPublisher: sink,
		Logger:            slog.Default(),
		OperatorNamespace: "varroa-system",
	})
	w := httptest.NewRecorder()
	srv.handleDeleteController(w, withClaims(httptest.NewRequest(http.MethodDelete, "/controllers/ns/nope", nil)), "core", "ns", "nope")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", w.Code, w.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	if body.Error != "controller not found" {
		t.Errorf("error = %q, want %q", body.Error, "controller not found")
	}
	if len(sink.events) != 0 {
		t.Errorf("events = %+v, want none", sink.events)
	}
}
