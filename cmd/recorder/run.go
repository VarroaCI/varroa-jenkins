package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/pgdial"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
)

// httpShutdownTimeout bounds how long run waits for in-flight HTTP
// requests to finish during shutdown.
const httpShutdownTimeout = 10 * time.Second

// Config carries every value run needs to start the recorder.
type Config struct {
	Listen             string
	RecordStoreDSN     string
	BlobStoreURL       string
	BusURL             string
	BusUser            string
	BusPassword        string
	BusPassFile        string
	BusCAFile          string
	ClusterName        string
	JetStreamReplicas  int
	RetentionRuns      time.Duration
	RetentionLogs      time.Duration
	RetentionArtifacts time.Duration
	RetentionActivity  time.Duration
	// RetentionRestartSource is VARROA_RETENTION_RESTART_SOURCE, already
	// clamped to RetentionRuns.
	RetentionRestartSource time.Duration
	FinalizeWait           time.Duration
	// SweepMaxPending is VARROA_SWEEP_MAX_PENDING, the interrupted
	// sweep's consumer-freshness gate (design D9, task 9.6a).
	SweepMaxPending uint64
	// ConfirmedGoneGrace is VARROA_RECORDSTORE_CONFIRMED_GONE_GRACE, the
	// wait a pod-read confirmation serves before the recorder counts the
	// instance gone.
	ConfirmedGoneGrace time.Duration
	// DashboardURL is VARROA_DASHBOARD_URL, the base URL a completion
	// webhook payload uses to link a run. An empty value omits the link.
	DashboardURL string
	// AgentTasks is true when VARROA_AGENT_TASKS is 1. With false, the
	// recorder answers FEATURE_OFF to each task kind.
	AgentTasks bool
	// Identity holds the settings of the identity signer. Nil is a recorder with
	// the secrets engine off: it has no identity subscription.
	Identity *IdentityConfig
	Logger   *slog.Logger
}

// IdentityConfig holds the settings of the identity signer.
type IdentityConfig struct {
	// KeysDir is the directory of the mounted key Secret. It can be empty.
	KeysDir  string
	Issuer   string
	Audience string
}

// confirmedGoneGrace resolves the grace once for every seam that reads
// it. A zero field applies the package default, so a Config built
// without main's own environment parsing never runs a zero grace, which
// would count an instance gone the moment the operator clears it. It
// mirrors recordstore.BackstopConfig's own fallback.
func (cfg Config) confirmedGoneGrace() time.Duration {
	if cfg.ConfirmedGoneGrace > 0 {
		return cfg.ConfirmedGoneGrace
	}
	return recordstore.DefaultConfirmedGoneGrace
}

// wireGrantHold wires the ledger's grant hold with the confirmed-gone
// grace and the backlog bound the interrupted sweep also reads. run is
// its only caller, and a Ledger without it holds no repeat claim.
func wireGrantHold(ledger *recordstore.Ledger, busConn *bus.Conn, cfg Config) {
	ledger.SetGrantHold(busConn, cfg.confirmedGoneGrace(), cfg.SweepMaxPending)
}

// wireActivityPublisher gives the ingest path and the backstop round the
// recorder's activity publisher. Without it, both write activity rows and publish nothing.
func wireActivityPublisher(ingester *recordstore.Ingester, backstop *recordstore.BackstopConfig, p *activity.Publisher) {
	ingester.SetActivityPublisher(p)
	backstop.ActivityPublisher = p
}

// agentTaskDeps gives the settings of the task kinds to the cross-tenant
// responder. onReservation can be nil.
func agentTaskDeps(cfg Config, onReservation func()) recordstore.AgentTaskDeps {
	return recordstore.AgentTaskDeps{
		AgentTasks: cfg.AgentTasks, Cluster: cfg.ClusterName, DashboardURL: cfg.DashboardURL,
		OnReservation: onReservation,
	}
}

// taskNotifier gives the notifier of the link work in the maintenance round. The
// work also runs with the feature off, and it then publishes no task notification.
func taskNotifier(cfg Config, notifier *recordstore.RunNotifier) *recordstore.RunNotifier {
	if !cfg.AgentTasks {
		return nil
	}
	return notifier
}

// agentTaskWorkers returns the workers of the agent tasks, and the function that
// asks for a look at a new reservation. With the feature off, both are nil: the
// recorder then has no subscription, no round, no request, and no gauge of it.
func agentTaskWorkers(cfg Config, deps recordstore.TaskWorkerDeps, mp metric.MeterProvider) ([]namedWorker, func(), error) {
	if !cfg.AgentTasks {
		return nil, nil, nil
	}
	if err := recordstore.RegisterTaskMetrics(mp, deps.Pool); err != nil {
		return nil, nil, fmt.Errorf("register agent task metrics: %w", err)
	}
	starts := recordstore.NewTaskStartWorker(deps)
	cancels := recordstore.NewTaskCancelWorker(deps)
	round := recordstore.TaskLinkConfig{
		ConfirmedGoneGrace: cfg.confirmedGoneGrace(), Runs: deps.Runs, Cancels: cancels, Logger: deps.Logger,
	}
	untilDone := func(run func(context.Context)) func(context.Context) error {
		return func(ctx context.Context) error {
			run(ctx)
			return nil
		}
	}
	return []namedWorker{
		{"agent task starts", untilDone(starts.Run)},
		{"agent task cancels", untilDone(cancels.Run)},
		{"agent task link round", untilDone(func(ctx context.Context) {
			recordstore.RunTaskLinkScheduler(ctx, deps.Pool, round)
		})},
		{"agent task notices", func(ctx context.Context) error {
			sub, err := recordstore.RegisterTaskSessionNotices(deps, cancels.Nudge)
			if err != nil {
				return err
			}
			<-ctx.Done()
			return sub.Unsubscribe()
		}},
	}, starts.Nudge, nil
}

// identityDrainTimeout bounds the end of the identity responders. The gateway
// waits for an answer for at most 3.5 seconds, so a request never needs more.
const identityDrainTimeout = 5 * time.Second

// identityWorkers returns the workers of the identity signer, and the check of
// their subscriptions for /readyz. Both are nil when cfg is nil. With no key, the
// responders answer IdentityUnavailable until the key files arrive.
func identityWorkers(cfg *IdentityConfig, pool *pgxpool.Pool, busConn *bus.Conn, meter metric.Meter, logger *slog.Logger) ([]namedWorker, func() bool, error) {
	if cfg == nil {
		return nil, nil, nil
	}
	metrics, err := recordstore.NewIdentityMetrics(meter)
	if err != nil {
		return nil, nil, fmt.Errorf("register identity metrics: %w", err)
	}
	keys, err := identity.LoadKeySet(cfg.KeysDir)
	if err != nil {
		logger.Warn("no identity key yet, the recorder signs nothing until the key files arrive", "error", err)
	}
	signer := &recordstore.IdentitySigner{
		Facts: recordstore.NewIdentityFactReader(pool), Keys: keys, Issuer: cfg.Issuer, Audience: cfg.Audience,
		Metrics: metrics, Logger: logger.With("component", "identity"),
	}
	responders, ready := identityResponderWorker(busConn, signer)
	return []namedWorker{
		{"identity keys", func(ctx context.Context) error { //nolint:unparam // matches runWorkers' func(context.Context) error shape; Run logs its own failures
			keys.Run(ctx, signer.Logger)
			return nil
		}},
		responders,
	}, ready, nil
}

// identityResponderWorker answers the identity requests until its context ends.
// It then answers the requests that it already has. run waits for each worker
// before it closes the bus connection and the pool, so the answers leave. ready
// reports whether the server accepted each subscription.
func identityResponderWorker(busConn *bus.Conn, signer *recordstore.IdentitySigner) (worker namedWorker, ready func() bool) {
	var subs atomic.Pointer[recordstore.IdentityResponders]
	worker = namedWorker{"identity responders", func(ctx context.Context) error {
		s, err := recordstore.RegisterIdentityResponders(busConn, signer)
		if err != nil {
			return err
		}
		subs.Store(s)
		<-ctx.Done()
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), identityDrainTimeout)
		defer cancel()
		return s.Drain(drainCtx)
	}}
	return worker, func() bool {
		s := subs.Load()
		return s != nil && s.Ready()
	}
}

// run wires the recorder's dependencies in the order design D6 states:
// open the pool, run migrations, ensure the builds stream, ensure the
// ingest consumer, ensure the activity stream, start the ten
// goroutines, then serve HTTP. It blocks until ctx is cancelled, then
// shuts every goroutine and the HTTP server down before returning.
func run(ctx context.Context, cfg Config) error {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	confirmedGoneGrace := cfg.confirmedGoneGrace()

	pool, err := pgdial.NewPool(ctx, cfg.RecordStoreDSN)
	if err != nil {
		return fmt.Errorf("open record store pool: %w", err)
	}
	defer pool.Close()

	sqlDB, err := pgdial.OpenDB(cfg.RecordStoreDSN)
	if err != nil {
		return fmt.Errorf("open record store sql.DB: %w", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if err := recordstore.RunMigrations(ctx, cfg.RecordStoreDSN); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	var migrated atomic.Bool
	migrated.Store(true)

	store, err := blob.Open(ctx, cfg.BlobStoreURL, pool)
	if err != nil {
		return fmt.Errorf("open blob store: %w", err)
	}

	busCfg := bus.Config{
		Username:    cfg.BusUser,
		CAFile:      cfg.BusCAFile,
		InboxPrefix: "_INBOX_recorder",
		Logger:      logger,
	}
	if cfg.BusPassFile != "" {
		busCfg.PasswordFile = cfg.BusPassFile
	} else {
		busCfg.Password = cfg.BusPassword
	}
	busConn, err := bus.Connect(cfg.BusURL, busCfg)
	if err != nil {
		return fmt.Errorf("connect to bus: %w", err)
	}
	defer busConn.Close()
	// The recorder reads the global meter provider only here and passes
	// it to every record store constructor.
	mp := otel.GetMeterProvider()
	if err := busConn.RegisterMetrics(mp.Meter("varroa-recorder"), "recorder"); err != nil {
		logger.Warn("failed to register bus metrics", "error", err)
	}
	busConn.SetReplicas(cfg.JetStreamReplicas)

	if err := recordstore.EnsureBuildsStream(busConn, cfg.JetStreamReplicas); err != nil {
		return fmt.Errorf("ensure builds stream: %w", err)
	}
	if err := recordstore.EnsureIngestConsumer(busConn, bus.BuildsStreamName); err != nil {
		return fmt.Errorf("ensure ingest consumer: %w", err)
	}
	if err := recordstore.EnsureActivityStream(busConn, cfg.JetStreamReplicas); err != nil {
		return fmt.Errorf("ensure activity stream: %w", err)
	}
	// The recorder creates varroa_activity, so ack mode always applies.
	activityPub := activity.NewAckedPublisher(cfg.ClusterName, busConn, activity.AckedOptions{
		Logger: logger, Meter: otel.GetMeterProvider().Meter("varroa-recorder"), Component: "recorder"})
	// This Close runs before the deferred bus Close, so queued events still reach the stream.
	defer activityPub.Close(activity.CloseTimeout)

	fenceMetrics, err := recordstore.NewFenceMetrics(mp)
	if err != nil {
		return fmt.Errorf("register fence metrics: %w", err)
	}
	ledger := recordstore.NewLedger(pool, recordstore.NewPlacementFence(pool, fenceMetrics))
	claimMetrics, err := recordstore.NewClaimMetrics(mp)
	if err != nil {
		return fmt.Errorf("register claim metrics: %w", err)
	}

	actionMetrics, err := recordstore.NewActionMetrics(mp)
	if err != nil {
		return fmt.Errorf("register action metrics: %w", err)
	}
	concurrencyMetrics, err := recordstore.NewConcurrencyMetrics(mp)
	if err != nil {
		return fmt.Errorf("register concurrency metrics: %w", err)
	}
	ledger.SetConcurrencyCancel(busConn, concurrencyMetrics, actionMetrics, logger)
	ledger.SetOwnerMoves(busConn, logger)
	wireGrantHold(ledger, busConn, cfg)

	sweepMetrics, err := recordstore.NewInterruptedMetrics(mp)
	if err != nil {
		return fmt.Errorf("register interrupted-sweep metrics: %w", err)
	}
	backstopMetrics, err := recordstore.NewBackstopMetrics(mp)
	if err != nil {
		return fmt.Errorf("register backstop metrics: %w", err)
	}
	claimExpiryMetrics, err := recordstore.NewClaimExpiryMetrics(mp)
	if err != nil {
		return fmt.Errorf("register claim-expiry metrics: %w", err)
	}
	runNotifier := recordstore.NewRunNotifier(busConn, logger)
	ledger.SetVetoMarking(runNotifier, activityPub)
	ledger.SetRunNotifier(runNotifier)
	backstopCfg := recordstore.BackstopConfig{
		MaxSweepPending:    cfg.SweepMaxPending,
		ConfirmedGoneGrace: confirmedGoneGrace,
		SweepMetrics:       sweepMetrics,
		BackstopMetrics:    backstopMetrics,
		ActionMetrics:      actionMetrics,
		ClaimExpiryMetrics: claimExpiryMetrics,
		DashboardURL:       cfg.DashboardURL,
		RunNotifier:        runNotifier,
		StateDeleter:       store,
		LogReader:          store,
		Logger:             logger,
	}

	ingester := recordstore.NewIngester(pool, busConn, logger)
	ingester.SetActivityRetention(cfg.RetentionActivity)
	metrics, err := recordstore.NewIngestMetrics(mp, busConn, bus.BuildsStreamName, recordstore.RecorderConsumerName)
	if err != nil {
		return fmt.Errorf("register ingest metrics: %w", err)
	}
	activityIngester := recordstore.NewActivityIngester(pool)
	activityMetrics, err := recordstore.NewActivityMetrics(mp, busConn, bus.ActivityStreamName, recordstore.ActivityRecorderConsumerName)
	if err != nil {
		return fmt.Errorf("register activity metrics: %w", err)
	}

	fleetLockMetrics, err := recordstore.NewFleetLockMetrics(mp, pool)
	if err != nil {
		return fmt.Errorf("register fleet lock metrics: %w", err)
	}
	fanoutMetrics, err := recordstore.NewUpstreamFanoutMetrics(mp)
	if err != nil {
		return fmt.Errorf("register upstream fan-out metrics: %w", err)
	}
	ingester.SetUpstreamFanout(recordstore.NewGrantEvaluator(pool), fanoutMetrics)
	backstopCfg.FanoutMetrics = fanoutMetrics
	ingester.SetSweepMetrics(sweepMetrics)
	ingester.SetStateDeleter(store)
	ingester.SetRunNotifier(runNotifier)
	wireActivityPublisher(ingester, &backstopCfg, activityPub)

	webhookMetrics, err := recordstore.NewWebhookMetrics(mp)
	if err != nil {
		return fmt.Errorf("register webhook metrics: %w", err)
	}
	webhookDispatcher := recordstore.NewWebhookDispatcher(pool, activityPub, webhookMetrics, logger)
	ingester.SetWebhooks(cfg.DashboardURL, webhookDispatcher.Nudge)

	maintCfg := recordstore.MaintenanceConfig{
		RunRetention:           cfg.RetentionRuns,
		LogRetention:           cfg.RetentionLogs,
		ArtifactRetention:      cfg.RetentionArtifacts,
		ActivityRetention:      cfg.RetentionActivity,
		RestartSourceRetention: cfg.RetentionRestartSource,
		LogStore:               store,
		LogReader:              store,
		Liveness:               recordstore.NewPlacementLiveness(pool, confirmedGoneGrace),
		FinalizeWait:           cfg.FinalizeWait,
		FleetLockMetrics:       fleetLockMetrics,
		LockNotifier:           runNotifier,
		ConfirmedGoneGrace:     confirmedGoneGrace,
		TaskNotifier:           taskNotifier(cfg, runNotifier),
		ActivityPublisher:      activityPub,
	}

	goroutineCtx, cancelGoroutines := context.WithCancel(ctx)
	defer cancelGoroutines()

	ingestFn := func(ctx context.Context) error {
		return recordstore.RunIngestConsumer(ctx, busConn, ingester, metrics, cfg.RetentionRuns, logger)
	}
	activityIngestFn := func(ctx context.Context) error {
		return recordstore.RunActivityIngestConsumer(ctx, busConn, activityIngester, activityMetrics, cfg.RetentionActivity, logger)
	}
	responderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterClaimResponder(busConn, ledger, claimMetrics, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	ownerResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterOwnerResponder(busConn, pool, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	tenantPurgeResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterTenantPurgeResponder(busConn, pool, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	tenantSyncResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterTenantSyncResponder(mp, busConn, activityPub, pool, confirmedGoneGrace, store, store, runNotifier,
			cfg.DashboardURL, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	taskFns, onReservation, err := agentTaskWorkers(cfg, recordstore.TaskWorkerDeps{
		Pool: pool, Conn: busConn, Cluster: cfg.ClusterName, Runs: runNotifier, Activity: activityPub, Logger: logger,
	}, mp)
	if err != nil {
		return err
	}
	crossTenantResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterCrossTenantResponder(mp, busConn, pool, store, fleetLockMetrics, runNotifier,
			agentTaskDeps(cfg, onReservation), logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	fleetLockReleaseResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterFleetLockReleaseResponder(busConn, pool, runNotifier, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	webhookEnqueueResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterWebhookEnqueueResponder(busConn, pool, webhookDispatcher.Nudge, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	runNotePostResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterRunNotePostResponder(busConn, pool, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	runDismissResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterRunDismissResponder(busConn, pool, runNotifier, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	runNoteDismissResponderFn := func(ctx context.Context) error {
		sub, err := recordstore.RegisterRunNoteDismissResponder(busConn, pool, logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		return sub.Unsubscribe()
	}
	maintenanceFn := func(ctx context.Context) error { //nolint:unparam // matches runWorkers' func(context.Context) error shape; RunMaintenance logs its own failures and never returns one to the caller
		recordstore.RunMaintenance(ctx, pool, sqlDB, maintCfg, logger)
		return nil
	}
	backstopFn := func(ctx context.Context) error { //nolint:unparam // matches runWorkers' func(context.Context) error shape; RunBackstopScheduler logs its own failures and never returns one to the caller
		recordstore.RunBackstopScheduler(ctx, pool, busConn, backstopCfg)
		return nil
	}

	runNotifierFn := func(ctx context.Context) error { //nolint:unparam // matches runWorkers' func(context.Context) error shape; Start sweeps until ctx ends and reports nothing
		runNotifier.Start(ctx)
		return nil
	}
	webhookFn := func(ctx context.Context) error {
		return webhookDispatcher.Run(ctx)
	}

	identityFns, identityReady, err := identityWorkers(cfg.Identity, pool, busConn, mp.Meter("varroa-recorder"), logger)
	if err != nil {
		return err
	}

	workerDone := make(chan error, 1)
	go func() {
		workerDone <- runWorkers(goroutineCtx, append(append(identityFns, taskFns...),
			namedWorker{"ingest", ingestFn},
			namedWorker{"claim responder", responderFn},
			namedWorker{"owner responder", ownerResponderFn},
			namedWorker{"tenant purge responder", tenantPurgeResponderFn},
			namedWorker{"tenant sync responder", tenantSyncResponderFn},
			namedWorker{"cross-tenant responder", crossTenantResponderFn},
			namedWorker{"fleet lock release responder", fleetLockReleaseResponderFn},
			namedWorker{"run note responder", runNotePostResponderFn},
			namedWorker{"run dismiss responder", runDismissResponderFn},
			namedWorker{"run note dismiss responder", runNoteDismissResponderFn},
			namedWorker{"webhook enqueue responder", webhookEnqueueResponderFn},
			namedWorker{"maintenance", maintenanceFn},
			namedWorker{"activity ingest", activityIngestFn},
			namedWorker{"run notifier", runNotifierFn},
			namedWorker{"backstop scheduler", backstopFn},
			namedWorker{"webhook dispatcher", webhookFn},
		)...)
	}()

	mux := newMux(&migrated, sqlDB, busConn.Connected, identityReady)
	httpServer := &http.Server{Addr: cfg.Listen, Handler: mux}
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("varroa-recorder listening", "addr", cfg.Listen)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	workerReceived, runErr := awaitShutdown(ctx, serverErr, workerDone)
	if runErr != nil {
		logger.Error("varroa-recorder is shutting down because of an error", "error", runErr)
	}

	cancelGoroutines()

	// The notifier publishes what it still holds while the bus connection
	// is open, so a run that ends at shutdown still reaches a reader.
	runNotifier.Close()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Warn("HTTP server shutdown error", "error", err)
	}

	if !workerReceived {
		if err := <-workerDone; err != nil {
			logger.Warn("a worker returned an error during shutdown", "error", err)
		}
	}
	return runErr
}

// namedWorker pairs a human-readable name with the goroutine function
// runWorkers supervises, so its error message can name the one that
// stopped early.
type namedWorker struct {
	name string
	fn   func(context.Context) error
}

// runWorkers starts every named worker concurrently, each receiving a
// context derived from ctx. It returns nil once every worker has
// returned after ctx itself is done. The moment any worker returns
// before that, whether with an error or with nil, runWorkers cancels the
// context the others share and returns a named error: a recorder with
// one dead worker must not go on looking healthy to the rest. The set of
// workers is open-ended; run passes ingest, the claim responder, the
// owner responder, the tenant purge responder, the tenant sync
// responder, maintenance, the activity ingest consumer, the run
// notifier, the backstop scheduler, the two workers of the identity
// signer when the secrets engine is on, and the four workers of the agent
// tasks when that feature is on.
func runWorkers(ctx context.Context, workers ...namedWorker) error {
	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()

	type outcome struct {
		name string
		err  error
	}
	results := make(chan outcome, len(workers))
	for _, w := range workers {
		go func(w namedWorker) {
			results <- outcome{w.name, w.fn(workerCtx)}
		}(w)
	}

	var reported error
	for range workers {
		o := <-results
		if reported == nil && workerCtx.Err() == nil {
			if o.err != nil {
				reported = fmt.Errorf("worker %q stopped unexpectedly: %w", o.name, o.err)
			} else {
				reported = fmt.Errorf("worker %q stopped unexpectedly", o.name)
			}
			stopWorkers()
		}
	}
	return reported
}

// awaitShutdown decides why run stops serving. It reads exactly one of:
// ctx's own cancellation (the normal shutdown signal, no error), an HTTP
// listen failure on serverErr, or a worker stopping early on workerDone.
// workerReceived reports whether workerDone was the channel that fired,
// so the caller knows not to read it again while it waits for a worker
// that has already reported in.
func awaitShutdown(ctx context.Context, serverErr, workerDone <-chan error) (workerReceived bool, err error) {
	select {
	case <-ctx.Done():
		return false, nil
	case err := <-serverErr:
		return false, fmt.Errorf("http server: %w", err)
	case err := <-workerDone:
		return true, err
	}
}

// newMux wires the recorder's one HTTP mux: /healthz always answers 200
// with a bus field; /readyz answers 200 only when migrations finished,
// Postgres answered, the bus is connected, and identityReady answers true;
// /metrics sits behind the metrics-token middleware. sqlDB may be nil, which
// readyz treats as not ready. A nil identityReady is the secrets engine that
// is off, and readyz then skips this check.
func newMux(migrated *atomic.Bool, sqlDB *sql.DB, busConnected, identityReady func() bool) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/healthz", telemetry.HealthzHandlerWithBus(busConnected))
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !migrated.Load() {
			http.Error(w, "migrations not finished", http.StatusServiceUnavailable)
			return
		}
		if sqlDB == nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := sqlDB.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		if !busConnected() {
			http.Error(w, "bus unavailable", http.StatusServiceUnavailable)
			return
		}
		if identityReady != nil && !identityReady() {
			http.Error(w, "identity subscriptions not accepted", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("/metrics", telemetry.MetricsAuthMiddleware(promhttp.Handler()))
	return mux
}
