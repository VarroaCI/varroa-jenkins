package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const (
	// muxNotFound is the body of the router for a path that no route matches. A
	// handler that finds no object writes JSON.
	muxNotFound = "404 page not found\n"
	// probeMethod is a method that no route takes. A path with a route answers
	// 405 and names the methods of its routes in Allow, and no handler runs.
	probeMethod = "PROPFIND"
)

var pathParameter = regexp.MustCompile(`\{[^}]*\}`)

// featureOffProblems compares the contract with a router that has each opt-in
// feature off and with one that has each on. It returns one line for each
// operation of a marked path that the first router knows or that the second one
// does not know, and for each path that only the second one knows and that has
// no mark. It also returns the number of the marked operations.
func featureOffProblems(doc *openapi3.T, off, on http.Handler) (problems []string, marked int) {
	call := func(h http.Handler, method, path string) (rec *httptest.ResponseRecorder) {
		rec = httptest.NewRecorder()
		// A route with no method runs its handler, which can need a dependency
		// that this test does not set. The route exists in that case.
		defer func() {
			if recover() != nil {
				rec = httptest.NewRecorder()
				rec.WriteHeader(http.StatusInternalServerError)
			}
		}()
		req := httptest.NewRequest(method, pathParameter.ReplaceAllString(path, "x"), nil)
		h.ServeHTTP(rec, req.WithContext(contextWithClaims(req.Context(), &auth.Claims{Subject: "admin"})))
		return rec
	}
	unknown := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusNotFound && rec.Body.String() == muxNotFound
	}
	for path, item := range doc.Paths.Map() {
		offProbe, onProbe := call(off, probeMethod, path), call(on, probeMethod, path)
		if item.Extensions["x-varroa-feature"] == nil {
			if unknown(offProbe) && !unknown(onProbe) {
				problems = append(problems, path+": the route needs the feature, and the contract path has no x-varroa-feature mark")
			}
			continue
		}
		if !unknown(offProbe) {
			problems = append(problems, fmt.Sprintf("%s: the router knows the path with the feature off (%d)", path, offProbe.Code))
		}
		allow := strings.Split(onProbe.Header().Get("Allow"), ", ")
		for method := range item.Operations() {
			marked++
			if rec := call(off, method, path); !unknown(rec) {
				problems = append(problems, fmt.Sprintf("%s %s: answers %d with the feature off, want 404 of the router", method, path, rec.Code))
			}
			if !slices.Contains(allow, method) {
				problems = append(problems, fmt.Sprintf("%s %s: no route with the feature on", method, path))
			}
		}
	}
	slices.Sort(problems)
	return problems, marked
}

// TestAgentTaskRoutesAbsentWithFeatureOff proves the routes of each opt-in
// feature. It walks the contract, so a path that a
// later change adds is in the proof.
func TestAgentTaskRoutesAbsentWithFeatureOff(t *testing.T) {
	router := func(on bool) http.Handler {
		return NewRouter(&Dependencies{AgentTasks: on, SecretsEngine: on, Authorizer: adminTestAuthorizer(), Logger: slog.New(slog.DiscardHandler)})
	}
	off, on := router(false), router(true)
	load := func() *openapi3.T {
		doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
		if err != nil {
			t.Fatalf("load spec: %v", err)
		}
		return doc
	}
	problems, marked := featureOffProblems(load(), off, on)
	for _, p := range problems {
		t.Error(p)
	}
	if marked == 0 {
		t.Error("the contract holds no marked operation")
	}

	// The check names each kind of fault.
	const task, features = "/api/v1/pipelines/{tenant}/tasks", "/api/v1/features"
	for name, c := range map[string]struct {
		edit    func(*openapi3.T)
		off, on http.Handler
		want    string
	}{
		"a task path loses its mark": {func(d *openapi3.T) { delete(d.Paths.Value(task).Extensions, "x-varroa-feature") }, off, on, task + ": the route needs the feature"},
		"a mark on a permanent path": {func(d *openapi3.T) {
			d.Paths.Value(features).Extensions = map[string]any{"x-varroa-feature": "agentTasks"}
		}, off, on, "GET " + features + ": answers 200"},
		"a router that ignores the feature signal": {func(*openapi3.T) {}, on, on, "GET " + task + ": answers"},
		"a marked path with no route":              {func(*openapi3.T) {}, off, off, "GET " + task + ": no route"},
	} {
		doc := load()
		c.edit(doc)
		got, _ := featureOffProblems(doc, c.off, c.on)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, c.want) }) {
			t.Errorf("%s: problems = %q, want %q", name, got, c.want)
		}
	}
}

// TestTaskDoorIsUnknownWithFeatureOff checks that the door of a task answers as a
// path that never existed, also for a caller with the secrets of the Tenant.
func TestTaskDoorIsUnknownWithFeatureOff(t *testing.T) {
	d := newTaskDoor(t)
	if rec := d.post(triageDoor, "", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("the door with the feature on = %d, want 202", rec.Code)
	}
	d.srv.deps.AgentTasks = false
	answer := func(method, path, secret string) string {
		req := httptest.NewRequest(method, "/hibernation/"+path, strings.NewReader("{}"))
		req.Header.Set("X-Varroa-Token", secret)
		rec := httptest.NewRecorder()
		d.srv.HandleHibernationDispatch(rec, req)
		return fmt.Sprint(rec.Code, rec.Header(), rec.Body)
	}
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		for _, secret := range []string{"secret", "bad"} {
			got, want := answer(method, triageDoor, secret), answer(method, "tok/tenants/payments/unknown/triage", secret)
			if got != want || !strings.HasPrefix(got, "404 ") {
				t.Errorf("%s with the secret %q = %s, want the answer of an unknown path %s", method, secret, got, want)
			}
		}
	}
	if len(d.sent) != 1 {
		t.Errorf("start requests = %d, want only the one with the feature on", len(d.sent))
	}
}
