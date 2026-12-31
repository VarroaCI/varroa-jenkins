package main

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// post sends one POST to a loopback path. An empty token sends no header.
func (m *taskMite) post(t *testing.T, path, token, body string) (int, string) {
	t.Helper()
	resp := m.do(t, http.MethodPost, path, token, body)
	return resp.status, resp.body
}

type loopbackAnswer struct {
	status int
	header http.Header
	body   string
}

func (m *taskMite) do(t *testing.T, method, path, token, body string) loopbackAnswer {
	t.Helper()
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", m.port, path), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	header := resp.Header.Clone()
	header.Del("Date")
	return loopbackAnswer{resp.StatusCode, header, string(raw)}
}

// taskRoutes maps each task path to its only kind.
var taskRoutes = map[string]string{
	"/v1/cross-tenant/task/start":  "task_start",
	"/v1/cross-tenant/task/status": "task_status",
	"/v1/cross-tenant/task/cancel": "task_cancel",
}

func TestTaskRoutes(t *testing.T) {
	withState := func(t *testing.T, on bool) *taskMite {
		t.Helper()
		m := newTaskMite(t)
		m.connect(t)
		m.storeAgentTasksState(&mitev1.AgentTasksState{Enabled: on})
		return m
	}

	t.Run("A start goes to the gateway", func(t *testing.T) {
		m := withState(t, true)
		for path, kind := range taskRoutes {
			before := len(m.messages())
			body := `{"kind":"` + kind + `","caller_job_path":"payments/deploy","caller_instance":"any"}`
			status, answer := m.post(t, path, m.loopbackToken, body)
			if status != http.StatusOK || answer != taskReply {
				t.Errorf("%s gives %d and %s, want the payload of the recorder", path, status, answer)
			}
			sent := m.messages()[before:]
			if len(sent) != 1 || sent[0].GetCrossTenantRequest() == nil {
				t.Fatalf("%s: the mite sent %d messages, want one request", path, len(sent))
			}
			if req := sent[0].GetCrossTenantRequest(); req.Kind != kind || req.PayloadJson != body {
				t.Errorf("%s: the request has the kind %s and the payload %s", path, req.Kind, req.PayloadJson)
			}
		}
	})

	forwardedNone := func(t *testing.T, m *taskMite) {
		t.Helper()
		if sent := m.messages(); len(sent) != 0 {
			t.Errorf("the mite forwarded %d messages, want none", len(sent))
		}
	}

	t.Run("A cell with the feature off has no route", func(t *testing.T) {
		m := withState(t, false)
		for path, kind := range taskRoutes {
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				for name, token := range map[string]string{"with a token": m.loopbackToken, "with no token": ""} {
					body := `{"kind":"` + kind + `"}`
					want, got := m.do(t, method, "/v1/none", token, body), m.do(t, method, path, token, body)
					if want.status != http.StatusNotFound || got.status != want.status || got.body != want.body ||
						!maps.EqualFunc(got.header, want.header, func(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }) {
						t.Errorf("%s %s %s gives %+v, and an unknown path gives %+v", method, path, name, got, want)
					}
				}
			}
		}
		forwardedNone(t, m)
	})

	t.Run("A new mite process does not know the state", func(t *testing.T) {
		m := newTaskMite(t)
		send, _ := m.connect(t)
		for path, kind := range taskRoutes {
			got := m.do(t, http.MethodPost, path, m.loopbackToken, `{"kind":"`+kind+`"}`)
			if got.status != http.StatusServiceUnavailable || got.body != `{"code":"UNAVAILABLE"}` ||
				got.header.Get("Content-Type") != "application/json" {
				t.Errorf("%s with the token gives %+v, want 503 and the code UNAVAILABLE", path, got)
			}
			for _, token := range []string{"", "the token of the last process"} {
				if status, _ := m.post(t, path, token, `{"kind":"`+kind+`"}`); status != http.StatusUnauthorized {
					t.Errorf("%s with the token %q gives %d, want 401", path, token, status)
				}
			}
		}
		forwardedNone(t, m)
		send(taskStateMessage(true))
		if status, _ := m.post(t, "/v1/cross-tenant/task/status", m.loopbackToken, `{"kind":"task_status"}`); status != http.StatusOK {
			t.Errorf("a task_status after the state on gives %d", status)
		}
		if sent := m.messages(); len(sent) != 1 || sent[0].GetCrossTenantRequest().Kind != "task_status" {
			t.Errorf("the mite sent %d messages, want one task_status", len(sent))
		}
	})

	t.Run("A kind on the wrong route is refused", func(t *testing.T) {
		m := withState(t, true)
		paths := map[string]string{
			"/v1/cross-tenant/build": "build", "/v1/cross-tenant/status": "status",
			"/v1/cross-tenant/artifact": "artifact_list", "/v1/cross-tenant/lock": "lock_acquire",
		}
		maps.Copy(paths, taskRoutes)
		for path := range paths {
			for other, kind := range paths {
				_, own := taskRoutes[path]
				_, task := taskRoutes[other]
				if path == other || (!own && !task) {
					continue
				}
				if status, _ := m.post(t, path, m.loopbackToken, `{"kind":"`+kind+`"}`); status != http.StatusBadRequest {
					t.Errorf("the kind %s on %s gives %d, want 400", kind, path, status)
				}
			}
		}
		for path := range taskRoutes {
			if status, _ := m.post(t, path, m.loopbackToken, `{`); status != http.StatusBadRequest {
				t.Errorf("a body that does not decode gives %d on %s, want 400", status, path)
			}
		}
		forwardedNone(t, m)
	})

	t.Run("A caller with no token gets nothing", func(t *testing.T) {
		m := withState(t, true)
		for path, kind := range taskRoutes {
			for _, token := range []string{"", "wrong"} {
				if status, _ := m.post(t, path, token, `{"kind":"`+kind+`"}`); status != http.StatusUnauthorized {
					t.Errorf("%s with the token %q gives %d, want 401", path, token, status)
				}
			}
		}
		forwardedNone(t, m)
	})
}
