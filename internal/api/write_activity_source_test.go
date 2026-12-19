package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

func (b echoObjectConfigBrood) CreateComposedBundle(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

func (b echoObjectConfigBrood) UpdateComposedBundle(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

func (b echoObjectConfigBrood) DeleteComposedBundle(_ context.Context, _, _, _ string) error {
	return b.err
}

func (b echoObjectConfigBrood) CreateCatalogSource(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

func (b echoObjectConfigBrood) UpdateCatalogSource(_ context.Context, _, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

func (b echoObjectConfigBrood) DeleteCatalogSource(_ context.Context, _, _, _ string) error {
	return b.err
}

// configRouteEvents drives one composed bundle or catalog source route on
// the given cluster through echoObjectConfigBrood and returns the published events.
func configRouteEvents(t *testing.T, cluster string, dispatch func(*Server, http.ResponseWriter, *http.Request, string, []string), method string, segments []string, body string, want int) []activity.Event {
	t.Helper()
	srv, sink := publishTestServer(t)
	srv.deps.ConfigBrood = echoObjectConfigBrood{}
	w := httptest.NewRecorder()
	dispatch(srv, w, withClaims(httptest.NewRequest(method, "/clusters/"+cluster+"/config", strings.NewReader(body))), cluster, segments)
	if w.Code != want {
		t.Fatalf("status = %d, want %d: %s", w.Code, want, w.Body.String())
	}
	return sink.events
}

func composedBundles(s *Server, w http.ResponseWriter, r *http.Request, cluster string, segments []string) {
	s.dispatchComposedBundles(w, r, cluster, segments)
}

func catalogSources(s *Server, w http.ResponseWriter, r *http.Request, cluster string, segments []string) {
	s.dispatchCatalogSources(w, r, cluster, segments)
}

// TestRESTWriteRoutes_PublishUserSource pins that each user write route below
// publishes its event through notifyWriteActivity: source user, the caller
// as actor, and severity info. It covers the composed bundle and catalog
// source create, update, and delete routes, the cell pool scale, the
// assistant config update, the assistant key set and clear, and the update
// center plugin upload.
func TestRESTWriteRoutes_PublishUserSource(t *testing.T) {
	cases := []struct {
		name        string
		wantType    string
		wantCluster string
		wantActor   string
		run         func(t *testing.T) []activity.Event
	}{
		{"composed bundle create", "composedbundle.created", "member-b", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "member-b", composedBundles, http.MethodPost, []string{"ns-a"}, `{"metadata":{"name":"cb1"}}`, http.StatusCreated)
		}},
		{"composed bundle update", "composedbundle.updated", "core", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "core", composedBundles, http.MethodPut, []string{"ns-a", "cb1"}, `{"metadata":{"resourceVersion":"3"}}`, http.StatusOK)
		}},
		{"composed bundle delete", "composedbundle.deleted", "core", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "core", composedBundles, http.MethodDelete, []string{"ns-a", "cb1"}, "", http.StatusNoContent)
		}},
		{"catalog source create", "catalogsource.created", "core", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "core", catalogSources, http.MethodPost, []string{"ns-a"}, `{"metadata":{"name":"cs1"},"spec":{"repoURL":"https://example.test/r"}}`, http.StatusCreated)
		}},
		{"catalog source update", "catalogsource.updated", "core", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "core", catalogSources, http.MethodPut, []string{"ns-a", "cs1"}, `{"metadata":{"resourceVersion":"3"},"spec":{"repoURL":"https://example.test/r"}}`, http.StatusOK)
		}},
		{"catalog source delete", "catalogsource.deleted", "core", "admin@example.com", func(t *testing.T) []activity.Event {
			return configRouteEvents(t, "core", catalogSources, http.MethodDelete, []string{"ns-a", "cs1"}, "", http.StatusNoContent)
		}},
		{"cell pool scale", "cellpool.updated", "member-c", "test-operator", func(t *testing.T) []activity.Event {
			srv, _, _, sink, ctx := broodCellPoolServer(t)
			w := httptest.NewRecorder()
			srv.HandleCellPoolDispatch(w, httptest.NewRequest(http.MethodPatch, "/cellpools/p?cluster=member-c",
				bytes.NewReader([]byte(`{"spec":{"warm":2}}`))).WithContext(ctx))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			return sink.events
		}},
		{"assistant config update", "assistantconfig.updated", "core", "admin", func(t *testing.T) []activity.Event {
			f, _, sink := assistantConfigFixture(t)
			if rec := f.do(t, f.admin, http.MethodPut, "/assistant/config", v1alpha1.AssistantConfig{}); rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			return sink.events
		}},
		{"assistant key set", "assistant.key.set", "core", "admin", func(t *testing.T) []activity.Event {
			f, _, sink := assistantKeyFixture(t)
			if rec := f.do(t, f.admin, http.MethodPut, keyPath("smoke"), map[string]string{"apiKey": "sk-source-probe"}); rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			return sink.events
		}},
		{"assistant key clear", "assistant.key.cleared", "core", "admin", func(t *testing.T) []activity.Event {
			f, _, sink := assistantKeyFixture(t)
			if rec := f.do(t, f.admin, http.MethodDelete, keyPath("smoke"), nil); rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			return sink.events
		}},
		{"update center upload", "updatecenter.plugin.uploaded", "", "test-user", func(t *testing.T) []activity.Event {
			sink := &recordingActivitySink{}
			deps := uploadDeps(t, true, true, nil, &fakeUploader{resp: okUploadResponse()})
			deps.ActivityPublisher = sink
			ct, body := multipartUpload(t, 16)
			if w := doUpload(t, deps, ct, body, ""); w.Code != http.StatusCreated {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			return sink.events
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := tc.run(t)
			if len(events) != 1 {
				t.Fatalf("events = %d, want 1: %+v", len(events), events)
			}
			e := events[0]
			if e.Type != tc.wantType {
				t.Errorf("Type = %q, want %q", e.Type, tc.wantType)
			}
			if e.Cluster != tc.wantCluster {
				t.Errorf("Cluster = %q, want %q", e.Cluster, tc.wantCluster)
			}
			if e.Source != "user" || e.Actor != tc.wantActor || e.Severity != "info" {
				t.Errorf("Source/Actor/Severity = %q/%q/%q, want user/%q/info", e.Source, e.Actor, e.Severity, tc.wantActor)
			}
		})
	}
}

// generatedNameConfigBrood returns a composed bundle and a catalog source whose
// names the request did not carry, as a create with generateName does.
type generatedNameConfigBrood struct {
	echoObjectConfigBrood
}

func (generatedNameConfigBrood) CreateComposedBundle(_ context.Context, _, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"metadata":{"name":"generated-cb"}}`), nil
}

func (generatedNameConfigBrood) CreateCatalogSource(_ context.Context, _, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"metadata":{"name":"generated-cs"}}`), nil
}

// TestRESTConfigCreates_NameReturnedObject pins that the composed bundle and
// catalog source create events name the object the brood returned when the
// request holds no name.
func TestRESTConfigCreates_NameReturnedObject(t *testing.T) {
	srv, sink := publishTestServer(t)
	srv.deps.ConfigBrood = generatedNameConfigBrood{}

	w := httptest.NewRecorder()
	composedBundles(srv, w, withClaims(httptest.NewRequest(http.MethodPost, "/clusters/core/config", strings.NewReader(`{}`))), "core", []string{"ns-a"})
	if w.Code != http.StatusCreated {
		t.Fatalf("composed bundle create: status %d: %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	catalogSources(srv, w, withClaims(httptest.NewRequest(http.MethodPost, "/clusters/core/config",
		strings.NewReader(`{"spec":{"repoURL":"https://example.test/r"}}`))), "core", []string{"ns-a"})
	if w.Code != http.StatusCreated {
		t.Fatalf("catalog source create: status %d: %s", w.Code, w.Body.String())
	}

	want := []string{"ComposedBundle generated-cb created in ns-a", "CatalogSource generated-cs created in ns-a"}
	if len(sink.events) != len(want) {
		t.Fatalf("events = %d, want %d: %+v", len(sink.events), len(want), sink.events)
	}
	for i, w := range want {
		if got := sink.events[i].Message; got != w {
			t.Errorf("event %d Message = %q, want %q", i, got, w)
		}
	}
}
