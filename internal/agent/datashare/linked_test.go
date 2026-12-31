package datashare

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// The answers of the three tools. The build of alpha has the run id, the job, and the
// commit that no reader at none may get.
const (
	linkedBuild  = `{"tenant":"alpha","job":"alpha/deploy","runId":"run-1","buildNumber":7,"url":"https://varroa.test/r/run-1","ref":"refs/heads/main","commit":"c0ffee"}`
	linkedGetRun = `{"runId":"run-1","tenant":"alpha","agentTasks":[
		{"stepId":"s1","task":"review","state":"completed","taskTenant":"beta","startMode":"waited","result":{"verdict":"ok"},"runId":"task-run"}]}`
	linkedDetail = `{"id":"task-run","state":"cancelled","startedAt":"2026-01-02T03:04:05Z","exitCode":9007199254740993,
		"startedBy":` + linkedBuild + `,"cancelledBy":` + linkedBuild + `,"requestedBy":"run:alpha/run-1","resolvedBy":` + linkedBuild + `}`
	linkedList = `{"count":1,"nextCursor":"c","items":[` + linkedDetail + `]}`
)

// levelsOf resolves the tenants of levels alone, as a caller does that reads no default.
func levelsOf(levels map[string]agent.DataSharing) func(string) agent.DataSharing {
	return func(tenant string) agent.DataSharing { return levels[tenant] }
}

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal([]byte(got), &a); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatalf("decode %s: %v", want, err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("result = %s\nwant %s", got, want)
	}
}

func TestFilterLinked(t *testing.T) {
	const logs, metadata, none = agent.DataLogs, agent.DataMetadata, agent.DataNone
	cutRun := `{"runId":"run-1","tenant":"alpha","agentTasks":[{"task":"review","state":"completed"}]}`
	noResult := strings.Replace(linkedGetRun, `"result":{"verdict":"ok"},`, "", 1)
	cutDetail := `{"id":"task-run","state":"cancelled","startedAt":"2026-01-02T03:04:05Z","exitCode":9007199254740993,
		"startedBy":{"tenant":"alpha"},"cancelledBy":"run:alpha","requestedBy":"run:alpha","resolvedBy":"run:alpha"}`
	cutList := `{"count":1,"nextCursor":"c","items":[` + cutDetail + `]}`

	for _, tc := range []struct {
		name, tool          string
		outer, alpha, beta  agent.DataSharing
		content, wantResult string
	}{
		{"The task tenant is at none", "get_run", logs, logs, none, linkedGetRun, cutRun},
		{"The build tenant is at none", "get_agent_task_run", logs, none, logs, linkedDetail, cutDetail},
		{"The canceller of a build tenant at none", "get_agent_task_run", logs, none, logs,
			`{"startedBy":{"tenant":"beta","runId":"run-2"},"cancelledBy":` + linkedBuild + `}`,
			`{"startedBy":{"tenant":"beta","runId":"run-2"},"cancelledBy":"run:alpha"}`},
		{"the list cuts each entry", "list_agent_task_runs", logs, none, logs, linkedList, cutList},
		{"The outer level stays the ceiling", "get_run", metadata, logs, logs, linkedGetRun, noResult},
		{"the outer level none", "get_run", none, logs, logs, linkedGetRun, cutRun},
		{"the task tenant at metadata", "get_run", logs, logs, metadata, linkedGetRun, noResult},
		{"A tenant that does not resolve", "get_run", logs, logs, "", linkedGetRun, cutRun},
		{"a build tenant that does not resolve", "get_agent_task_run", logs, "", logs, linkedDetail, cutDetail},
		{"each tenant at logs keeps the run", "get_run", logs, logs, logs, linkedGetRun, linkedGetRun},
		{"each tenant at logs keeps the build", "get_agent_task_run", logs, logs, logs, linkedDetail, linkedDetail},
		{"the build tenant at metadata keeps the build", "list_agent_task_runs", logs, metadata, logs, linkedList, linkedList},
		{"an entry with no tenant", "get_run", logs, logs, logs,
			`{"agentTasks":[{"task":"review","state":"running","stepId":"s1"}]}`, `{"agentTasks":[{"task":"review","state":"running"}]}`},
		{"a list that does not decode", "get_run", logs, logs, logs, `{"runId":"run-1","agentTasks":{"result":1}}`, `{"runId":"run-1"}`},
		{"an element that does not decode", "list_agent_task_runs", logs, logs, logs, `{"items":["run-1",null,{"id":"x"}]}`, `{"items":[{"id":"x"}]}`},
		{"a build with no tenant", "get_agent_task_run", logs, logs, logs, `{"id":"x","startedBy":{"runId":"run-1"},"cancelledBy":{"runId":"run-1"}}`, `{"id":"x"}`},
		{"a run actor with no tenant", "get_agent_task_run", logs, logs, logs, `{"id":"x","cancelledBy":"run:/run-1"}`, `{"id":"x"}`},
		{"a person", "get_agent_task_run", logs, none, logs, `{"cancelledBy":"alice","requestedBy":"run:alpha"}`, `{"cancelledBy":"alice","requestedBy":"run:alpha"}`},
		{"a content that does not parse", "get_agent_task_run", logs, logs, logs, `run-1 of alpha`, `{}`},
		{"a content that is no object", "get_run", logs, logs, logs, `null`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FilterLinked(tc.tool, tc.outer, levelsOf(map[string]agent.DataSharing{"alpha": tc.alpha, "beta": tc.beta}), tc.content)
			sameJSON(t, got, tc.wantResult)
		})
	}

	t.Run("The run list and the run detail agree", func(t *testing.T) {
		levels := levelsOf(map[string]agent.DataSharing{"alpha": none, "beta": logs})
		detail := FilterLinked("get_agent_task_run", logs, levels, linkedDetail)
		list := FilterLinked("list_agent_task_runs", logs, levels, linkedList)
		sameJSON(t, list, `{"count":1,"nextCursor":"c","items":[`+detail+`]}`)
		for _, secret := range []string{"run-1", "alpha/deploy", "c0ffee"} {
			if strings.Contains(detail+list, secret) {
				t.Errorf("an answer holds %q:\n%s\n%s", secret, detail, list)
			}
		}
	})
	t.Run("another tool comes back unchanged", func(t *testing.T) {
		if got := FilterLinked("get_run_log", none, levelsOf(nil), "plain text"); got != "plain text" {
			t.Errorf("result = %q", got)
		}
	})
	t.Run("a large number keeps its digits", func(t *testing.T) {
		if got := FilterLinked("get_agent_task_run", logs, levelsOf(nil), linkedDetail); !strings.Contains(got, "9007199254740993") {
			t.Errorf("result = %s", got)
		}
	})

	t.Run("no tenant takes no default", func(t *testing.T) {
		levels := PresentLevels(nil, func(string) bool { return true })
		got := FilterLinked("get_run", logs, levels, `{"agentTasks":[{"task":"review","state":"running","runId":"run-1"}]}`)
		sameJSON(t, got, `{"agentTasks":[{"task":"review","state":"running"}]}`)
	})
}

func TestPresentLevels(t *testing.T) {
	asked := map[string]int{}
	level := PresentLevels(map[string]agent.DataSharing{"alpha": agent.DataMetadata, "gone": agent.DataLogs}, func(tenant string) bool {
		asked[tenant]++
		return tenant == "alpha" || tenant == "beta"
	})
	for range 2 {
		for tenant, want := range map[string]agent.DataSharing{
			"alpha": agent.DataMetadata, "beta": agent.DataLogs, "gone": agent.DataNone, "ghost": agent.DataNone,
		} {
			if got := level(tenant); got != want {
				t.Errorf("%s = %s, want %s", tenant, got, want)
			}
		}
	}
	for tenant, n := range asked {
		if n != 1 {
			t.Errorf("%s was looked up %d times in one result", tenant, n)
		}
	}
}
