package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// recordedReleaseParameters is the definition list of a passed run. The
// description and the default value stay out of a start command.
const recordedReleaseParameters = `[
	{"name": "REGION", "type": "ChoiceParameterDefinition", "description": "The region.", "default_value": "north", "choices": ["north", "south"]},
	{"name": "TOKEN", "type": "PasswordParameterDefinition"}
]`

var wantRegionDefinition = []StoredRunInputParameter{
	{Name: "REGION", Type: "ChoiceParameterDefinition", Choices: []string{"north", "south"}},
}

// failingQuerier fails every read of an action.
type failingQuerier struct{}

func (failingQuerier) QueryRow(context.Context, string, ...any) pgx.Row { return failingRow{} }
func (failingQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("no database")
}

type failingRow struct{}

func (failingRow) Scan(...any) error { return errors.New("no database") }

// TestAfterMarkRetry_CarriesTheParameterDefinitions asserts the automatic
// retry carries the recorded definition of each parameter that it sends, and
// of no other one.
func TestAfterMarkRetry_CarriesTheParameterDefinitions(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	jobPath := testTenant + "/retry-parameters"
	insertParameterRun(t, db, time.Now().Add(-time.Hour), jobPath, StatusCompleted, "SUCCESS", completedWith(recordedReleaseParameters))
	conn, cleanup := newSweepTestBus(t)
	defer cleanup()
	wait := collectBackstopActions(t, conn)

	run := interruptedRetryRun(jobPath)
	run.params = json.RawMessage(`{"REGION": "south"}`)
	afterMark(context.Background(), conn, pool, retryHome(t, pool, jobPath), nil, nil,
		run, ReasonCellLost, interruptedRetryAutomatic, nil)

	a := wait(1)[0]
	if a.Kind != LedgerActionRetryRun || !reflect.DeepEqual(a.ParameterDefinitions, wantRegionDefinition) {
		t.Fatalf("action = %+v, want one retry_run with %+v", a, wantRegionDefinition)
	}
}

// TestAfterMarkRetry_FailedDefinitionReadPublishesNothing asserts a failed
// read of the definitions publishes no retry and counts the skip. A retry
// without them can build the job with default values.
func TestAfterMarkRetry_FailedDefinitionReadPublishesNothing(t *testing.T) {
	t.Parallel()

	mp, reader := newTestMeterProvider(t)
	metrics, err := NewInterruptedMetrics(mp)
	if err != nil {
		t.Fatalf("new interrupted metrics: %v", err)
	}
	conn, cleanup := newSweepTestBus(t)
	defer cleanup()
	wait := collectBackstopActions(t, conn)

	run := interruptedRetryRun(testTenant + "/retry-unread")
	run.params = json.RawMessage(`{"REGION": "south"}`)
	afterMark(context.Background(), conn, failingQuerier{}, JobHome{}, metrics, nil,
		run, ReasonCellLost, interruptedRetryAutomatic, nil)

	wait(0)
	if n := sumCounterByAttr(t, reader, "recorder_retry_skipped_total", "reason", retrySkipParameterRead); n != 1 {
		t.Fatalf("recorder_retry_skipped_total{reason=%s} = %d, want 1", retrySkipParameterRead, n)
	}
}

// TestCrossTenantBuild_CarriesTheParameterDefinitions asserts the trigger_run
// action of a build call carries the recorded definition of each parameter
// that the call sends. A run of an earlier Tenant object of the same name
// gives none.
func TestCrossTenantBuild_CarriesTheParameterDefinitions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		tenantCreated time.Duration
		want          []StoredRunInputParameter
	}{
		{"a run of the present tenant", -2 * time.Hour, wantRegionDefinition},
		{"a run of an earlier tenant", -time.Minute, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			deps, db := buildTestDeps(t)
			insertParameterRun(t, db, time.Now().Add(-time.Hour), "alpha/release", StatusCompleted, "SUCCESS", completedWith(recordedReleaseParameters))
			if _, err := db.Exec(`UPDATE varroa.runs SET tenant = 'alpha'`); err != nil {
				t.Fatalf("move the run: %v", err)
			}
			if _, err := db.Exec(`UPDATE varroa.tenant_placements SET tenant_created_at = $1`, time.Now().Add(tc.tenantCreated)); err != nil {
				t.Fatalf("set the creation time: %v", err)
			}
			actions := subscribeLedgerActions(t, deps)

			resp, err := handleCrossTenantBuild(context.Background(), deps, CrossTenantRequest{
				Cluster: "core", Namespace: "ns-a", Cell: "cell-a", CallerTenant: "alpha", PlacementGeneration: 1,
				Kind: CrossTenantKindBuild, CallerRunID: "caller-run-1", Seq: "s1",
				TargetTenant: "alpha", JobPath: "release", Params: json.RawMessage(`{"REGION": "south"}`),
			})
			if err != nil || resp.State != CrossTenantStatePending {
				t.Fatalf("handleCrossTenantBuild = %+v, %v; want pending", resp, err)
			}
			select {
			case action := <-actions:
				if !reflect.DeepEqual(action.ParameterDefinitions, tc.want) {
					t.Fatalf("definitions = %+v, want %+v", action.ParameterDefinitions, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the published trigger_run action")
			}
		})
	}
}
