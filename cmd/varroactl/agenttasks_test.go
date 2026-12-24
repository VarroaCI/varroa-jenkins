package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/shim"
)

const (
	taskPath  = "/api/v1/pipelines/acme/tasks"
	probeRun  = "0192f0a1-1c2d-7abc-9def-0123456789ab"
	probeCall = "req-1"
)

func taskBody(name, reason string) string {
	return fmt.Sprintf(`{"namespace":"acme-ns","name":%q,"tenant":"acme","principal":"p","specHash":"h","spec":{"image":"i","command":["c"]},`+
		`"status":{"lastRun":{"id":"r","state":"failed","trigger":"cron","at":%q},"nextFire":"2026-01-02T03:04:05Z"},`+
		`"acceptance":{"accepted":%t,"reason":%q,"message":""},"unattended":{}}`,
		name, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), reason == "", reason)
}

func runBody(state, errorCode string, exit int) string {
	return fmt.Sprintf(`{"id":%q,"requestId":%q,"trigger":"manual","state":%q,"skipReason":null,"errorCode":%q,"exitCode":%d,"startedAt":%q,"reportedAt":null,"endedAt":null}`,
		probeRun, probeCall, state, errorCode, exit, time.Now().Add(-5*time.Minute).UTC().Format(time.RFC3339))
}

// taskServer answers each path with its body and fails the test on another one.
func taskServer(t *testing.T, answers map[string]http.HandlerFunc) {
	t.Helper()
	testSetup(t)
	testServer(t, func(w http.ResponseWriter, r *http.Request) {
		h, ok := answers[r.Method+" "+r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h(w, r)
	})
}

func jsonAnswer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func taskCommand(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var code int
	out := captureStdout(t, func() { code = run(append([]string{"agent-tasks"}, args...)) })
	return code, out
}

func TestAgentTasksReads(t *testing.T) {
	taskServer(t, map[string]http.HandlerFunc{
		"GET " + taskPath:                  jsonAnswer(200, `{"items":[`+taskBody("review", "")+`,`+taskBody("other", "OverLimit")+`]}`),
		"GET " + taskPath + "/review":      jsonAnswer(200, taskBody("review", "")),
		"GET " + taskPath + "/review/runs": jsonAnswer(200, `{"items":[`+runBody("failed", "exit_nonzero", 3)+`],"nextCursor":""}`),
		"GET " + taskPath + "/other/runs": jsonAnswer(200, `{"items":[{"id":"r","requestId":null,"trigger":"cron","state":"running","skipReason":null,`+
			`"waitReason":"no_worker","errorCode":null,"exitCode":null,"startedAt":"`+time.Now().Add(-5*time.Minute).UTC().Format(time.RFC3339)+`","reportedAt":null,"endedAt":null}],"nextCursor":""}`),
	})
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"list": {[]string{"list", "acme"}, []string{
			"NAMESPACE NAME ACCEPTED LAST-RUN LAST-AGE NEXT-FIRE",
			"acme-ns review yes failed 2h 2026-01-02T03:04:05Z", "acme-ns other OverLimit failed 2h 2026-01-02T03:04:05Z",
		}},
		"list names": {[]string{"list", "acme", "-o", "name"}, []string{"acme-ns/review", "acme-ns/other"}},
		"get":        {[]string{"get", "acme", "review", "--no-headers"}, []string{"acme-ns review yes failed 2h 2026-01-02T03:04:05Z"}},
		"runs": {[]string{"runs", "acme", "review"}, []string{
			"RUN TRIGGER STATE REASON EXIT AGE", probeRun + " manual failed exit_nonzero 3 5m",
		}},
		"runs that wait": {[]string{"runs", "acme", "other", "--no-headers"}, []string{"r cron running no_worker - 5m"}},
	} {
		code, out := taskCommand(t, tc.args...)
		var got []string
		for line := range strings.Lines(out) {
			got = append(got, strings.Join(strings.Fields(line), " "))
		}
		if code != 0 || !slices.Equal(got, tc.want) {
			t.Errorf("%s = %d %q, want %q", name, code, got, tc.want)
		}
	}
	code, out := taskCommand(t, "get", "acme", "review", "-o", "json")
	var whole map[string]any
	if err := json.Unmarshal([]byte(out), &whole); err != nil || code != 0 || whole["specHash"] != "h" {
		t.Errorf("get -o json = %d %v %v", code, whole, err)
	}
}

func TestAgentTasksNamespaceAndLimit(t *testing.T) {
	var query string
	taskServer(t, map[string]http.HandlerFunc{
		"GET " + taskPath + "/review/runs": func(w http.ResponseWriter, r *http.Request) {
			query = r.URL.Query().Encode()
			jsonAnswer(200, `{"items":[],"nextCursor":""}`)(w, r)
		},
	})
	if code, _ := taskCommand(t, "runs", "acme", "review", "-n", "acme-ns", "--limit", "7"); code != 0 || query != "limit=7&namespace=acme-ns" {
		t.Errorf("runs = %d, query = %s", code, query)
	}
	if code, _ := taskCommand(t, "runs", "acme", "review", "--limit", "0"); code != 2 {
		t.Errorf("a limit of 0 = %d, want 2", code)
	}
}

func TestAgentTasksRun(t *testing.T) {
	var body string
	status := http.StatusAccepted
	taskServer(t, map[string]http.HandlerFunc{
		"POST " + taskPath + "/review/run": func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			jsonAnswer(status, `{"requestId":"req-1","error":"the task is disabled"}`)(w, r)
		},
	})
	code, out := taskCommand(t, "run", "acme", "review", "--input", "path=docs", "--input", "expr=a=b")
	if code != 0 || out != "req-1\n" || strings.TrimSpace(body) != `{"inputs":{"expr":"a=b","path":"docs"}}` {
		t.Errorf("run = %d %q, body = %s", code, out, body)
	}
	for _, args := range [][]string{{"--input", "path"}, {"--input", "a=1", "--input", "a=2"}} {
		if code, _ := taskCommand(t, append([]string{"run", "acme", "review"}, args...)...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
	// --pull-request sends the number. Zero exits 2 and sends no request.
	status, body = http.StatusAccepted, ""
	if code, out := taskCommand(t, "run", "acme", "review", "--pull-request", "58"); code != 0 || out != "req-1\n" || strings.TrimSpace(body) != `{"pullRequest":58}` {
		t.Errorf("run with --pull-request = %d %q, body = %s", code, out, body)
	}
	body = ""
	if code, _ := taskCommand(t, "run", "acme", "review", "--pull-request", "0"); code != 2 || body != "" {
		t.Errorf("--pull-request 0 = %d with body %q, want 2 and no request", code, body)
	}
	// --update sends the flag with the number. Alone, it exits 2 and sends no request.
	body = ""
	if code, out := taskCommand(t, "run", "acme", "review", "--pull-request", "58", "--update"); code != 0 || out != "req-1\n" || strings.TrimSpace(body) != `{"pullRequest":58,"update":true}` {
		t.Errorf("run with --update = %d %q, body = %s", code, out, body)
	}
	body = ""
	if code, _ := taskCommand(t, "run", "acme", "review", "--update"); code != 2 || body != "" {
		t.Errorf("--update alone = %d with body %q, want 2 and no request", code, body)
	}
	status = http.StatusConflict
	if code, _ := taskCommand(t, "run", "acme", "review"); code != 1 {
		t.Errorf("a refused run = %d, want 1", code)
	}
}

// TestAgentTasksProbe uses the line form of the shim package, so the two forms
// cannot drift apart.
func TestAgentTasksProbe(t *testing.T) {
	interval, start := taskPollInterval, taskStartTimeout
	t.Cleanup(func() { taskPollInterval, taskStartTimeout = interval, start })
	taskPollInterval, taskStartTimeout = time.Millisecond, 10*time.Second

	pass := shim.ProbePrefix + "mcp: ok\n"
	fail := shim.ProbePrefix + "git: failed\n"
	for name, tc := range map[string]struct {
		run    string
		output []string
		code   int
		want   string
	}{
		"each check passes": {runBody("completed", "", 0), []string{pass, "text of the command\n"}, 0, "mcp: ok\nrun " + probeRun + " completed\n"},
		"a check failed":    {runBody("completed", "", 0), []string{pass, fail}, 1, "mcp: ok\ngit: failed\n"},
		"the run failed":    {runBody("failed", "exit_nonzero", 125), []string{pass}, 1, "mcp: ok\n"},
		"a later line":      {runBody("completed", "", 0), []string{fail, shim.ProbePrefix + "git: ok\n"}, 1, "git: failed\n"},
		"no checks":         {runBody("completed", "", 0), []string{shim.ProbePrefix + "\x1b[2J: ok\n"}, 1, ""},
		"skipped":           {runBody("skipped", "", 0), nil, 1, ""},
	} {
		polls := 0
		taskServer(t, map[string]http.HandlerFunc{
			"POST " + taskPath + "/review/run": func(w http.ResponseWriter, r *http.Request) {
				if raw, _ := io.ReadAll(r.Body); strings.TrimSpace(string(raw)) != `{"probe":true}` {
					t.Errorf("%s: body = %s", name, raw)
				}
				jsonAnswer(202, `{"requestId":"req-1"}`)(w, r)
			},
			"GET " + taskPath + "/review/runs": func(w http.ResponseWriter, r *http.Request) {
				polls++
				switch polls {
				case 1:
					jsonAnswer(200, `{"items":[],"nextCursor":""}`)(w, r)
				case 2:
					jsonAnswer(503, `{"error":"later"}`)(w, r)
				case 3:
					jsonAnswer(200, `{"items":[`+runBody("running", "", 0)+`],"nextCursor":""}`)(w, r)
				default:
					jsonAnswer(200, `{"items":[`+tc.run+`],"nextCursor":""}`)(w, r)
				}
			},
			"GET /api/v1/assistant/sessions/" + probeRun + "/events": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for i, text := range tc.output {
					raw, _ := json.Marshal(map[string]any{"chunk": i + 1, "stream": "stdout", "text": text})
					_, _ = fmt.Fprintf(w, "id: %d\nevent: output\ndata: %s\n\n", i+1, raw)
				}
				_, _ = io.WriteString(w, "id: 9\nevent: done\ndata: {}\n\n")
			},
		})
		if code, out := taskCommand(t, "probe", "acme", "review"); code != tc.code || out != tc.want {
			t.Errorf("%s = %d %q, want %d %q", name, code, out, tc.code, tc.want)
		}
	}
}

func TestAgentTasksProbeWithNoRun(t *testing.T) {
	interval, start := taskPollInterval, taskStartTimeout
	t.Cleanup(func() { taskPollInterval, taskStartTimeout = interval, start })
	taskPollInterval, taskStartTimeout = time.Millisecond, 20*time.Millisecond
	taskServer(t, map[string]http.HandlerFunc{
		"POST " + taskPath + "/review/run": jsonAnswer(202, `{"requestId":"req-1"}`),
		"GET " + taskPath + "/review/runs": jsonAnswer(200, `{"items":[],"nextCursor":""}`),
	})
	if code, _ := taskCommand(t, "probe", "acme", "review"); code != 1 {
		t.Errorf("a probe with no run = %d, want 1", code)
	}
}

// runDetail is the answer of the route of one run.
func runDetail(state, reason, extra string) string {
	return fmt.Sprintf(`{"id":%q,"requestId":%q,"trigger":"manual","state":%q,"skipReason":null,"waitReason":null,"errorCode":%s,"exitCode":3,`+
		`"startedAt":"2026-01-02T03:04:05Z","reportedAt":null,"endedAt":"2026-01-02T03:05:05Z",%s"errorMessage":"the\u001b[2J cause",`+
		`"transcript":{"text":"one\u009b2J\ntwo","totalLines":9,"startLine":8,"endLine":9,"truncated":false}}`,
		probeRun, probeCall, state, reason, extra)
}

func TestAgentTasksShow(t *testing.T) {
	var queries []string
	record := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			queries = append(queries, r.URL.Query().Encode())
			jsonAnswer(200, body)(w, r)
		}
	}
	failed := runDetail("failed", `"exit_nonzero"`, `"inputs":{"path":"docs"},"result":{"n":1},`)
	taskServer(t, map[string]http.HandlerFunc{
		"GET " + taskPath + "/review/runs":              record(`{"items":[` + runBody("failed", "exit_nonzero", 3) + `],"nextCursor":""}`),
		"GET " + taskPath + "/review/runs/" + probeRun:  record(failed),
		"GET " + taskPath + "/other/runs":               jsonAnswer(200, `{"items":[],"nextCursor":""}`),
		"GET " + taskPath + "/review/runs/" + probeCall: jsonAnswer(404, `{"error":"run not found"}`),
	})
	want := "Run:           " + probeRun + `
State:         failed
Reason:        exit_nonzero
Message:       the[2J cause
Trigger:       manual
Started:       2026-01-02T03:04:05Z
Ended:         2026-01-02T03:05:05Z
Exit code:     3
Inputs:        {"path":"docs"}
Result:        {"n":1}

Transcript, lines 8 to 9 of 9:
one2J
two
`
	if code, out := taskCommand(t, "show", "acme", "review"); code != 0 || out != want {
		t.Errorf("show = %d\n%s\nwant\n%s", code, out, want)
	}
	if code, out := taskCommand(t, "show", "acme", "review", probeRun, "-n", "acme-ns", "--from-line", "8", "--lines", "2", "-o", "json"); code != 0 || !strings.Contains(out, `"totalLines": 9`) {
		t.Errorf("show -o json = %d %s", code, out)
	}
	if got := []string{"limit=1", "lines=100", "fromLine=8&lines=2&namespace=acme-ns"}; !slices.Equal(queries, got) {
		t.Errorf("queries = %q, want %q", queries, got)
	}
	for want, args := range map[int][][]string{
		1: {{"other"}, {"review", probeCall}},
		2: {{"review", "--lines", "0"}, {"review", "--lines", "501"}, {"review", "--from-line", "0"}},
	} {
		for _, a := range args {
			if code, _ := taskCommand(t, append([]string{"show", "acme"}, a...)...); code != want {
				t.Errorf("show %v = %d, want %d", a, code, want)
			}
		}
	}
}

func TestAgentTasksRunWait(t *testing.T) {
	interval, start := taskPollInterval, taskStartTimeout
	t.Cleanup(func() { taskPollInterval, taskStartTimeout = interval, start })
	taskPollInterval, taskStartTimeout = time.Millisecond, 10*time.Second
	approval := `"approval":{"url":"https://varroa.example.com/x","expiresAt":"2026-01-03T03:04:05Z","repository":"r","base":"","branch":"varroa/b",` +
		`"title":"Fix","commits":[{"sha":"c","subject":"s"}],"files":["a","b"],"insertions":4,"deletions":2},`
	for name, tc := range map[string]struct {
		state, detail string
		code          int
		want          string
	}{
		"completed": {"completed", runDetail("completed", "null", ""), 0, "one2J\ntwo\n"},
		"failed":    {"failed", runDetail("failed", `"exit_nonzero"`, ""), 1, "Reason:        exit_nonzero\n"},
		"skipped":   {"skipped", runDetail("skipped", "null", ""), 1, "State:         skipped\n"},
		"waits for an approval": {"waiting_approval", runDetail("waiting_approval", "null", approval), 0, "Approval:      Fix\n" +
			"Branch:        varroa/b\nChange:        commits 1, files 2, lines +4 -2\nExpires:       2026-01-03T03:04:05Z\nDecide at:     https://varroa.example.com/x\n"},
	} {
		polls := 0
		taskServer(t, map[string]http.HandlerFunc{
			"POST " + taskPath + "/review/run": jsonAnswer(202, `{"requestId":"req-1"}`),
			"GET " + taskPath + "/review/runs": func(w http.ResponseWriter, r *http.Request) {
				polls++
				state := "running"
				if polls > 2 {
					state = tc.state
				}
				jsonAnswer(200, `{"items":[`+runBody(state, "", 0)+`],"nextCursor":""}`)(w, r)
			},
			"GET " + taskPath + "/review/runs/" + probeRun: jsonAnswer(200, tc.detail),
		})
		if code, out := taskCommand(t, "run", "acme", "review", "--wait"); code != tc.code || !strings.Contains(out, tc.want) || polls != 3 {
			t.Errorf("%s = %d after %d polls, %s\nwant %d with\n%s", name, code, polls, out, tc.code, tc.want)
		}
	}
}
