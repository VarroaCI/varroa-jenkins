package recordstore

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func TestTaskKindsWithFeatureOff(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	before := fx.rows(t, run)
	fx.deps.AgentTasks = false

	t.Run("The recorder is the last gate", func(t *testing.T) {
		for _, kind := range taskKinds {
			fx.wantRefusal(t, taskRequestOf(kind, run, step), ReasonFeatureOff)
			fx.wantRefusal(t, taskRequestOf(kind, run, uuid.NewString()), ReasonFeatureOff)
		}
		fx.wantSameRows(t, run, before)
	})
}

func TestTaskKindsMakeNoRequest(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)

	t.Run("The dependencies of a handler hold no connection", func(t *testing.T) {
		typ := reflect.TypeFor[AgentTaskDeps]()
		for i := range typ.NumField() {
			switch typ.Field(i).Type {
			case reflect.TypeFor[*bus.Conn](), reflect.TypeFor[*nats.Conn]():
				t.Errorf("AgentTaskDeps.%s is a NATS client", typ.Field(i).Name)
			}
		}
	})

	// The subscriber stands for an agent runner that gives no answer. No worker
	// asks it yet, so the case proves only that no handler sends a message.
	t.Run("No handler asks the agent runner", func(t *testing.T) {
		conn := newTestActionConn(t)
		runner := make([]*nats.Subscription, 0, 2)
		for _, subject := range []string{"agenttasks.>", "agentsessions.>"} {
			sub, err := conn.NATSConn().SubscribeSync(subject)
			if err != nil {
				t.Fatalf("subscribe: %v", err)
			}
			t.Cleanup(func() { _ = sub.Unsubscribe() })
			runner = append(runner, sub)
		}
		mp, _ := newTestMeterProvider(t)
		responder, err := RegisterCrossTenantResponder(mp, conn, fx.pool, nil, nil, nil, fx.deps, nil)
		if err != nil {
			t.Fatalf("register the responder: %v", err)
		}
		t.Cleanup(func() { _ = responder.Unsubscribe() })

		step := uuid.NewString()
		for _, kind := range taskKinds {
			data, err := json.Marshal(taskRequestOf(kind, run, step))
			if err != nil {
				t.Fatalf("encode the request: %v", err)
			}
			msg, err := conn.NATSConn().Request(bus.LedgerCrossTenantSubject, data, crossTenantTimeout)
			if err != nil {
				t.Fatalf("request %s: %v", kind, err)
			}
			var resp CrossTenantResponse
			if err := json.Unmarshal(msg.Data, &resp); err != nil {
				t.Fatalf("decode the answer: %v", err)
			}
			if resp.Task == nil || resp.Task.Admission != taskAdmissionPending {
				t.Fatalf("%s answers %+v, want the admission pending", kind, resp)
			}
		}
		if err := conn.NATSConn().FlushTimeout(5 * time.Second); err != nil {
			t.Fatalf("flush: %v", err)
		}
		for _, sub := range runner {
			if n, _, err := sub.Pending(); err != nil || n != 0 {
				t.Errorf("%s holds %d messages of the recorder (error %v), want none", sub.Subject, n, err)
			}
		}
	})

	t.Run("A task run id in the request changes nothing", func(t *testing.T) {
		other := fx.newRun(t)
		step := fx.reserve(t, other)
		session := fx.link(t, other, step, taskSession{state: "running"})
		data, err := json.Marshal(taskRequestOf(CrossTenantKindTaskStatus, run, step))
		if err != nil {
			t.Fatalf("encode the request: %v", err)
		}
		// A cell can write any key. None of them names a task run.
		payload := strings.TrimSuffix(string(data), "}") +
			fmt.Sprintf(`,"task_run":%q,"session_id":%q,"run_id":%q}`, session, session, session)
		var resp CrossTenantResponse
		if err := json.Unmarshal(handleCrossTenantBytes(nil, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, []byte(payload)), &resp); err != nil {
			t.Fatalf("decode the answer: %v", err)
		}
		if resp.ReasonCode != ReasonNotFound || resp.Task != nil {
			t.Fatalf("answer = %+v, want NOT_FOUND and no task", resp)
		}
	})
}

func TestTaskRequestLimits(t *testing.T) {
	t.Parallel()

	inputs := func(keys, size int) json.RawMessage {
		m := map[string]string{}
		for i := range keys {
			m[fmt.Sprintf("k%02d", i)] = ""
		}
		m["k00"] = strings.Repeat("<", size-3*keys)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("encode inputs: %v", err)
		}
		return out
	}
	no := false
	deps := AgentTaskDeps{AgentTasks: true, Cluster: testCluster}
	run := taskTestRun{id: uuid.New()}
	step := uuid.NewString()
	// longName is an object name of 253 bytes.
	longName := strings.Repeat("a", taskMaxNameBytes)

	tests := []struct {
		name string
		kind string
		edit func(*CrossTenantRequest)
		// want is a part of the message. An empty text means that the request
		// passes.
		want string
	}{
		{"16 keys and 4096 bytes", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = inputs(16, 4096) }, ""},
		{"no inputs and no wait", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs, r.Wait = nil, nil }, ""},
		{"a plain status", CrossTenantKindTaskStatus, func(*CrossTenantRequest) {}, ""},
		{"a plain cancel", CrossTenantKindTaskCancel, func(*CrossTenantRequest) {}, ""},
		{"17 keys", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = inputs(17, 100) }, "inputs"},
		{"4097 bytes", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = inputs(1, 4097) }, "inputs"},
		{"a number in inputs", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = json.RawMessage(`{"a":1}`) }, "inputs"},
		{"a null in inputs", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = json.RawMessage(`{"a":null}`) }, "inputs"},
		{"a list as inputs", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = json.RawMessage(`["a"]`) }, "inputs"},
		{"a NUL in inputs", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Inputs = json.RawMessage(`{"a":"\u0000"}`) }, "inputs"},
		{"a task of another tenant", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "beta/review" }, ""},
		{"a qualified name with long parts", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = longName + "/" + longName }, ""},
		{"a qualified name with a long tenant", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = longName + "a/review" }, "task"},
		{"a qualified name with a long task", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "beta/" + longName + "a" }, "task"},
		{"two separators", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "beta/fix/review" }, "task"},
		{"no tenant before the separator", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "/review" }, "task"},
		{"no task after the separator", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "beta/" }, "task"},
		{"a tenant that is no object name", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "Name one cluster./review" }, "task"},
		{"a task that is no object name", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "beta/re*" }, "task"},
		{"no task", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = "" }, "task"},
		{"a long task", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Task = strings.Repeat("a", 254) }, "task"},
		{"wait false", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Wait = &no }, ""},
		{"a long stage id", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.StageID = strings.Repeat("1", 257) }, "stage_id"},
		{"a join", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.Join, r.JoinID = true, uuid.NewString() }, ""},
		{"a cancel of a join", CrossTenantKindTaskCancel, func(r *CrossTenantRequest) { r.JoinID = uuid.NewString() }, ""},
		{"a join with no id", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.Join = true }, "join"},
		{"a join id with no join", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.JoinID = uuid.NewString() }, "join"},
		{"a join id that is no UUID", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.Join, r.JoinID = true, "j1" }, "join_id"},
		{"a cancel of a join id that is no UUID", CrossTenantKindTaskCancel, func(r *CrossTenantRequest) { r.JoinID = "j1" }, "join_id"},
		{"a cancel with join", CrossTenantKindTaskCancel, func(r *CrossTenantRequest) { r.Join, r.JoinID = true, uuid.NewString() }, "join"},
		{"a start with join", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.Join = true }, "join"},
		{"a start with a join id", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.JoinID = uuid.NewString() }, "join_id"},
		{"a step id with a separator", CrossTenantKindTaskStart, func(r *CrossTenantRequest) { r.StepID = "s1:a2" }, "step_id"},
		{"no step id", CrossTenantKindTaskCancel, func(r *CrossTenantRequest) { r.StepID = "" }, "step_id"},
		{"the attempt 0", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.Attempt = 0 }, "attempt"},
		{"an attempt above the column", CrossTenantKindTaskStatus, func(r *CrossTenantRequest) { r.Attempt = 1 << 31 }, "attempt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := taskRequestOf(tt.kind, run, step)
			tt.edit(&req)
			got := taskRequestRefusal(deps, req)
			if tt.want == "" {
				if got != nil {
					t.Fatalf("refusal = %+v, want none", got)
				}
				return
			}
			if got == nil || got.ReasonCode != ReasonInvalidRequest || !strings.HasPrefix(got.Message, tt.want) {
				t.Fatalf("refusal = %+v, want INVALID_REQUEST for %s", got, tt.want)
			}
			if strings.Contains(got.Message, "beta") {
				t.Fatalf("the message holds the value of the request: %s", got.Message)
			}
		})
	}
}
