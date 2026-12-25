package api

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/varroaci/varroa-jenkins/api/openapi"
)

// featurePathPrefixes lists the path families of each opt-in feature, by the
// value of x-varroa-feature.
var featurePathPrefixes = map[string][]string{
	"agentTasks": {
		"/api/v1/pipelines/{tenant}/tasks",
		"/api/v1/task-runs/",
		"/api/v1/agents/tasks",
	},
	"secretsEngine": {
		"/api/v1/identity/",
		"/api/v1/pipelines/{tenant}/secrets",
	},
}

// featureOf returns the feature that owns a path, or an empty text.
func featureOf(path string) string {
	for feature, prefixes := range featurePathPrefixes {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(path, p) }) {
			return feature
		}
	}
	return ""
}

// featureMarkProblems returns one line for each path of an opt-in feature that
// does not have the mark of its feature, or that does not state its 404 answer.
func featureMarkProblems(doc *openapi3.T) []string {
	var out []string
	for path, item := range doc.Paths.Map() {
		feature := featureOf(path)
		if feature == "" {
			continue
		}
		if item.Extensions["x-varroa-feature"] != feature {
			out = append(out, fmt.Sprintf("%s: x-varroa-feature is %v, want %s", path, item.Extensions["x-varroa-feature"], feature))
		}
		stated := false
		for _, op := range item.Operations() {
			stated = stated || strings.Contains(op.Description, "404")
		}
		if !stated {
			out = append(out, path+": no operation description states the 404 answer with the feature off")
		}
	}
	slices.Sort(out)
	return out
}

// TestAgentTaskPathsCarryFeatureMark checks the paths of each opt-in feature in the
// bundled contract.
func TestAgentTaskPathsCarryFeatureMark(t *testing.T) {
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}
	for _, p := range featureMarkProblems(doc) {
		t.Error(p)
	}
}

// TestFeatureMarkProblems proves that the check names a path with no mark and
// a path with no 404 statement, and that it leaves other paths alone.
func TestFeatureMarkProblems(t *testing.T) {
	const spec = `{
	  "openapi": "3.0.3", "info": {"title": "t", "version": "1"},
	  "paths": {
	    "/api/v1/pipelines/{tenant}/tasks": {"x-varroa-feature": "agentTasks",
	      "get": {"description": "Answers 404 when the feature is off.", "responses": {}}},
	    "/api/v1/task-runs/{run}/exit": {
	      "post": {"description": "Answers 404 when the feature is off.", "responses": {}}},
	    "/api/v1/agents/tasks": {"x-varroa-feature": "agentTasks",
	      "get": {"description": "Lists the tasks.", "responses": {}}},
	    "/api/v1/identity/jwks.json": {"x-varroa-feature": "agentTasks",
	      "get": {"description": "Answers 404 when the feature is off.", "responses": {}}},
	    "/api/v1/identity-settings": {"get": {"responses": {}}},
	    "/api/v1/agents": {"get": {"responses": {}}}
	  }
	}`
	doc, err := openapi3.NewLoader().LoadFromData([]byte(spec))
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}
	got := featureMarkProblems(doc)
	if len(got) != 3 || !strings.HasPrefix(got[0], "/api/v1/agents/tasks: no operation") ||
		!strings.HasPrefix(got[1], "/api/v1/identity/jwks.json: x-varroa-feature is agentTasks") ||
		!strings.HasPrefix(got[2], "/api/v1/task-runs/{run}/exit: x-varroa-feature") {
		t.Errorf("problems = %q, want the path with no 404 statement, the path with another mark, and the path with no mark", got)
	}
}
