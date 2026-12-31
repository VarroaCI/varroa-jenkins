package recordstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"
)

// taskAgeGauges are the ages that tell an operator about an agent runner that
// gives no answer. Each query answers one value, and 0 for no such row.
var taskAgeGauges = []struct{ name, description, query string }{
	{
		"recorder_agent_task_oldest_ask_seconds",
		"age in seconds of the oldest agent task start with no answer, and 0 for none",
		`SELECT COALESCE(GREATEST(extract(epoch FROM clock_timestamp() - min(created_at)), 0), 0)::float8
		   FROM varroa.run_agent_tasks WHERE admission = '` + taskAdmissionPending + `' AND session_id IS NULL`,
	},
	{
		"recorder_agent_task_oldest_cancel_seconds",
		"age in seconds of the oldest agent task cancel whose task run has not ended, and 0 for none",
		`SELECT COALESCE(GREATEST(extract(epoch FROM clock_timestamp() - min(cancel_requested_at)), 0), 0)::float8
		   FROM varroa.run_agent_tasks
		  WHERE cancel_requested_at IS NOT NULL AND ended_at IS NULL AND session_id IS NOT NULL`,
	},
}

// RegisterTaskMetrics registers the two age gauges of the agent task workers. Each
// collection reads pool. A failed read skips the value of that collection.
func RegisterTaskMetrics(mp metric.MeterProvider, pool *pgxpool.Pool) error {
	meter := mp.Meter("varroa-recorder")
	for _, g := range taskAgeGauges {
		if _, err := meter.Float64ObservableGauge(g.name, metric.WithDescription(g.description),
			metric.WithFloat64Callback(func(ctx context.Context, obs metric.Float64Observer) error {
				var age float64
				if err := pool.QueryRow(ctx, g.query).Scan(&age); err == nil {
					obs.Observe(age)
				}
				return nil
			})); err != nil {
			return fmt.Errorf("register %s: %w", g.name, err)
		}
	}
	return nil
}
