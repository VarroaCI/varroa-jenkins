package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	taskcache "github.com/varroaci/varroa-jenkins/internal/agenttask/cache"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/cron"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	taskstatus "github.com/varroaci/varroa-jenkins/internal/agenttask/status"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/supervisor"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenreply"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forgerelay"
	tenantstore "github.com/varroaci/varroa-jenkins/internal/tenantagent/store"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/triggers"
)

// agentTasks holds the parts of the feature that other loops of the runner use.
// The zero value means that the feature is off.
type agentTasks struct {
	// elected holds the loops that run under the status Lease.
	elected []func(context.Context)
	// platform starts the tasks of an activity row.
	platform *triggers.TaskStarter
	creator  *starts.Creator
	// followUps reads the pull request of a start request.
	followUps starts.FollowUps
	// tokens answers the token requests of the operator on each replica.
	tokens *tokenreply.Responder
	// pipeline answers the starts and the cancels of a build on each replica.
	pipeline *starts.PipelineResponder
	// supervisor owns the runs of the tasks. It runs on each replica.
	supervisor *supervisor.Supervisor
}

// startAgentTasks starts the task cache and builds the start check, the token
// responder, the responder of a build, and the supervisor. key signs the session token of a run, and owner
// names this replica in a run lease. expiry answers the present lifetime of an
// approval. The function starts nothing when the feature
// signal is off.
func startAgentTasks(ctx context.Context, dyn dynamic.Interface, pg *agentstore.Postgres, conn *bus.Conn, tenants *tenantstore.Store, ready *sandboxrelay.Ready, key []byte, owner, cluster string, expiry func() time.Duration, logger *slog.Logger) (agentTasks, error) {
	if os.Getenv("VARROA_AGENT_TASKS") != "1" {
		return agentTasks{}, nil
	}
	options, err := validate.OptionsFromEnv()
	if err != nil {
		return agentTasks{}, fmt.Errorf("agent tasks: %w", err)
	}
	limit, err := taskaccept.MaxPerTenantFromEnv()
	if err != nil {
		return agentTasks{}, fmt.Errorf("agent tasks: %w", err)
	}
	tasks := taskcache.New(dyn, limit, logger)
	go tasks.Run(ctx)
	ticker := &taskstatus.Ticker{
		Cache:         tasks,
		Writer:        taskWriter{dyn: dyn},
		Store:         pg,
		SandboxStatus: ready.Status,
		Validate:      options,
		Fence:         activity.TenantFence,
		Now:           time.Now,
		Logger:        logger,
	}
	fires := &cron.Ticker{
		Cache:   tasks,
		Publish: func(ctx context.Context, r startreq.StartRequest) error { return startreq.Publish(ctx, conn, r) },
		Now:     time.Now,
		Logger:  logger,
	}
	publish := func(subject string, data []byte) error { return conn.Publish(subject, data) }
	creator := &starts.Creator{
		PG:         pg,
		Cache:      tasks,
		ReadTenant: tenantReader(dyn),
		Settings: func(ctx context.Context, tx pgx.Tx) (agent.Settings, error) {
			return pg.GetSettingsTx(ctx, tx, agent.ScopeGlobal)
		},
		// The status ticker reads the same Ready, so the two share one cache.
		SandboxReady: func(ctx context.Context, tenant string) (bool, string) {
			ok, reason, _ := ready.Status(ctx, tenant)
			return ok, reason
		},
		Validate: options,
		Cluster:  cluster,
		Now:      time.Now,
		Publish:  publish,
		Logger:   logger,
	}
	followUps := starts.FollowUps{Cache: tasks, Records: pg, Forge: forgerelay.Relay{Conn: conn}, Cluster: cluster}
	runs := agentstore.WithNotify(agentstore.WithTimeout(pg, agentstore.DefaultCallTimeout), publish, logger)
	supervise := &supervisor.Supervisor{
		Store: runs,
		Relay: ready.Relay,
		Cache: tasks,
		Settings: func(ctx context.Context) (agent.Settings, error) {
			return runs.GetSettings(ctx, agent.ScopeGlobal)
		},
		Owner:          owner,
		Cluster:        cluster,
		Now:            time.Now,
		Forge:          forgerelay.Relay{Conn: conn},
		ApprovalExpiry: expiry,
		Logger:         logger,
	}
	supervise.Finish = supervise.FinishPullRequest
	return agentTasks{
		elected:    []func(context.Context){ticker.Run, fires.Run},
		platform:   &triggers.TaskStarter{Cache: tasks, Creator: creator, Runs: tenants, FollowUps: followUps},
		creator:    creator,
		followUps:  followUps,
		tokens:     &tokenreply.Responder{Sessions: pg, Cache: tasks, Key: key, Now: time.Now, Logger: logger},
		pipeline:   &starts.PipelineResponder{Creator: creator, FollowUps: followUps, Runs: runs, Now: time.Now, Logger: logger},
		supervisor: supervise,
	}, nil
}

// tenantReader reads a Tenant object from the API server.
func tenantReader(dyn dynamic.Interface) func(context.Context, string) (*v1alpha1.Tenant, error) {
	return func(ctx context.Context, name string) (*v1alpha1.Tenant, error) {
		gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
		if err != nil {
			return nil, err
		}
		u, err := dyn.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		var tenant v1alpha1.Tenant
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), &tenant); err != nil {
			return nil, fmt.Errorf("decode the Tenant %s: %w", name, err)
		}
		return &tenant, nil
	}
}

// taskWriter writes the status of an AgentTask through the status subresource.
type taskWriter struct{ dyn dynamic.Interface }

// WriteStatus merge-patches the status of t. The patch follows the clear rules
// of the crdstore registry, so an absent nextFire clears the stored one.
func (w taskWriter) WriteStatus(ctx context.Context, t *v1alpha1.AgentTask, st v1alpha1.AgentTaskStatus) error {
	gvr, err := crdstore.GVRFor[v1alpha1.AgentTask]()
	if err != nil {
		return err
	}
	status, err := crdstore.StatusPatchMap(gvr, st)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"status": status})
	if err != nil {
		return err
	}
	_, err = w.dyn.Resource(gvr).Namespace(t.Namespace).Patch(ctx, t.Name, types.MergePatchType, body, metav1.PatchOptions{}, "status")
	return err
}

// serve starts the responders of this replica. With the signal off, the replica subscribes
// to no subject of the tasks. The subscriptions of a build exist when serve returns.
func (t agentTasks) serve(ctx context.Context, conn *bus.Conn, logger *slog.Logger) {
	if t.tokens != nil {
		go func() {
			if err := t.tokens.Run(ctx, conn); err != nil {
				logger.Error("agent task token responder stopped", "error", err.Error())
			}
		}()
	}
	if t.pipeline != nil {
		if err := t.pipeline.Subscribe(ctx, conn); err != nil {
			logger.Error("agent task pipeline responder did not start", "error", err.Error())
		}
	}
}
