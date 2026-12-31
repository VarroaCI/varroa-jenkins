package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// TestNewMuxReadyzFailsBeforeMigrationsFinish asserts /readyz answers
// non-200 while migrations have not finished, and /healthz still
// answers 200.
func TestNewMuxReadyzFailsBeforeMigrationsFinish(t *testing.T) {
	var migrated atomic.Bool // zero value is false
	mux := newMux(&migrated, nil, func() bool { return true }, nil)

	readyRec := httptest.NewRecorder()
	mux.ServeHTTP(readyRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if readyRec.Code == http.StatusOK {
		t.Fatalf("/readyz status = %d, want a non-200 status before migrations finish", readyRec.Code)
	}

	healthRec := httptest.NewRecorder()
	mux.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want %d", healthRec.Code, http.StatusOK)
	}
}

// TestNewMuxReadyzFailsOnDisconnectedBus asserts /readyz answers
// non-200 once migrations finished but the bus is disconnected.
func TestNewMuxReadyzFailsOnDisconnectedBus(t *testing.T) {
	var migrated atomic.Bool
	migrated.Store(true)
	mux := newMux(&migrated, nil, func() bool { return false }, nil)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("/readyz status = %d, want a non-200 status while the bus is disconnected", rec.Code)
	}
}

// TestRunWorkersReturnsNilWhenContextCancelled asserts runWorkers returns
// nil once every one of the four workers returns after the context is
// cancelled: the normal shutdown path, not an early-return failure.
func TestRunWorkersReturnsNilWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	blocker := func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- runWorkers(ctx,
			namedWorker{"ingest", blocker},
			namedWorker{"claim responder", blocker},
			namedWorker{"owner responder", blocker},
			namedWorker{"maintenance", blocker},
			namedWorker{"activity ingest", blocker},
		)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runWorkers returned %v, want nil after a normal context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWorkers did not return after the context was cancelled")
	}
}

// TestRunWorkersCancelsSiblingsWhenOneStopsEarly asserts one worker
// returning before the context is done makes runWorkers cancel the other
// three and return an error naming the worker that stopped.
func TestRunWorkersCancelsSiblingsWhenOneStopsEarly(t *testing.T) {
	var ingestCancelled, ownerCancelled, maintenanceCancelled, activityCancelled atomic.Bool
	watcher := func(flag *atomic.Bool) func(context.Context) error {
		return func(ctx context.Context) error {
			<-ctx.Done()
			flag.Store(true)
			return nil
		}
	}
	deadResponder := func(context.Context) error {
		return errors.New("boom")
	}

	done := make(chan error, 1)
	go func() {
		done <- runWorkers(context.Background(),
			namedWorker{"ingest", watcher(&ingestCancelled)},
			namedWorker{"claim responder", deadResponder},
			namedWorker{"owner responder", watcher(&ownerCancelled)},
			namedWorker{"maintenance", watcher(&maintenanceCancelled)},
			namedWorker{"activity ingest", watcher(&activityCancelled)},
		)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("runWorkers returned nil, want a named error")
		}
		if !strings.Contains(err.Error(), "claim responder") || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("error %v does not name the worker that stopped early and its cause", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWorkers did not return after a worker stopped early")
	}
	if !ingestCancelled.Load() || !ownerCancelled.Load() || !maintenanceCancelled.Load() || !activityCancelled.Load() {
		t.Fatal("runWorkers did not cancel the surviving workers")
	}
}

// TestAwaitShutdownReturnsHTTPServerError binds the listen address first,
// so a real ListenAndServe on it fails, then asserts awaitShutdown
// returns that failure instead of treating it as a normal shutdown.
func TestAwaitShutdownReturnsHTTPServerError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind listener: %v", err)
	}
	defer func() { _ = listener.Close() }()

	occupied := &http.Server{Addr: listener.Addr().String()}
	serverErr := make(chan error, 1)
	go func() {
		if err := occupied.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	workerDone := make(chan error, 1)
	workerReceived, got := awaitShutdown(context.Background(), serverErr, workerDone)
	if got == nil {
		t.Fatal("awaitShutdown returned nil, want the occupied-address error")
	}
	if workerReceived {
		t.Fatal("awaitShutdown reported workerReceived=true for an HTTP server error")
	}
}

// TestAwaitShutdownReturnsNilOnContextDone asserts the normal shutdown
// signal produces no error and no worker read.
func TestAwaitShutdownReturnsNilOnContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	workerReceived, got := awaitShutdown(ctx, make(chan error, 1), make(chan error, 1))
	if got != nil {
		t.Fatalf("awaitShutdown returned %v, want nil", got)
	}
	if workerReceived {
		t.Fatal("awaitShutdown reported workerReceived=true for a context cancellation")
	}
}

// TestConfigConfirmedGoneGraceFallback asserts a zero field resolves to
// the package default. main applies the environment default, but every
// other Config construction would otherwise run a zero grace on the
// placement-liveness and tenant-sync seams, which counts an instance
// gone the moment the operator clears it.
func TestConfigConfirmedGoneGraceFallback(t *testing.T) {
	cases := []struct {
		name  string
		field time.Duration
		want  time.Duration
	}{
		{name: "zero takes the default", field: 0, want: recordstore.DefaultConfirmedGoneGrace},
		{name: "negative takes the default", field: -5 * time.Second, want: recordstore.DefaultConfirmedGoneGrace},
		{name: "a set value is kept", field: 90 * time.Second, want: 90 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{ConfirmedGoneGrace: tc.field}
			if got := cfg.confirmedGoneGrace(); got != tc.want {
				t.Fatalf("confirmedGoneGrace() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWireGrantHoldWiresTheLedger asserts run's wiring helper turns the
// ledger's grant hold on. A ledger without the hold grants a repeat claim
// from another instance while the stored grant can still be building.
func TestWireGrantHoldWiresTheLedger(t *testing.T) {
	ledger := recordstore.NewLedger(nil, nil)
	if ledger.GrantHoldWired() {
		t.Fatal("a new ledger holds the grant hold before the wiring")
	}
	wireGrantHold(ledger, nil, Config{})
	if !ledger.GrantHoldWired() {
		t.Fatal("wireGrantHold did not wire the grant hold")
	}
}

// TestDashboardURLFromEnv asserts VARROA_DASHBOARD_URL is read as given, and
// that an unset variable yields the empty string, which omits the payload url.
func TestDashboardURLFromEnv(t *testing.T) {
	t.Setenv("VARROA_DASHBOARD_URL", "https://varroa.example.test")
	if got := dashboardURLFromEnv(); got != "https://varroa.example.test" {
		t.Fatalf("dashboardURLFromEnv() = %q", got)
	}
	t.Setenv("VARROA_DASHBOARD_URL", "")
	if got := dashboardURLFromEnv(); got != "" {
		t.Fatalf("empty variable: dashboardURLFromEnv() = %q, want empty", got)
	}
}

// TestAgentTaskDepsFromTheEnvironment asserts that only the value 1 turns the
// agent task kinds on, and that the responder gets the cluster of the recorder.
func TestAgentTaskDepsFromTheEnvironment(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "": false, "0": false, "true": false} {
		t.Setenv("VARROA_AGENT_TASKS", value)
		if got := agentTasksFromEnv(); got != want {
			t.Errorf("agentTasksFromEnv() with %q = %v, want %v", value, got, want)
		}
	}
	nudged := false
	deps := agentTaskDeps(Config{AgentTasks: true, ClusterName: "core", DashboardURL: "https://varroa.example.test"}, func() { nudged = true })
	deps.OnReservation()
	if !nudged || !deps.AgentTasks || deps.Cluster != "core" || deps.DashboardURL != "https://varroa.example.test" {
		t.Errorf("agentTaskDeps() = %+v", deps)
	}
}

// TestTaskNotifierFollowsTheSignal asserts that the maintenance round gets a
// notifier for its link work only with the feature on.
func TestTaskNotifierFollowsTheSignal(t *testing.T) {
	notifier := recordstore.NewRunNotifier(nil, slog.New(slog.DiscardHandler))
	if got := taskNotifier(Config{AgentTasks: true}, notifier); got != notifier {
		t.Error("with the feature on, the round has no notifier")
	}
	if got := taskNotifier(Config{}, notifier); got != nil {
		t.Error("with the feature off, the round has a notifier")
	}
}

// recordingMeters records each request for a meter and the name of each gauge.
type recordingMeters struct {
	noop.MeterProvider
	meters int
	gauges []string
}

func (r *recordingMeters) Meter(string, ...metric.MeterOption) metric.Meter {
	r.meters++
	return recordingMeter{provider: r}
}

type recordingMeter struct {
	noop.Meter
	provider *recordingMeters
}

func (m recordingMeter) Float64ObservableGauge(name string, _ ...metric.Float64ObservableGaugeOption) (metric.Float64ObservableGauge, error) {
	m.provider.gauges = append(m.provider.gauges, name)
	return noop.Float64ObservableGauge{}, nil
}

// TestAgentTaskWorkers starts the workers of the agent tasks for each value of the
// signal. The database gives no answer, and no worker may stop for that reason.
func TestAgentTaskWorkers(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for signal, on := range map[string]bool{"": false, "0": false, "true": false, "1": true} {
		t.Run("signal "+signal, func(t *testing.T) {
			t.Setenv("VARROA_AGENT_TASKS", signal)
			srv := bustest.StartDenyServer(t)
			connect := func(user, pass, inbox string) *bus.Conn {
				conn, err := bus.Connect(srv.URL(), bus.Config{Username: user, Password: pass, InboxPrefix: inbox})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(conn.Close)
				return conn
			}
			client := connect(bustest.ClientUser, bustest.ClientPassword, "_INBOX_agentrunner")
			// A server with a subscriber that gives no answer lets the request time out.
			subscribed := func(cluster string) bool {
				_, err := client.Request(bus.AgentSessionSubject(cluster, "acme"), []byte(`{"kind":"assistant"}`), 100*time.Millisecond)
				return !bus.IsNoResponder(err)
			}
			meters := &recordingMeters{}
			cfg := Config{AgentTasks: agentTasksFromEnv(), ClusterName: "core"}
			workers, nudge, err := agentTaskWorkers(cfg, recordstore.TaskWorkerDeps{
				Pool: pool, Conn: connect(bustest.RestrictedUser, bustest.RestrictedPassword, "_INBOX_recorder"),
				Cluster: cfg.ClusterName, Logger: slog.New(slog.DiscardHandler),
			}, meters)
			if err != nil {
				t.Fatal(err)
			}
			if !on {
				// Each instrument needs a meter, so no meter means no instrument of any kind.
				if meters.meters != 0 || len(meters.gauges) != 0 {
					t.Errorf("with the feature off: %d meters, gauges %v", meters.meters, meters.gauges)
				}
				if workers != nil || nudge != nil || subscribed("core") {
					t.Errorf("the feature off has %d workers", len(workers))
				}
				return
			}
			wantGauges := []string{"recorder_agent_task_oldest_ask_seconds", "recorder_agent_task_oldest_cancel_seconds"}
			if !slices.Equal(meters.gauges, wantGauges) {
				t.Errorf("gauges = %v, want %v", meters.gauges, wantGauges)
			}
			if len(workers) != 4 || nudge == nil {
				t.Fatalf("workers = %d, want 4 and a nudge", len(workers))
			}
			nudge()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runWorkers(ctx, workers...) }()
			bustest.Eventually(t, "the recorder does not subscribe to the notices", func() bool { return subscribed("core") })
			if subscribed("member-b") {
				t.Error("the recorder reads the notices of another cluster")
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("a worker stopped early: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the workers do not stop")
			}
			bustest.Eventually(t, "the subscription stays", func() bool { return !subscribed("core") })
		})
	}
}

// TestWireActivityPublisherWiresIngestAndBackstop guards the recorder's
// activity wiring. A missed call would leave the ingest path or the backstop
// round with no publisher, and they would then publish no activity at all.
func TestWireActivityPublisherWiresIngestAndBackstop(t *testing.T) {
	t.Parallel()

	pub := activity.NewPublisher("core", nil)
	ingester := recordstore.NewIngester(nil, nil, nil)
	var cfg recordstore.BackstopConfig
	wireActivityPublisher(ingester, &cfg, pub)

	if ingester.ActivityPublisher() != pub {
		t.Fatal("the ingester did not receive the activity publisher")
	}
	if cfg.ActivityPublisher != pub {
		t.Fatal("the backstop config did not receive the activity publisher")
	}
}

// startIdentityWorkers starts the identity workers of a recorder on a server that
// denies the subjects of deny, and returns the server, one connection of a
// requester for each kind, and the check for /readyz. The test fails when a
// worker stops before the end of the test.
func startIdentityWorkers(t *testing.T, cfg *IdentityConfig, deny ...string) (*bustest.DenyServer, map[string]*bus.Conn, func() bool) {
	t.Helper()
	srv := bustest.StartDenyServer(t, deny...)
	connect := func(user, pass, inbox string) *bus.Conn {
		conn, err := bus.Connect(srv.URL(), bus.Config{Username: user, Password: pass, InboxPrefix: inbox})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	workers, ready, err := identityWorkers(cfg, nil, connect(bustest.RestrictedUser, bustest.RestrictedPassword, "_INBOX_recorder"),
		noop.NewMeterProvider().Meter("test"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWorkers(ctx, workers...) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("a worker stopped early: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the workers do not stop")
		}
	})
	clients := map[string]*bus.Conn{}
	for kind, inbox := range map[string]string{
		bus.IdentityKindCell: "_INBOX_gateway", bus.IdentityKindOperator: "_INBOX_operator", bus.IdentityKindAssistant: "_INBOX_bff",
	} {
		clients[kind] = connect(bustest.ClientUser, bustest.ClientPassword, inbox)
	}
	if (cfg == nil) != (len(workers) == 0) {
		t.Errorf("%d identity workers with the settings %v", len(workers), cfg)
	}
	return srv, clients, ready
}

// askIdentity sends one request for the public keys.
func askIdentity(clients map[string]*bus.Conn, kind string) (identity.Reply, error) {
	data, err := json.Marshal(identity.Request{PublicKeys: true})
	if err != nil {
		return identity.Reply{}, err
	}
	msg, err := clients[kind].Request(bus.LedgerIdentitySubject("core", kind), data, time.Second)
	if err != nil {
		return identity.Reply{}, err
	}
	return identity.DecodeReply(msg.Data)
}

var identityKinds = []string{bus.IdentityKindCell, bus.IdentityKindOperator, bus.IdentityKindAssistant}

func TestRecorderFeatureOff(t *testing.T) {
	t.Setenv("VARROA_IDENTITY_KEYS_DIR", t.TempDir())
	t.Setenv("VARROA_IDENTITY_ISSUER", "https://varroa.example.test/api/v1/identity")
	t.Setenv("VARROA_IDENTITY_AUDIENCE", "varroa")
	for _, signal := range []string{"", "0", "true"} {
		t.Setenv("VARROA_SECRETS_ENGINE", signal)
		cfg, err := identityConfigFromEnv()
		if cfg != nil || err != nil {
			t.Fatalf("the signal %q: %+v, %v, want the feature off", signal, cfg, err)
		}
	}
	// A nil check leaves /readyz as it is without the feature.
	_, client, ready := startIdentityWorkers(t, nil)
	if ready != nil {
		t.Error("/readyz has an identity check with the feature off")
	}
	if code := readyzCode(t, ready); code != http.StatusOK {
		t.Errorf("/readyz = %d with the feature off", code)
	}
	for _, kind := range identityKinds {
		if _, err := askIdentity(client, kind); !bus.IsNoResponder(err) {
			t.Errorf("%s: %v, want no subscription", kind, err)
		}
	}

	t.Setenv("VARROA_SECRETS_ENGINE", "1")
	if cfg, err := identityConfigFromEnv(); err != nil || cfg == nil || cfg.Audience != "varroa" {
		t.Errorf("the feature on: %+v, %v", cfg, err)
	}
	t.Setenv("VARROA_IDENTITY_ISSUER", "")
	if _, err := identityConfigFromEnv(); err == nil {
		t.Error("the feature on with no issuer is no error")
	}
}

func TestRecorderStartsWithNoKeys(t *testing.T) {
	cfg := &IdentityConfig{KeysDir: t.TempDir() + "/absent", Issuer: "https://varroa.example.test/api/v1/identity", Audience: "varroa"}
	_, client, _ := startIdentityWorkers(t, cfg)
	bustest.Eventually(t, "the recorder does not answer", func() bool {
		reply, err := askIdentity(client, bus.IdentityKindOperator)
		return err == nil && reply.Reason == identity.ReasonUnavailable
	})
}

func TestIdentitySubscriptionAfterDeny(t *testing.T) {
	deny := make([]string, 0, len(identityKinds))
	for _, kind := range identityKinds {
		deny = append(deny, bus.LedgerIdentitySubject("*", kind))
	}
	cfg := &IdentityConfig{KeysDir: t.TempDir(), Issuer: "https://varroa.example.test/api/v1/identity", Audience: "varroa"}
	srv, client, _ := startIdentityWorkers(t, cfg, deny...)
	for _, kind := range identityKinds {
		if _, err := askIdentity(client, kind); err == nil {
			t.Errorf("%s: a denied responder answers", kind)
		}
	}
	srv.SetDeny()
	for _, kind := range identityKinds {
		bustest.Eventually(t, kind+" gets no subscription after the grant", func() bool {
			_, err := askIdentity(client, kind)
			return err == nil
		})
	}
	// A later reload that removes the grant is not an end either.
	srv.SetDeny(deny...)
	bustest.Eventually(t, "the grant is still there", func() bool {
		_, err := askIdentity(client, bus.IdentityKindCell)
		return err != nil
	})
	srv.SetDeny()
	bustest.Eventually(t, "no new subscription after the second reload", func() bool {
		_, err := askIdentity(client, bus.IdentityKindCell)
		return err == nil
	})
}

// TestIdentityWorkersLogNoKey pins that the log of the start holds no byte of a
// key file that is not usable.
func TestIdentityWorkersLogNoKey(t *testing.T) {
	const text = "not-a-key-3f9a"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, identity.FileCurrent), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if _, _, err := identityWorkers(&IdentityConfig{KeysDir: dir}, nil, nil, noop.NewMeterProvider().Meter("test"), slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	if log.Len() == 0 || strings.Contains(log.String(), text) {
		t.Errorf("the log is empty or holds the file: %s", log.String())
	}
}
