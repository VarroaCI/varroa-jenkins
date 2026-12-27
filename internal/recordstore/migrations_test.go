package recordstore

import "testing"

// TestMigrationsFSListsEveryFile asserts the embedded filesystem ships
// every migration file the package needs at runtime.
func TestMigrationsFSListsEveryFile(t *testing.T) {
	entries, err := migrationsFS.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}

	want := map[string]bool{
		"00001_initial_schema.sql":                         false,
		"00002_activity.sql":                               false,
		"00003_job_schedules.sql":                          false,
		"00004_search_paths.sql":                           false,
		"00005_tenant_placements.sql":                      false,
		"00006_fleet_locks.sql":                            false,
		"00007_job_schedule_upstream.sql":                  false,
		"00008_trigger_failed_result.sql":                  false,
		"00009_run_intents_refired_at.sql":                 false,
		"00010_run_state_object_class.sql":                 false,
		"00011_tenant_members.sql":                         false,
		"00012_runs_heartbeat_received_at.sql":             false,
		"00013_tenant_placement_incarnation.sql":           false,
		"00014_runs_source.sql":                            false,
		"00015_runs_summary.sql":                           false,
		"00016_runs_inputs.sql":                            false,
		"00017_run_test_cases.sql":                         false,
		"00018_runs_replay_of.sql":                         false,
		"00019_fleet_locks_owner_tenant.sql":               false,
		"00020_run_stages_drop_log_columns.sql":            false,
		"00021_runs_trigger_failed_intent_key.sql":         false,
		"00022_tenant_placements_agent_namespace.sql":      false,
		"00023_run_intents_granted_at.sql":                 false,
		"00024_tenant_placements_retired_incarnations.sql": false,
		"00025_run_intents_start_marked_at.sql":            false,
		"00026_log_chunks_writer.sql":                      false,
		"00027_webhook_deliveries.sql":                     false,
		"00028_runs_upstream.sql":                          false,
		"00029_runs_upstream_edge_idx.sql":                 false,
		"00031_runs_restart_of.sql":                        false,
		"00030_run_waits.sql":                              false,
		"00032_job_branch_projects.sql":                    false,
		"00033_upstream_origins.sql":                       false,
		"00034_webhook_synthetic_ends.sql":                 false,
		"00035_job_inventory_truncation.sql":               false,
		"00036_run_tests_drop_total.sql":                   false,
		"00037_runs_restart_source_idx.sql":                false,
		"00038_agent_sessions.sql":                         false,
		"00039_run_notes.sql":                              false,
		"00040_team_agent_spend.sql":                       false,
		"00041_rename_team_to_tenant.sql":                  false,
		"00042_run_quality.sql":                            false,
		"00043_run_quality_dropped.sql":                    false,
		"00044_tenant_placements_badge_token.sql":          false,
		"00045_runs_dismissed.sql":                         false,
		"00046_run_notes_dismissed.sql":                    false,
		"00047_runs_cancelled_by.sql":                      false,
		"00048_runs_cancelled_queued_intent_key.sql":       false,
		"00049_runs_cancelled_queued_log_final.sql":        false,
		"00050_runs_duplicate_unbuilt_log_final.sql":       false,
		"00051_activity_tenant.sql":                        false,
		"00052_tenant_placements_tenant_created_at.sql":    false,
		"00053_agent_tasks.sql":                            false,
		"00054_agent_task_pull_requests.sql":               false,
		"00055_run_intents_tenant_key.sql":                 false,
		"00056_upstream_origins_trigger.sql":               false,
		"00057_run_intents_script_replaced.sql":            false,
		"00058_run_agent_tasks.sql":                        false,
	}
	for _, entry := range entries {
		if _, ok := want[entry.Name()]; !ok {
			t.Fatalf("embedded filesystem lists unexpected file %q", entry.Name())
		}
		want[entry.Name()] = true
	}
	for name, found := range want {
		if !found {
			t.Fatalf("embedded filesystem is missing %q", name)
		}
	}
}
