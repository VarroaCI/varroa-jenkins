package recordstore

import (
	"context"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestTaskGauges(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	reader := sdkmetric.NewManualReader()
	if err := RegisterTaskMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)), fx.pool); err != nil {
		t.Fatal(err)
	}
	// want tests one gauge. An absent gauge is a fault, because an alert cannot
	// tell it from a recorder that does not run.
	want := func(t *testing.T, name string, low, high float64) {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != name {
					continue
				}
				points := m.Data.(metricdata.Gauge[float64]).DataPoints
				if len(points) != 1 || points[0].Value < low || points[0].Value > high {
					t.Fatalf("%s = %+v, want one value from %v to %v", name, points, low, high)
				}
				return
			}
		}
		t.Fatalf("%s is absent", name)
	}
	const ask, cancel = "recorder_agent_task_oldest_ask_seconds", "recorder_agent_task_oldest_cancel_seconds"

	want(t, ask, 0, 0)
	want(t, cancel, 0, 0)

	run := fx.newRun(t)
	step := fx.reserve(t, run)
	fx.reserve(t, run)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET created_at = now() - interval '100 seconds' WHERE step_id = $1`, step)
	want(t, ask, 95, 160)
	// A request on a row with no task run waits for its start and for no cancel.
	fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionPending)
	want(t, cancel, 0, 0)

	session := fx.buildSession(t, run, step, "running", nil)
	fx.linkSession(t, run, step, session)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused' WHERE admission = 'pending'`)
	want(t, ask, 0, 0)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET cancel_requested_at = now() - interval '200 seconds' WHERE step_id = $1`, step)
	want(t, cancel, 195, 260)
	fx.endSession(t, session, "completed")
	fx.round(t, nil)
	want(t, cancel, 0, 0)
}
