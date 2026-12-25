package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// recordedDefinitions is one definition of each type, in the form that the
// record store answers. The password carries a default value that no plugin
// sends, so a test proves that the BFF drops it too.
func recordedDefinitions() []recordstore.StoredRunInputParameter {
	return []recordstore.StoredRunInputParameter{
		{Name: "BRANCH", Type: "StringParameterDefinition", DefaultValue: "recorded"},
		{Name: "NOTES", Type: "TextParameterDefinition", DefaultValue: "a\nb"},
		{Name: "DRY_RUN", Type: "BooleanParameterDefinition", DefaultValue: "true"},
		{Name: "REGION", Type: "ChoiceParameterDefinition", Description: "The region.", DefaultValue: "north", Choices: []string{"north", "south"}},
		{Name: "TOKEN", Type: "PasswordParameterDefinition", DefaultValue: "hunter2"},
		{Name: "UPLOAD", Type: "FileParameterDefinition"},
		{Name: "REF", Type: "GitParameterDefinition"},
	}
}

func jobDetailWith(t *testing.T, reader *fakeRecordReader, verbs []string, job string) *httptest.ResponseRecorder {
	t.Helper()
	client := newFakeResourceClient()
	client.controllers = map[string]*v1alpha1.Controller{
		"ctrl-a": {
			ObjectMeta: metav1.ObjectMeta{Name: "ctrl-a", Namespace: "test-ns"},
			Spec:       v1alpha1.ControllerSpec{ComposedBundleRef: &v1alpha1.ComposedBundleRef{Name: "bundle-a"}},
		},
	}
	client.composedBundles = map[string]*v1alpha1.ComposedBundle{
		"bundle-a": {
			ObjectMeta: metav1.ObjectMeta{Name: "bundle-a", Namespace: "test-ns"},
			Status:     v1alpha1.ComposedBundleStatus{ContentRef: "bundle-a-content"},
		},
	}
	client.configMaps = map[string]map[string]string{
		"bundle-a-content": {"items.yaml": parameterizedItemYAML},
	}
	srv := pipelinesTestServer(client, pipelineGrantAuthorizer(verbs, "test-ns/ctrl-a"), reader, nil)
	return doPipelinesRequest(t, srv.handleGetPipelineJob, "/pipelines/ctrl-a/jobs/"+job,
		map[string]string{"tenant": "ctrl-a", "job": job})
}

func decodeJobParameters(t *testing.T, rec *httptest.ResponseRecorder) []pipelineParameterJSON {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var detail pipelineJobDetailJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return detail.Parameters
}

// TestHandleGetPipelineJob_AddsTheRecordedParameters asserts the job detail
// lists the parameters of the item first, and then each recorded one that the
// item does not declare. The item wins on a name that both hold.
func TestHandleGetPipelineJob_AddsTheRecordedParameters(t *testing.T) {
	reader := newFakeRecordReader()
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		"core/test-ns/ctrl-a/app-a": recordedDefinitions(),
	}
	got := decodeJobParameters(t, jobDetailWith(t, reader, []string{"read", "write"}, "app-a"))

	kinds := make([][2]string, 0, len(got))
	byName := map[string]pipelineParameterJSON{}
	for _, p := range got {
		kinds = append(kinds, [2]string{p.Name, p.Kind})
		byName[p.Name] = p
	}
	want := [][2]string{
		{"BRANCH", "string"}, {"ENV", "choice"}, {"SKIP_TESTS", "boolean"},
		{"NOTES", "text"}, {"DRY_RUN", "boolean"}, {"REGION", "choice"},
		{"TOKEN", "password"}, {"UPLOAD", "file"}, {"REF", "string"},
	}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("parameters = %v, want %v", kinds, want)
	}
	if byName["BRANCH"].DefaultValue != "main" {
		t.Errorf("BRANCH default = %q, want the default of the item", byName["BRANCH"].DefaultValue)
	}
	region := byName["REGION"]
	if region.DefaultValue != "north" || region.Description != "The region." ||
		!reflect.DeepEqual(region.Schema["enum"], []any{"north", "south"}) {
		t.Errorf("REGION = %+v, want its default, description, and choices", region)
	}
	if byName["DRY_RUN"].DefaultValue != "true" || byName["NOTES"].UIWidget != "textarea" {
		t.Errorf("DRY_RUN = %+v, NOTES = %+v", byName["DRY_RUN"], byName["NOTES"])
	}
	if p := byName["TOKEN"]; p.DefaultValue != "" || p.UIWidget != "password" {
		t.Errorf("TOKEN = %+v, want no default and the password widget", p)
	}
}

// TestHandleGetPipelineJob_ReaderSeesNoRecordedParameter asserts a caller who
// may not start the job sees the item definitions alone, and that the record
// store is not read for the other ones.
func TestHandleGetPipelineJob_ReaderSeesNoRecordedParameter(t *testing.T) {
	reader := newFakeRecordReader()
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		"core/test-ns/ctrl-a/app-a": recordedDefinitions(),
	}
	got := decodeJobParameters(t, jobDetailWith(t, reader, []string{"read"}, "app-a"))
	if len(got) != 3 || len(reader.parameterFences) != 0 {
		t.Fatalf("parameters = %+v after %d reads, want the three of the item and no read", got, len(reader.parameterFences))
	}
}

// TestHandleGetPipelineJob_BranchJobListsItsRecordedParameters asserts a job
// that no item declares, such as a branch job, lists its recorded parameters.
func TestHandleGetPipelineJob_BranchJobListsItsRecordedParameters(t *testing.T) {
	reader := newFakeRecordReader()
	reader.addRun(recordstore.Run{RunID: "r1", Cluster: "core", Tenant: "test-ns/ctrl-a", JobPath: "app-mb/main", Status: "COMPLETED"})
	reader.jobSummaries = map[string][]recordstore.JobSummary{
		"core/test-ns/ctrl-a": {{JobPath: "app-mb/main", LastRun: &recordstore.Run{RunID: "r1", JobPath: "app-mb/main", Status: "COMPLETED"}}},
	}
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		"core/test-ns/ctrl-a/app-mb/main": {{Name: "REGION", Type: "ChoiceParameterDefinition", Choices: []string{"north"}}},
	}
	got := decodeJobParameters(t, jobDetailWith(t, reader, []string{"read", "write"}, "app-mb/main"))
	if len(got) != 1 || got[0].Name != "REGION" || got[0].Kind != "choice" {
		t.Fatalf("parameters = %+v, want the recorded choice", got)
	}
}

func TestRecordedPipelineParameter_AChoiceWithNoListIsAString(t *testing.T) {
	p := recordedPipelineParameter(recordstore.StoredRunInputParameter{Name: "ENV", Type: "ChoiceParameterDefinition"})
	if p.Kind != "string" || p.Schema["enum"] != nil {
		t.Fatalf("parameter = %+v, want a string with no list", p)
	}
}

// assertStartDefinitions asserts a start command carries the definition of
// the supplied names alone, with no default value and no description.
func assertStartDefinitions(t *testing.T, got []*mitev1.BuildInputParameter) {
	t.Helper()
	want := []*mitev1.BuildInputParameter{
		{Name: "REGION", Type: "ChoiceParameterDefinition", Choices: []string{"north", "south"}},
		{Name: "TOKEN", Type: "PasswordParameterDefinition"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("definitions = %+v, want %+v", got, want)
	}
}

// TestHandleCreateRun_CarriesTheDefinitionsOfTheSuppliedNames asserts the
// command of a start holds what the plugin needs to bind a value that the
// job of a new cell pod does not declare.
func TestHandleCreateRun_CarriesTheDefinitionsOfTheSuppliedNames(t *testing.T) {
	reader := newFakeRecordReader()
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		"core/test-ns/ci/svc/main": recordedDefinitions(),
	}
	mt := &fakeTriggerTransport{}
	srv := writeTestServer(reader, mt)

	rec := postCreateRun(t, srv, createRunRequest{Parameters: map[string]string{"REGION": "south", "TOKEN": "s3cret", "OTHER": "x"}})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	assertStartDefinitions(t, mt.calls()[0].cmd.TriggerBuild.ParameterDefinitions)
}

// TestHandleCreateRun_NoParameterReadsNoDefinition asserts a start with no
// parameter does not depend on the record.
func TestHandleCreateRun_NoParameterReadsNoDefinition(t *testing.T) {
	reader := newFakeRecordReader()
	reader.parameterErr = errors.New("the record store is down")
	mt := &fakeTriggerTransport{}

	rec := postCreateRun(t, writeTestServer(reader, mt), createRunRequest{})
	if rec.Code != http.StatusAccepted || len(mt.calls()) != 1 {
		t.Fatalf("status = %d with %d commands, want 202 with one", rec.Code, len(mt.calls()))
	}
}

// TestHandleCreateRun_FailedDefinitionReadStartsNothing asserts a failed read
// answers a retryable 503. A start without the definitions could lose the
// values without a word.
func TestHandleCreateRun_FailedDefinitionReadStartsNothing(t *testing.T) {
	reader := newFakeRecordReader()
	reader.parameterErr = errors.New("the record store is down")
	mt := &fakeTriggerTransport{}

	rec := postCreateRun(t, writeTestServer(reader, mt), createRunRequest{Parameters: map[string]string{"REGION": "south"}})
	if rec.Code != http.StatusServiceUnavailable || len(mt.calls()) != 0 {
		t.Fatalf("status = %d with %d commands, want 503 with none", rec.Code, len(mt.calls()))
	}
}

func TestHandleRerunRun_CarriesTheDefinitionsOfTheCopiedNames(t *testing.T) {
	reader := newFakeRecordReader()
	reader.runs["r1"] = recordstore.Run{
		RunID: "r1", Cluster: "core", Tenant: "test-ns/ci", JobPath: "svc/main", Status: "COMPLETED",
		Params: json.RawMessage(`{"REGION":"south","TOKEN":"plain"}`),
	}
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		"core/test-ns/ci/svc/main": recordedDefinitions(),
	}
	mt := &fakeTriggerTransport{}
	srv := writeTestServer(reader, mt)

	rec := httptest.NewRecorder()
	srv.handleRerunRun(rec, doWriteRequest("/runs/r1/rerun", map[string]string{"run": "r1"}, testClaims(), nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	assertStartDefinitions(t, mt.calls()[0].cmd.TriggerBuild.ParameterDefinitions)
}

func TestHandleReplayRun_CarriesTheDefinitionsOfTheCopiedNames(t *testing.T) {
	srv, reader, mt := replayFixture(t, []string{"read", "write"})
	run := reader.runs[scriptRunID]
	run.Params = json.RawMessage(`{"REGION":"south","TOKEN":"plain"}`)
	reader.runs[scriptRunID] = run
	reader.parameterDefinitions = map[string][]recordstore.StoredRunInputParameter{
		run.Cluster + "/" + run.Tenant + "/" + run.JobPath: recordedDefinitions(),
	}

	rec := postReplay(t, srv, testClaims(), replayRunRequest{Script: "echo 'edited'"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	assertStartDefinitions(t, mt.calls()[0].cmd.ReplayBuild.ParameterDefinitions)
}
