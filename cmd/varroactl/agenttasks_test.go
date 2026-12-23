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
	status = http.StatusConflict
	if code, _ := taskCommand(t, "run", "acme", "review"); code != 1 {
		t.Errorf("a refused run = %d, want 1", code)
	}
}

// TestAgentTasksProbe uses the line form of the shim package, so the two forms
// cannot drift apart.
func TestAgentTasksProbe(t *testing.T) {
	interval, start := probePollInterval, probeStartTimeout
	t.Cleanup(func() { probePollInterval, probeStartTimeout = interval, start })
	probePollInterval, probeStartTimeout = time.Millisecond, 10*time.Second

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
	interval, start := probePollInterval, probeStartTimeout
	t.Cleanup(func() { probePollInterval, probeStartTimeout = interval, start })
	probePollInterval, probeStartTimeout = time.Millisecond, 20*time.Millisecond
	taskServer(t, map[string]http.HandlerFunc{
		"POST " + taskPath + "/review/run": jsonAnswer(202, `{"requestId":"req-1"}`),
		"GET " + taskPath + "/review/runs": jsonAnswer(200, `{"items":[],"nextCursor":""}`),
	})
	if code, _ := taskCommand(t, "probe", "acme", "review"); code != 1 {
		t.Errorf("a probe with no run = %d, want 1", code)
	}
}
