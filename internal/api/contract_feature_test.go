package api

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/varroaci/varroa-jenkins/api/openapi"
)

// agentTaskPathPrefixes lists the path families of the agent tasks feature.
var agentTaskPathPrefixes = []string{
	"/api/v1/pipelines/{tenant}/tasks",
	"/api/v1/task-runs/",
	"/api/v1/agents/tasks",
}

// featureMarkProblems returns one line for each agent task path that has no
// feature mark, or that does not state its 404 answer.
func featureMarkProblems(doc *openapi3.T) []string {
	var out []string
	for path, item := range doc.Paths.Map() {
		if !slices.ContainsFunc(agentTaskPathPrefixes, func(p string) bool { return strings.HasPrefix(path, p) }) {
			continue
		}
		if item.Extensions["x-varroa-feature"] != "agentTasks" {
			out = append(out, fmt.Sprintf("%s: x-varroa-feature is %v, want agentTasks", path, item.Extensions["x-varroa-feature"]))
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

// TestAgentTaskPathsCarryFeatureMark checks the bundled contract.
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
	    "/api/v1/agents": {"get": {"responses": {}}}
	  }
	}`
	doc, err := openapi3.NewLoader().LoadFromData([]byte(spec))
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}
	got := featureMarkProblems(doc)
	if len(got) != 2 || !strings.HasPrefix(got[0], "/api/v1/agents/tasks: no operation") ||
		!strings.HasPrefix(got[1], "/api/v1/task-runs/{run}/exit: x-varroa-feature") {
		t.Errorf("problems = %q, want the path with no 404 statement and the path with no mark", got)
	}
}
