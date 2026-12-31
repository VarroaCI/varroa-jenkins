package mite

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/grpc"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/testdb"
)

const (
	taskPathCell     = "cell"
	taskPathTenant   = "payments"
	taskPathJob      = "payments/deploy"
	taskPathInstance = "uid-1"
)

// startTaskPathNATS starts a server with the grants of the gateway and of the recorder
// that this path uses, from charts/varroa/templates/nats-auth-config.yaml with
// agentTasks.enabled. A client with no name gets each right.
func startTaskPathNATS(t *testing.T) *server.Server {
	t.Helper()
	user := func(name string, publish, subscribe []string) *server.User {
		return &server.User{Username: name, Password: name, Permissions: &server.Permissions{
			Publish:   &server.SubjectPermission{Allow: publish},
			Subscribe: &server.SubjectPermission{Allow: subscribe},
		}}
	}
	srv, err := server.NewServer(&server.Options{
		Port: -1, JetStream: true, StoreDir: t.TempDir(), NoAuthUser: "test",
		Users: []*server.User{
			user("test", []string{">"}, []string{">"}),
			user("gateway", []string{"varroa.ledger.crosstenant"}, []string{"mite.*.*.*.desired", "_INBOX_gateway.>"}),
			user("recorder", []string{"_INBOX_gateway.>", "agenttasks.pipeline.>", "$JS.API.INFO"},
				[]string{"varroa.ledger.crosstenant", "agentsessions.>", "_INBOX_recorder.>"}),
		},
	})
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

func connectTaskPath(t *testing.T, srv *server.Server, user string) *bus.Conn {
	t.Helper()
	conn, err := bus.Connect(srv.ClientURL(), bus.Config{Username: user, Password: user, InboxPrefix: "_INBOX_" + user})
	if err != nil {
		t.Fatalf("connect %s: %v", user, err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// startTaskPathGateway starts the real gateway with the feature on. Its cell hosts
// taskPathTenant, and its requests use the grants of the user gateway.
func startTaskPathGateway(t *testing.T, srv *server.Server) (*bus.Conn, *grpc.ClientConn) {
	t.Helper()
	store := crdstore.NewFake()
	seedCellController(t, store, taskPathCell, true)
	seedPlacedTenant(t, store, taskPathTenant, testCellNamespace, taskPathCell, 1)
	ledger := connectTaskPath(t, srv, "gateway")
	busConn, lis, certAuth := startGatewayWithCA(t, srv.ClientURL(), func(h *BusHandler) {
		h.AgentTasks = true
		h.ledger = ledger
		h.tenantResolver = NewCellTenantResolver(store)
	})
	return busConn, dialWithMiteCertCellInstance(t, lis.Addr().String(), certAuth, taskPathCell, testCellNamespace, taskPathInstance)
}

// seedTaskPathRun stores a live run of taskPathJob that the cell owns, with its start
// mark and its provenance record and with no stored state.
func seedTaskPathRun(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, cell_instance, rehydrated_instance, pending_jobs)
		VALUES ($1, $2, $3, $4, 1, $5, $5, 'null'::jsonb)`, bus.DefaultCluster, taskPathTenant, testCellNamespace, taskPathCell, taskPathInstance)

	runID := uuid.Must(uuid.NewV7()).String()
	key := "manual:" + runID
	if got := recordstore.NewLedger(pool, nil).Claim(ctx, recordstore.ClaimRequest{
		IntentKey: key, RunID: runID, Cluster: bus.DefaultCluster, Namespace: testCellNamespace, Cell: taskPathCell,
		CellInstance: taskPathInstance, Tenant: taskPathTenant, JobPath: taskPathJob, Actor: "tester",
		PlacementGeneration: 1, RequestedAt: time.Now().UTC(),
	}); got.RunID != runID {
		t.Fatalf("claim: %+v", got)
	}
	ingest := recordstore.NewIngester(pool, nil, nil)
	for kind, payload := range map[string]any{
		recordstore.KindRunStarted: recordstore.RunStartedPayload{},
		recordstore.KindRunProvenance: recordstore.RunProvenancePayload{
			BuildClass: "not_change_request", SourceBranch: "main", RevisionDecision: "trusted",
			TrustedRepository: "https://git.example.com/acme/app", TrustedRef: "refs/heads/main", TrustedCommit: "aaa111"},
	} {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ingest.Apply(ctx, recordstore.IngestEnvelope{
			SchemaVersion: 1, Kind: kind, RunID: runID, IntentKey: key, Cluster: bus.DefaultCluster, Namespace: testCellNamespace,
			Cell: taskPathCell, CellInstance: taskPathInstance, Tenant: taskPathTenant, JobPath: taskPathJob,
			OccurredAt: time.Now().UTC(), Payload: raw,
		}); err != nil {
			t.Fatalf("apply %s: %v", kind, err)
		}
	}
	exec(`UPDATE varroa.run_intents SET start_marked_at = now() WHERE run_id = $1`, runID)
	return runID
}

// TestTaskKindsReachTheRecorder calls the three kinds over a real stream, the real
// relay, and the real responder of the recorder, with the grants of the chart.
func TestTaskKindsReachTheRecorder(t *testing.T) {
	pool, _ := testdb.FreshDB(t)
	runID := seedTaskPathRun(t, pool)
	srv := startTaskPathNATS(t)
	responder, err := recordstore.RegisterCrossTenantResponder(noop.NewMeterProvider(), connectTaskPath(t, srv, "recorder"), pool, nil, nil, nil,
		recordstore.AgentTaskDeps{AgentTasks: true, Cluster: bus.DefaultCluster}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = responder.Unsubscribe() })
	_, conn := startTaskPathGateway(t, srv)
	stream, msgs := openOperatorStream(t, conn, taskPathCell, testCellNamespace)

	next := uint64(0)
	call := func(kind, step string, more map[string]any) recordstore.CrossTenantResponse {
		t.Helper()
		next++
		// The false instance proves that the owner check reads the certificate.
		body := map[string]any{"kind": kind, "caller_job_path": taskPathJob, "caller_run_id": runID,
			"caller_instance": "uid-2", "step_id": step, "attempt": 1}
		for field, value := range more {
			body[field] = value
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_CrossTenantRequest{CrossTenantRequest: &mitev1.CrossTenantRequest{
			RequestId: crossTenantRequestID(next), Kind: kind, PayloadJson: string(raw)}}}); err != nil {
			t.Fatal(err)
		}
		answer := awaitOperatorMessage(t, msgs, "the answer to "+kind, func(m *mitev1.OperatorMessage) bool { return m.GetCrossTenantResponse() != nil })
		var got recordstore.CrossTenantResponse
		if err := json.Unmarshal([]byte(answer.GetCrossTenantResponse().PayloadJson), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	rows := func(where string) (n int) {
		t.Helper()
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM varroa.run_agent_tasks WHERE run_id = $1`+where, runID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	step := uuid.NewString()
	start := call("task_start", step, map[string]any{"task": "review", "wait": true, "state_epoch": 1737000000000, "state_generation": 1})
	if want := "the stored state of run " + runID + " does not hold this step yet"; start.ReasonCode != recordstore.ReasonNotReady || start.Message != want {
		t.Fatalf("a task_start with no checkpoint gives %+v, want NOT_READY for the stored state", start)
	}
	if n := rows(""); n != 0 {
		t.Fatalf("the refused start left %d rows", n)
	}
	if got := call("task_status", step, nil); got.ReasonCode != recordstore.ReasonNotFound {
		t.Errorf("a task_status of a step with no row gives %+v, want NOT_FOUND", got)
	}
	if got := call("task_cancel", step, nil); got.ReasonCode != "" || got.Task == nil || got.Task.Admission != "cancelled" {
		t.Errorf("a task_cancel before its start gives %+v, want the admission cancelled", got)
	}
	if all, marker := rows(""), rows(` AND admission = 'cancelled' AND request IS NULL`); all != 1 || marker != 1 {
		t.Errorf("%d rows and %d marker rows, want one marker row", all, marker)
	}
}

// earlierMiteCodec decodes an operator message as a mite of the release before
// agent_tasks_state. That decoder does not know the key, so the codec gives the key a
// name that the present decoder does not know.
type earlierMiteCodec struct{}

func (earlierMiteCodec) Name() string                  { return "proto" }
func (earlierMiteCodec) Marshal(v any) ([]byte, error) { return json.Marshal(v) }
func (earlierMiteCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(bytes.ReplaceAll(data, []byte(`"agent_tasks_state"`), []byte(`"a_later_field"`)), v)
}

func TestMixedVersionsOfThePath(t *testing.T) {
	t.Run("a mite that does not know the message keeps its stream", func(t *testing.T) {
		busConn, conn := startTaskPathGateway(t, startTaskPathNATS(t))
		stream, err := mitev1.NewMiteClient(conn).CommandStream(t.Context(), grpc.ForceCodec(earlierMiteCodec{}))
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_Hello{
			Hello: &mitev1.Hello{ControllerName: taskPathCell, Namespace: testCellNamespace, Version: "earlier"}}}); err != nil {
			t.Fatal(err)
		}
		// offerToMite needs the confirm of the gateway, so the operator sees a delivery.
		offerToMite(t, busConn, testCellNamespace, taskPathCell, &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_AgentTasksState{
			AgentTasksState: &mitev1.AgentTasksState{Enabled: true}}})
		if got := recvOperator(t, stream); got.Message != nil {
			t.Fatalf("the earlier mite reads %T", got.Message)
		}
		offerToMite(t, busConn, testCellNamespace, taskPathCell, &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{
			DesiredState: &mitev1.DesiredStateCommand{CommandId: "next"}}})
		if got := recvOperator(t, stream).GetDesiredState(); got == nil || got.CommandId != "next" {
			t.Fatalf("the next message is %+v, want the desired state on the same stream", got)
		}
	})

	t.Run("an earlier gateway refuses a task kind", func(t *testing.T) {
		// The eight kinds are the closed set of a gateway of an earlier release.
		task := crossTenantTaskKinds
		crossTenantTaskKinds = nil
		t.Cleanup(func() { crossTenantTaskKinds = task })

		srv := startTaskPathNATS(t)
		requests := make(chan string, 8)
		if _, err := connectTaskPath(t, srv, "recorder").NATSConn().Subscribe(bus.LedgerCrossTenantSubject, func(m *nats.Msg) {
			var body struct{ Kind string }
			_ = json.Unmarshal(m.Data, &body)
			requests <- body.Kind
			_ = m.Respond([]byte(`{}`))
		}); err != nil {
			t.Fatal(err)
		}
		_, conn := startTaskPathGateway(t, srv)
		stream, msgs := openOperatorStream(t, conn, taskPathCell, testCellNamespace)
		// The build comes last and reaches the bus, so it proves that the subscription
		// lives and that no task kind came before it.
		for _, kind := range []string{"task_start", "task_status", "task_cancel", "build"} {
			if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_CrossTenantRequest{CrossTenantRequest: &mitev1.CrossTenantRequest{
				Kind: kind, PayloadJson: `{"caller_job_path":"` + taskPathJob + `"}`}}}); err != nil {
				t.Fatal(err)
			}
			answer := awaitOperatorMessage(t, msgs, "the answer to "+kind, func(m *mitev1.OperatorMessage) bool {
				return m.GetCrossTenantResponse() != nil
			}).GetCrossTenantResponse()
			want := `{"kind":"` + kind + `","error":"unknown cross-tenant request kind","code":"INTERNAL"}`
			if kind == "build" {
				want = `{}`
			}
			if answer.PayloadJson != want {
				t.Errorf("%s gives %s, want %s", kind, answer.PayloadJson, want)
			}
		}
		var got []string
		for len(requests) > 0 {
			got = append(got, <-requests)
		}
		if !slices.Equal(got, []string{"build"}) {
			t.Errorf("the requests on the bus are %v, want the build alone", got)
		}
	})
}
