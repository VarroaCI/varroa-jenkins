package recordstore

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

// insertParameterRun writes one varroa.runs row. A result of "" writes none,
// and a payload of "" writes the default payload, which holds no event.
func insertParameterRun(t *testing.T, db *sql.DB, createdAt time.Time, jobPath, status, result, payload string) {
	t.Helper()
	if payload == "" {
		payload = "{}"
	}
	runID := uuid.Must(uuid.NewV7())
	if _, err := db.Exec(`
		INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status, result, payload)
		VALUES ($1, $2, $3, $4, $5, 'cell-a', $6, $7, $8, NULLIF($9, ''), $10::jsonb)
	`, runID, createdAt, "manual:"+runID.String(), testCluster, testNamespace, testTenant, jobPath, status, result, payload); err != nil {
		t.Fatalf("insert run: %v", err)
	}
}

func completedWith(definitions string) string {
	return `{"run.completed": {"payload": {"parameter_definitions": ` + definitions + `}}}`
}

const completedWithNone = `{"run.completed": {"payload": {}}}`

func parameterNames(definitions []StoredRunInputParameter) []string {
	names := make([]string, 0, len(definitions))
	for _, d := range definitions {
		names = append(names, d.Name)
	}
	return names
}

// TestJobParameterDefinitions_NewestPassedRunEndsTheWalk asserts the newest
// passed run answers whole, that no older run adds to it, and that a run in
// progress, a run that the recorder ended, and a DUPLICATE run add nothing.
func TestJobParameterDefinitions_NewestPassedRunEndsTheWalk(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)

	insertParameterRun(t, db, base.Add(-5*time.Minute), testJobPath, StatusCompleted, "SUCCESS", completedWith(`[{"name":"OLD"}]`))
	insertParameterRun(t, db, base.Add(-4*time.Minute), testJobPath, StatusCompleted, "UNSTABLE", completedWith(
		`[{"name":"ENV","type":"ChoiceParameterDefinition","description":"The target.","default_value":"dev","choices":["dev","prod"]},
		  {"name":"TOKEN","type":"PasswordParameterDefinition"}]`))
	insertParameterRun(t, db, base.Add(-3*time.Minute), testJobPath, StatusRunning, "", "")
	insertParameterRun(t, db, base.Add(-2*time.Minute), testJobPath, StatusCompleted, "INTERRUPTED", "")
	insertParameterRun(t, db, base.Add(-time.Minute), testJobPath, StatusDuplicate, "ABORTED", completedWith(`[{"name":"DUP"}]`))
	insertParameterRun(t, db, base, "other/job", StatusCompleted, "SUCCESS", completedWith(`[{"name":"OTHER"}]`))

	got, err := reader.JobParameterDefinitions(ctx, testCluster, testTenant, testJobPath, time.Time{})
	if err != nil {
		t.Fatalf("JobParameterDefinitions: %v", err)
	}
	want := []StoredRunInputParameter{
		{Name: "ENV", Type: "ChoiceParameterDefinition", Description: "The target.", DefaultValue: "dev", Choices: []string{"dev", "prod"}},
		{Name: "TOKEN", Type: "PasswordParameterDefinition"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("definitions = %+v, want %+v", got, want)
	}

	for _, scope := range [][2]string{{"other-cluster", testTenant}, {testCluster, "other-tenant"}} {
		got, err := reader.JobParameterDefinitions(ctx, scope[0], scope[1], testJobPath, time.Time{})
		if err != nil || len(got) != 0 {
			t.Fatalf("scope %v = %+v, %v; want none", scope, got, err)
		}
	}
}

// TestJobParameterDefinitions_AFailedRunHidesNoParameter asserts a run that
// failed before its Jenkinsfile declared a parameter hides none, however
// many of them follow the newest passed run.
func TestJobParameterDefinitions_AFailedRunHidesNoParameter(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	base := time.Now().UTC().Truncate(time.Second)
	insertParameterRun(t, db, base.Add(-time.Hour), testJobPath, StatusCompleted, "SUCCESS",
		completedWith(`[{"name":"BRANCH","default_value":"old"},{"name":"REGION"}]`))
	for i := range jobParameterRuns + 2 {
		insertParameterRun(t, db, base.Add(time.Duration(i-30)*time.Minute), testJobPath, StatusCompleted, "FAILURE", completedWithNone)
	}
	insertParameterRun(t, db, base, testJobPath, StatusCompleted, "FAILURE", completedWith(`[{"name":"BRANCH","default_value":"new"}]`))

	got, err := reader.JobParameterDefinitions(context.Background(), testCluster, testTenant, testJobPath, time.Time{})
	if err != nil {
		t.Fatalf("JobParameterDefinitions: %v", err)
	}
	want := []StoredRunInputParameter{{Name: "BRANCH", DefaultValue: "new"}, {Name: "REGION"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("definitions = %+v, want %+v", got, want)
	}
}

// TestJobParameterDefinitions_AJobThatNeverPassedAnswers asserts a job whose
// builds all fail still answers what they recorded.
func TestJobParameterDefinitions_AJobThatNeverPassedAnswers(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	base := time.Now().UTC().Truncate(time.Second)
	insertParameterRun(t, db, base, testJobPath, StatusCompleted, "FAILURE", completedWith(`[{"name":"ENV"}]`))

	got, err := reader.JobParameterDefinitions(context.Background(), testCluster, testTenant, testJobPath, time.Time{})
	if err != nil || !reflect.DeepEqual(parameterNames(got), []string{"ENV"}) {
		t.Fatalf("definitions = %+v, %v; want ENV", got, err)
	}
}

// TestJobParameterDefinitions_APassedRunWithNoneAnswersNone asserts a passed
// run that recorded no definition ends the walk: the job declares none.
func TestJobParameterDefinitions_APassedRunWithNoneAnswersNone(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	base := time.Now().UTC().Truncate(time.Second)
	insertParameterRun(t, db, base.Add(-time.Minute), testJobPath, StatusCompleted, "SUCCESS", completedWith(`[{"name":"OLD"}]`))
	insertParameterRun(t, db, base, testJobPath, StatusCompleted, "SUCCESS", completedWithNone)

	got, err := reader.JobParameterDefinitions(context.Background(), testCluster, testTenant, testJobPath, time.Time{})
	if err != nil || len(got) != 0 {
		t.Fatalf("definitions = %+v, %v; want none", got, err)
	}
}

// TestJobParameterDefinitions_AppliesTheFence asserts a run created before
// the bound never answers.
func TestJobParameterDefinitions_AppliesTheFence(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	insertParameterRun(t, db, base, testJobPath, StatusCompleted, "SUCCESS", completedWith(`[{"name":"ENV"}]`))

	got, err := reader.JobParameterDefinitions(ctx, testCluster, testTenant, testJobPath, base.Add(time.Second))
	if err != nil || len(got) != 0 {
		t.Fatalf("definitions after the fence = %+v, %v; want none", got, err)
	}
	got, err = reader.JobParameterDefinitions(ctx, testCluster, testTenant, testJobPath, base)
	if err != nil || len(got) != 1 {
		t.Fatalf("definitions at the fence = %+v, %v; want one", got, err)
	}
}
