package api

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

func TestFleetTriggerMapping(t *testing.T) {
	pr := &changeRequestJSON{ID: "178"}
	upstreamJob := "pay/build"
	upstreamNumber := int64(7)
	cases := []struct {
		name      string
		source    string
		cr        *changeRequestJSON
		run       recordstore.Run
		wantKind  string
		wantLabel string
	}{
		{"user", triggerSourceUser, nil, recordstore.Run{}, triggerKindManual, "Manual"},
		{"webhook without change request", triggerSourceWebhook, nil, recordstore.Run{}, triggerKindWebhook, "Webhook"},
		{"webhook with change request", triggerSourceWebhook, pr, recordstore.Run{}, triggerKindPullRequest, "Pull request #178"},
		{"scm without change request", triggerSourceSCM, nil, recordstore.Run{}, triggerKindPush, "Push"},
		{"scm with change request", triggerSourceSCM, pr, recordstore.Run{}, triggerKindPullRequest, "Pull request #178"},
		{"cron", triggerSourceCron, nil, recordstore.Run{}, triggerKindCron, "Cron"},
		{"upstream without columns", triggerSourceUpstream, nil, recordstore.Run{}, triggerKindUpstream, "Upstream"},
		{"upstream with job and number", triggerSourceUpstream, nil,
			recordstore.Run{UpstreamJob: &upstreamJob, UpstreamNumber: &upstreamNumber},
			triggerKindUpstream, "Upstream · pay/build #7"},
		{"replay", triggerSourceReplay, nil, recordstore.Run{}, triggerKindReplay, "Replay"},
		{"restart", triggerSourceRestart, nil, recordstore.Run{}, triggerKindRestart, "Restart"},
		{"other", triggerSourceOther, nil, recordstore.Run{}, triggerKindOther, "Other"},
		{"empty source", "", nil, recordstore.Run{}, triggerKindOther, "Other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := runSummaryJSON{TriggerSource: tc.source, ChangeRequest: tc.cr}
			got := fleetTrigger(tc.run, sum)
			if got.Kind != tc.wantKind || got.Label != tc.wantLabel {
				t.Fatalf("trigger = %+v; want kind %q label %q", got, tc.wantKind, tc.wantLabel)
			}
		})
	}
}

func TestBuildFleetRunRowCarriesChangeSummary(t *testing.T) {
	two, _ := json.Marshal([]map[string]string{
		{"message": "older subject"},
		{"message": "fix the cache key\n\nbody"},
	})
	row := buildFleetRunRow(recordstore.Run{RunID: "run-1", JobPath: "pay/build", Status: "COMPLETED", Changes: two}, "pay", false)
	if row.ChangeSummary != "fix the cache key" {
		t.Fatalf("changeSummary = %q; want %q", row.ChangeSummary, "fix the cache key")
	}

	bare := buildFleetRunRow(recordstore.Run{RunID: "run-2", JobPath: "pay/build", Status: "COMPLETED"}, "pay", false)
	if bare.ChangeSummary != "" {
		t.Fatalf("no changes: changeSummary = %q; want empty", bare.ChangeSummary)
	}
}

func TestFleetRunRowJSONCarriesNoTitle(t *testing.T) {
	two, _ := json.Marshal([]map[string]string{{"message": "fix the cache key\n\nbody"}})
	withChange := buildFleetRunRow(recordstore.Run{RunID: "run-1", JobPath: "pay/build", Status: "COMPLETED", Changes: two}, "pay", false)
	bare := buildFleetRunRow(recordstore.Run{RunID: "run-2", JobPath: "pay/build", Status: "COMPLETED"}, "pay", false)

	decode := func(row FleetRunRow) map[string]json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return fields
	}

	for name, row := range map[string]FleetRunRow{"with change": withChange, "bare": bare} {
		fields := decode(row)
		if _, ok := fields["title"]; ok {
			t.Errorf("%s: row carries a title field", name)
		}
		if string(fields["jobPath"]) != `"pay/build"` {
			t.Errorf("%s: jobPath = %s; want \"pay/build\"", name, fields["jobPath"])
		}
	}
	if _, ok := decode(withChange)["changeSummary"]; !ok {
		t.Error("row with a change: changeSummary absent")
	}
	if _, ok := decode(bare)["changeSummary"]; ok {
		t.Error("row with no change: changeSummary present")
	}
}

func TestBuildFleetRunRowDerivedFields(t *testing.T) {
	started := time.Date(2026, 10, 30, 10, 0, 1, 500_000_000, time.UTC)
	queued := started.Add(-1500 * time.Millisecond)
	interrupted, rail := "INTERRUPTED", "pay"
	upstreamTenant, upstreamJob := "ops", "ops/deploy"
	upstreamNumber := int64(4)
	actor := "nathan"
	running := recordstore.Run{
		RunID: "0192f000-0000-7000-8000-000000000001", Cluster: "core", Tenant: "pay", JobPath: "pay/api",
		Status: "RUNNING", Actor: &actor, QueuedAt: &queued, StartedAt: &started,
		Inputs: json.RawMessage(`[{"id":"a"}]`), CreatedAt: started,
	}
	row := buildFleetRunRow(running, rail, true)
	if !row.PendingInput {
		t.Error("RUNNING with one input: pendingInput = false; want true")
	}
	if row.QueueWaitMs == nil || *row.QueueWaitMs != 1500 {
		t.Errorf("queueWaitMs = %v; want 1500", row.QueueWaitMs)
	}
	if row.Tenant != rail || row.Cluster != "core" || !row.CanWrite {
		t.Errorf("tenant/cluster/canWrite = %q/%q/%v; want %q/core/true", row.Tenant, row.Cluster, row.CanWrite, rail)
	}
	if row.TenantFolder != "pay" {
		t.Errorf("tenantFolder = %q; want pay", row.TenantFolder)
	}

	completed := running
	completed.Status = "COMPLETED"
	if buildFleetRunRow(completed, rail, false).PendingInput {
		t.Error("COMPLETED with one input: pendingInput = true; want false")
	}

	stopped := recordstore.Run{
		RunID: "0192f000-0000-7000-8000-000000000002", Cluster: "core", JobPath: "pay/api",
		Status: "COMPLETED", Result: &interrupted, Payload: json.RawMessage(`{"interrupted_reason":"cell-lost"}`),
		UpstreamTenant: &upstreamTenant, UpstreamJob: &upstreamJob, UpstreamNumber: &upstreamNumber,
	}
	row = buildFleetRunRow(stopped, rail, false)
	if row.InterruptedReason != "cell-lost" {
		t.Errorf("interruptedReason = %q; want cell-lost", row.InterruptedReason)
	}
	if row.Upstream == nil || row.Upstream.Tenant != "ops" || row.Upstream.Job != "ops/deploy" || row.Upstream.BuildNumber != 4 {
		t.Errorf("upstream = %+v; want ops, ops/deploy, 4", row.Upstream)
	}
	if row.CanWrite {
		t.Error("canWrite = true; want false")
	}
}

// TestRerunRefusalOnTheRowAndTheDetail asserts that the fleet row and the
// run detail name the reason of a masked parameter and of a cut one, and that
// both leave the field out for a run whose values are whole.
func TestRerunRefusalOnTheRowAndTheDetail(t *testing.T) {
	for _, tc := range []struct {
		name, params, want string
	}{
		{"masked", `{"BRANCH":"main","TOKEN":"<masked>"}`, "masked-parameter"},
		{"cut", `{"CONFIG":"` + strings.Repeat("x", 512) + `"}`, "cut-parameter"},
		{"long and whole", `{"CONFIG":"` + strings.Repeat("x", 513) + `"}`, ""},
		{"plain", `{"BRANCH":"main"}`, ""},
		{"none", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := recordstore.Run{RunID: "r1", Cluster: "core", Tenant: "pay", JobPath: "pay/api", Status: "COMPLETED",
				Params: json.RawMessage(tc.params)}
			for surface, body := range map[string]any{
				"row":    buildFleetRunRow(run, "pay", true),
				"detail": buildRunDetail(run, nil, "", "pay"),
			} {
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatalf("encode the %s: %v", surface, err)
				}
				var fields map[string]any
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatalf("decode the %s: %v", surface, err)
				}
				got, present := fields["rerunRefusal"].(string)
				if got != tc.want || present != (tc.want != "") {
					t.Errorf("%s rerunRefusal = %q (present %v), want %q", surface, got, present, tc.want)
				}
			}
		})
	}
}

// TestRunDetailAnswersShortParams asserts that the run detail answers at most
// 512 characters of a long parameter value, so a whole value in the record
// shows no reader more text.
func TestRunDetailAnswersShortParams(t *testing.T) {
	long := strings.Repeat("x", 600) + "private"
	raw, err := json.Marshal(map[string]string{"BRANCH": "main", "CONFIG": long, "TOKEN": "<masked>"})
	if err != nil {
		t.Fatalf("encode params: %v", err)
	}
	detail := buildRunDetail(recordstore.Run{RunID: "r1", Status: "COMPLETED", Params: raw}, nil, "", "pay")
	want := map[string]string{"BRANCH": "main", "CONFIG": strings.Repeat("x", 512) + "…", "TOKEN": "<masked>"}
	if !reflect.DeepEqual(detail.Params, want) {
		t.Errorf("params = %v, want %v", detail.Params, want)
	}
}

func TestBuildFleetRunRowTenantFolder(t *testing.T) {
	cases := []struct {
		name   string
		tenant string
		want   string
	}{
		{"plain tenant names its own folder", "pay", "pay"},
		{"controller tenant has no folder", "ns/ctrl", ""},
		{"empty tenant has no folder", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := recordstore.Run{Cluster: "core", Tenant: tc.tenant, JobPath: "pay/api", Status: "COMPLETED"}
			if got := buildFleetRunRow(run, tc.tenant, false).TenantFolder; got != tc.want {
				t.Errorf("tenantFolder = %q; want %q", got, tc.want)
			}
		})
	}
}
