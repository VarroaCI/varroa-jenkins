// Command agentrunner runs the Tenant agent sessions, and it supervises the runs
// of agent tasks when that feature is on. It consumes the audit feed,
// starts a session for each trigger that a TenantAgent enables, and runs the
// sessions through the BFF MCP endpoint. It serves /healthz, /readyz, and
// /metrics on port 8080, and it answers one NATS request:
// the token request of the operator, only with agent tasks on.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/datashare"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/factories"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/forgerelay"
	"github.com/varroaci/varroa-jenkins/internal/pgdial"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/cache"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/config"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/sessions"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/spend"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/status"
	tenantstore "github.com/varroaci/varroa-jenkins/internal/tenantagent/store"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/triggers"
)

// minSchemaVersion is the first record-store schema that holds every table and
// column the runner reads. It is not below store.MinSchemaVersion of the
// session store.
const minSchemaVersion = 58

// telemetryFlushTimeout bounds the last log export, so a collector that does not
// answer does not hold the end of the process.
const telemetryFlushTimeout = 5 * time.Second

// consumerPending is the number of rows the trigger consumer has not read yet.
var consumerPending = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "varroa_agent_consumer_pending",
	Help: "Activity rows that the Tenant agent trigger consumer has not read yet.",
})

// triggerCounts counts each trigger by its outcome.
var triggerCounts = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "varroa_agent_triggers_total",
	Help: "Activity rows handled by the Tenant agent trigger path, by trigger and outcome.",
}, []string{"trigger", "outcome"})

func main() {
	busURL := flag.String("bus-url", os.Getenv("VARROA_BUS_URL"), "NATS bus URL")
	busCAFile := flag.String("bus-ca-file", "", "Path to the NATS CA certificate file")
	busPassFile := flag.String("bus-pass-file", "", "Path to the NATS password file for the agentrunner user")
	port := flag.Int("port", 8080, "HTTP port for health and metrics")
	flag.Parse()

	// The default logger gets the errors of the exporter. It exports nothing, so
	// a refused export makes no new record to export.
	local := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(local)
	_ = os.Setenv("VARROA_SERVICE_NAME", "varroa-agent")
	telemetryShutdown := telemetry.InitTelemetry(context.Background())
	logger := telemetry.LogHandler(local)
	err := run(logger, *busURL, *busCAFile, *busPassFile, *port)
	if err != nil {
		logger.Error("varroa-agent stopped", "error", err.Error())
	}
	// os.Exit runs no deferred call, so the last export runs before it.
	ctx, cancel := context.WithTimeout(context.Background(), telemetryFlushTimeout)
	if serr := telemetryShutdown(ctx); serr != nil {
		local.Warn("telemetry shutdown failed", "error", serr.Error())
	}
	cancel()
	if err != nil {
		os.Exit(1)
	}
}

func run(logger *slog.Logger, busURL, caFile, passFile string, port int) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if busURL == "" {
		return errors.New("-bus-url or VARROA_BUS_URL is required")
	}

	pool, err := pgdial.NewPool(ctx, cfg.DSN)
	if err != nil {
		return fmt.Errorf("open record store pool: %w", err)
	}
	defer pool.Close()
	if err := waitForSchema(ctx, pool, logger); err != nil {
		return err
	}
	st, err := agentstore.FromPool(ctx, pool, agentstore.Options{})
	if err != nil {
		return fmt.Errorf("agent store: %w", err)
	}

	busCfg := bus.Config{Username: "agentrunner", CAFile: caFile, InboxPrefix: "_INBOX_agentrunner", Logger: logger}
	if passFile != "" {
		busCfg.PasswordFile = passFile
	}
	conn, err := bus.Connect(busURL, busCfg)
	if err != nil {
		return fmt.Errorf("connect bus: %w", err)
	}
	defer conn.Close()

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("cluster config: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("dynamic client: %w", err)
	}
	releaseNS := os.Getenv("POD_NAMESPACE")
	objs := cache.New(dyn, releaseNS, logger)
	go objs.Run(ctx)
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("kube client: %w", err)
	}

	key, err := token.ReadKey(cfg.KeyPath)
	if err != nil {
		return fmt.Errorf("read signing key: %w", err)
	}

	// The runtime follows the AssistantConfig object. A change wakes the status
	// ticker and reaches the next run with no restart.
	changed := make(chan struct{}, 1)
	wake := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	live := assistantconfig.NewLive()
	live.OnChange(wake)
	engine := modelKeySource(ctx, os.Getenv("VARROA_SECRETS_ENGINE") == "1", dyn, conn, cfg.Cluster)
	go func() {
		if err := assistantconfig.Watch(ctx, dyn, live, factories.DefaultFactories(), provider.DefaultKeyDir, engine, logger); err != nil {
			logger.Error("assistant config watch stopped", "error", err.Error())
		}
	}()
	select {
	case <-live.Synced():
	case <-time.After(assistantSyncTimeout):
		logger.Warn("assistant config did not sync in time; the runner follows it when it syncs")
	case <-ctx.Done():
		return nil
	}

	var ready atomic.Bool
	var consumerReady atomic.Bool
	deps := &runnerDeps{
		cfg: cfg, st: st, live: live, objs: objs, key: key, conn: conn, logger: logger,
		tenants: tenantstore.New(pool, nil),
		relay:   forgerelay.Relay{Conn: conn},
	}
	deps.spent = deps.tenants.TenantDaySpend
	deps.waitSynced = objs.WaitSynced
	go serveHTTP(ctx, port, pool, conn, objs, &ready, &consumerReady, logger)

	sandboxes := &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{Conn: conn}, Cluster: cfg.Cluster}
	tasks, err := startAgentTasks(ctx, dyn, st, conn, deps.tenants, sandboxes, key, cfg.PodName, cfg.Cluster,
		func() time.Duration { return live.Load().Config.ApprovalExpiry }, logger)
	if err != nil {
		return err
	}
	deps.startConsumer(ctx, &consumerReady, tasks.platform)
	if tasks.creator != nil {
		go starts.Run(ctx, conn, starts.Handler{Creator: tasks.creator, FollowUps: tasks.followUps, Logger: logger})
		go starts.RunConflicts(ctx, conn, starts.ConflictHandler{Creator: tasks.creator, FollowUps: tasks.followUps, Merge: deps.relay, Logger: logger})
	}
	if tasks.supervisor != nil {
		go tasks.supervisor.Run(ctx)
	}
	tasks.serve(ctx, conn, logger)
	objs.OnChange(wake)
	// Every replica hears the kill switch. The settings are read per call, so
	// the signal wakes the status ticker, which shows the new state at once.
	ks, err := sessions.SubscribeKillSwitch(conn, wake)
	if err != nil {
		return fmt.Errorf("subscribe kill switch: %w", err)
	}
	defer func() { _ = ks.Unsubscribe() }()
	ticker := &status.Ticker{
		Src:       objs,
		Out:       dynWriter{dyn: dyn},
		Sessions:  deps.tenants,
		Spend:     deps.tenants,
		Rollover:  &spend.Rollover{Store: deps.tenants},
		Settings:  func(c context.Context) (agent.Settings, error) { return st.GetSettings(c, agent.ScopeGlobal) },
		Placement: deps.placement,
		Live:      live,
		Relay:     forgerelay.Relay{Conn: conn},
		Cluster:   cfg.Cluster,
		Now:       time.Now,
	}
	go func() {
		if err := status.RunElected(ctx, kube, releaseNS, cfg.PodName, ticker, changed, tasks.elected...); err != nil {
			logger.Error("status election", "error", err.Error())
		}
	}()
	go deps.reportConsumerPending(ctx)
	ready.Store(true)
	logger.Info("varroa-agent running", "cluster", cfg.Cluster, "pod", cfg.PodName)
	<-ctx.Done()
	return nil
}

// waitForSchema polls until the record store holds the Tenant agent tables.
func waitForSchema(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	for {
		var v int64
		err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM varroa.goose_db_version WHERE is_applied`).Scan(&v)
		if err == nil && v >= minSchemaVersion {
			return nil
		}
		logger.Info("waiting for the record store schema", "need", minSchemaVersion, "have", v)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// runnerDeps holds what the trigger path and the session runner share.
// assistantSyncTimeout bounds the wait for the first list of the
// AssistantConfig object at start.
const assistantSyncTimeout = 10 * time.Second

type runnerDeps struct {
	cfg     config.Config
	st      *agentstore.Postgres
	live    *assistantconfig.Live
	objs    *cache.Cache
	key     []byte
	conn    *bus.Conn
	logger  *slog.Logger
	tenants *tenantstore.Store
	// spent reads the token total of a tenant for the day of at.
	spent func(ctx context.Context, tenant string, at time.Time) (int64, error)
	// waitSynced blocks until the object cache has synced. It reports false when
	// ctx ended first.
	waitSynced func(ctx context.Context) bool
	relay      forgerelay.Relay
	pool       *sessions.Pool
}

// startConsumer wires the trigger path and runs it until ctx ends. tasks is nil
// with agent tasks off.
func (d *runnerDeps) startConsumer(ctx context.Context, consumerReady *atomic.Bool, tasks *triggers.TaskStarter) {
	writer := agentstore.WithNotify(d.st, d.conn.Publish, d.logger)
	pool := sessions.NewPool(ctx, sessions.DefaultPoolSize, func(runCtx context.Context, sess agent.Session, trigger loop.Trigger) {
		d.runSession(runCtx, writer, sess, trigger)
	})
	d.pool = pool
	matcher := &triggers.Matcher{
		Accepted:  d.objs.AcceptInput,
		Placement: d.placement,
	}
	creator := &triggers.Creator{
		Store:   d.st,
		Tenants: d.tenants,
		Live:    d.live,
		Settings: func(c context.Context) (agent.Settings, error) {
			return d.st.GetSettings(c, agent.ScopeGlobal)
		},
		Owner: d.cfg.PodName,
		Image: os.Getenv("VARROA_IMAGE_DIGEST"),
		Source: func(ta *v1alpha1.TenantAgent) (string, string) {
			if ta.Spec.Instructions == nil {
				return "", ""
			}
			src, ok := d.objs.CatalogSource(ta.Namespace, ta.Spec.Instructions.Source)
			if !ok || src.Spec.Revision != "" {
				// A source that pins a revision is not read: the session has no
				// repository to pin, so its instructions block stays out.
				return "", ""
			}
			return src.Spec.RepoURL, src.Status.ObservedRevision
		},
		Now: time.Now,
	}
	resumer := &sessions.Resumer{
		Store:   d.st,
		Tenants: d.tenants,
		Owner:   d.cfg.PodName,
		TenantNames: func() []string {
			return acceptedTenants(d.objs.AcceptInput())
		},
		// The slot is reserved before the lease is taken, and the pool frees it
		// when the resumed run ends.
		Reserve: pool.TryReserve,
		Release: pool.Release,
		Start: func(_ context.Context, sess agent.Session, trigger loop.Trigger) {
			pool.Start(sess, trigger)
		},
		Window: func() time.Duration { return d.live.Load().Config.ApprovalExpiry + time.Hour },
		Now:    time.Now,
	}
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := resumer.Scan(ctx); err != nil {
					d.logger.Warn("tenant agent resume scan", "error", err.Error())
				}
			}
		}
	}()
	handoff := &triggers.Handoff{
		Matcher: matcher,
		Tasks:   tasks,
		Creator: creator,
		Pool:    pool,
		Publish: d.conn.Publish,
		Cluster: d.cfg.Cluster,
		Now:     time.Now,
		Logger:  d.logger,
		OnOutcome: func(trigger, outcome string) {
			triggerCounts.WithLabelValues(trigger, outcome).Inc()
		},
	}
	go func() {
		// A new durable consumer reads only the rows after its creation, so it must
		// exist before the wait. Run tries again after an error.
		if err := triggers.Ensure(d.conn); err != nil {
			d.logger.Warn("trigger consumer: ensure before the cache sync", "error", err.Error())
		}
		// An empty cache matches no TenantAgent, and the handoff acks such a row. The
		// rows stay in the stream until the cache can decide.
		if !d.waitSynced(ctx) {
			return
		}
		// The readiness flag is set only once the consumer is bound.
		err := triggers.Run(ctx, d.conn, d.logger, func(bound bool) { consumerReady.Store(bound) },
			func(c context.Context, m *nats.Msg) {
				handoff.Handle(c, natsMsg{m}, m.Data)
			})
		if err != nil {
			d.logger.Error("trigger consumer stopped", "error", err.Error())
		}
	}()
}

// dynWriter writes a TenantAgent's status through the status subresource.
type dynWriter struct{ dyn dynamic.Interface }

var tenantAgentGVR = schema.GroupVersionResource{Group: "varroa.dev", Version: "v1alpha1", Resource: "tenantagents"}

// WriteStatus merge-patches the status of ta.
func (w dynWriter) WriteStatus(ctx context.Context, ta *v1alpha1.TenantAgent, st v1alpha1.TenantAgentStatus) error {
	body, err := json.Marshal(map[string]any{"status": st})
	if err != nil {
		return err
	}
	_, err = w.dyn.Resource(tenantAgentGVR).Namespace(ta.Namespace).Patch(ctx, ta.Name,
		types.MergePatchType, body, metav1.PatchOptions{}, "status")
	return err
}

// reportConsumerPending sets the pending gauge of the trigger consumer.
func (d *runnerDeps) reportConsumerPending(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if info, err := d.conn.ConsumerInfo(triggers.StreamName, triggers.ConsumerName); err == nil {
				consumerPending.Set(float64(info.NumPending))
			}
		}
	}
}

// acceptedTenants returns the names of the Tenants that have an accepted TenantAgent.
func acceptedTenants(in accept.Input) []string {
	seen := map[string]bool{}
	var out []string
	for i := range in.TenantAgents {
		tenant := in.TenantAgents[i].Spec.TenantRef.Name
		if seen[tenant] {
			continue
		}
		if ta, ok := accept.AcceptedFor(in, tenant); ok && ta != nil {
			seen[tenant] = true
			out = append(out, tenant)
		}
	}
	return out
}

// natsMsg adapts a JetStream message to the trigger path's acknowledgement.
type natsMsg struct{ m *nats.Msg }

func (n natsMsg) Ack() error { return n.m.Ack() }

func (n natsMsg) NakWithDelay(delay time.Duration) error { return n.m.NakWithDelay(delay) }

// placement answers the cluster that holds a tenant's live cell. A core Tenant
// reports it on its status. A member-placed tenant reads the record store.
func (d *runnerDeps) placement(tenant string) (string, bool) {
	in := d.objs.AcceptInput()
	if tenantObj := in.Tenants[tenant]; tenantObj != nil {
		if tenantObj.Status.Placement != nil && tenantObj.Status.Placement.Cluster != "" {
			return tenantObj.Status.Placement.Cluster, true
		}
		return d.cfg.Cluster, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cluster, ok, err := d.tenants.LivePlacement(ctx, tenant)
	if err != nil {
		d.logger.Warn("placement lookup", "tenant", tenant, "error", err.Error())
		return "", false
	}
	return cluster, ok
}

// runSession runs one session to its end with the loop.
func (d *runnerDeps) runSession(ctx context.Context, writer agentstore.Store, sess agent.Session, trigger loop.Trigger) {
	defer func() {
		st, err := writer.GetSession(ctx, sess.ID)
		if err == nil {
			sessions.SessionsTotal.WithLabelValues(string(st.State)).Inc()
		}
	}()
	ta, ok := d.objs.ByUID(tenantUIDOf(sess))
	if !ok {
		d.logger.Warn("tenant agent session has no object", "session", sess.ID.String())
		endFailed(ctx, writer, sess)
		return
	}
	// A session runs only for an accepted object. A refused object, such as one
	// whose Tenant object is deleted, ends its session before any provider call.
	if v := accept.Decide(d.objs.AcceptInput())[types.NamespacedName{Namespace: ta.Namespace, Name: ta.Name}]; !v.Accepted {
		d.logger.Warn("tenant agent session object is not accepted", "session", sess.ID.String(), "reason", v.Reason)
		endFailed(ctx, writer, sess)
		return
	}
	snap := d.live.Load()
	if snap.Err != nil {
		// The assistant configuration did not load, so no session can run.
		endFailed(ctx, writer, sess)
		return
	}
	entry, ok := snap.Registry.Get(sess.Provider)
	if !ok {
		endFailed(ctx, writer, sess)
		return
	}
	// A resumed session keeps the level it started with. A level that dropped
	// since then, or a level that cannot be read, ends the session before any
	// provider call.
	if !sessions.GateResumeLevel(ctx, writer, writer, snap.Config.ExternalDataSharing,
		agent.DataSharing(ta.Spec.DataSharing), entry.Endpoint.Trust, sess) {
		d.logger.Warn("tenant agent resume refused by the data level", "session", sess.ID.String())
		return
	}
	pkey, err := snap.Registry.LoadKey(sess.Provider)
	if err != nil {
		d.logger.Warn("provider key", "provider", sess.Provider, "error", err.Error())
	}
	var keyFor func(context.Context) (provider.Key, error)
	if entry.Endpoint.KeyFromSource {
		keyFor = func(c context.Context) (provider.Key, error) { return snap.Registry.KeyFor(c, sess.Provider) }
	}
	if trigger == loop.TriggerStart {
		if err := sessions.Prepare(ctx, writer, d.relay, d.cfg.Cluster, sess, ta); err != nil {
			d.logger.Warn("tenant agent first turn", "session", sess.ID.String(), "error", err.Error())
			endFailed(ctx, writer, sess)
			return
		}
	}
	// The outputs and the unattended list are the ones the session was created
	// with, so an edit to the TenantAgent does not change a queued session.
	outputs := stringsOf(sess.Context["outputs"])
	host := sessions.NewHTTPHost(d.cfg.BFFURL, d.key, sess.Principal, ta.UID, sess.ID, outputs, time.Now)
	unattended := stringsOf(sess.Context["unattended"])
	sessionBudget, dayBudget := budgetsOf(snap, ta)
	rc := loop.RunConfig{
		Host:           host,
		DecideWrite:    sessions.NewDecision(unattended, outputs),
		DaySpend:       d.daySpend(sess.Tenant, dayBudget),
		Provider:       entry.Provider,
		Key:            pkey,
		KeyFor:         keyFor,
		Model:          sess.Model,
		Store:          writer,
		SessionID:      sess.ID,
		Owner:          sess.LeaseOwner,
		SessionBudget:  sessionBudget,
		SystemBase:     sessions.SystemBase(ta),
		StepBudget:     snap.Config.Budgets.Steps,
		ApprovalExpiry: snap.Config.ApprovalExpiry,
		Tenants:        tenantLookup{s: d.tenants, objs: d.objs},
		// Read per call, so a tenant restriction applies to the next read.
		TenantLevels: func(c context.Context) (map[string]agent.DataSharing, error) {
			st, err := writer.GetSettings(c, agent.ScopeGlobal)
			if err != nil {
				return nil, err
			}
			return st.TenantDataSharing, nil
		},
		Logger: d.logger,
	}
	if err := loop.Run(ctx, rc, trigger); err != nil {
		d.logger.Warn("tenant agent run", "session", sess.ID.String(), "error", err.Error())
	}
}

// endFailed ends a session that cannot run, under its lease owner.
func endFailed(ctx context.Context, writer agentstore.Store, sess agent.Session) {
	endFailedWith(ctx, writer, sess, "", "")
}

// endFailedWith ends a running session as failed. A code and message write an
// error event before the done event. An empty code writes the done event only.
func endFailedWith(ctx context.Context, writer agentstore.Store, sess agent.Session, code agent.ErrorCode, message string) {
	var events []agent.EventInput
	if code != "" {
		errEv, _ := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: code, Message: message})
		events = append(events, errEv)
	}
	done, _ := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateFailed, Stop: "error"})
	events = append(events, done)
	_, _ = writer.EndSession(ctx, sess.ID, agentstore.EndInput{
		From:       []agent.SessionState{agent.StateRunning},
		LeaseOwner: sess.LeaseOwner,
		State:      agent.StateFailed,
		Events:     events,
	})
}

// stringsOf reads a string list from a session context. A fresh session holds
// it as strings, and a row read back from the store holds it as any.
func stringsOf(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := []string{}
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return []string{}
}

// budgetsOf returns the session and day budgets of one TenantAgent. A TenantAgent
// may lower the chart values; it never raises them.
func budgetsOf(snap *assistantconfig.Snapshot, ta *v1alpha1.TenantAgent) (int64, int64) {
	session := snap.Config.Budgets.Session
	day := snap.Config.Budgets.TenantDay
	if ta.Spec.Budgets != nil {
		if b := ta.Spec.Budgets.Session; b != nil && *b < session {
			session = *b
		}
		if b := ta.Spec.Budgets.Day; b != nil && *b < day {
			day = *b
		}
	}
	return session, day
}

// daySpend reads the Tenant's day total and returns it with its limit for the loop.
func (d *runnerDeps) daySpend(tenant string, limit int64) func(ctx context.Context) (int64, int64, error) {
	return func(ctx context.Context) (int64, int64, error) {
		total, err := d.spent(ctx, tenant, time.Now())
		return total, limit, err
	}
}

// tenantUIDOf returns the UID of the TenantAgent that a session names in its
// context.
func tenantUIDOf(sess agent.Session) string {
	ta, _ := sess.Context["tenantagent"].(map[string]any)
	uid, _ := ta["uid"].(string)
	return uid
}

// tenantLookup maps runs and Tenants to their tenants for the data-sharing check.
type tenantLookup struct {
	s    *tenantstore.Store
	objs *cache.Cache
}

var _ datashare.TenantResolver = tenantLookup{}

func (l tenantLookup) RunTenant(ctx context.Context, runID string) (string, error) {
	return l.s.RunTenant(ctx, runID)
}

// TenantTenant returns the tenant of a Tenant: the Tenant's own name.
func (l tenantLookup) TenantTenant(_ context.Context, tenant string) (string, error) {
	return tenant, nil
}

// TenantExists reads the Tenant objects of the core cluster. The tenant of a linked
// task run is always one of them.
func (l tenantLookup) TenantExists(tenant string) bool {
	return l.objs.AcceptInput().Tenants[tenant] != nil
}

// serveHTTP serves the probes and the metrics.
func serveHTTP(ctx context.Context, port int, pool *pgxpool.Pool, conn *bus.Conn, objs *cache.Cache, ready, consumer *atomic.Bool, logger *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() || !consumer.Load() || !objs.Synced() || !conn.Connected() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("/metrics", telemetry.MetricsAuthMiddleware(promhttp.Handler()))
	srv := &http.Server{Addr: ":" + strconv.Itoa(port), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("http server", "error", err.Error())
	}
}

func init() {
	prometheus.MustRegister(triggerCounts, consumerPending, sessions.SessionsTotal, sessions.ToolCalls)
}
