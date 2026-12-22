package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	taskcache "github.com/varroaci/varroa-jenkins/internal/agenttask/cache"
	taskstatus "github.com/varroaci/varroa-jenkins/internal/agenttask/status"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// startAgentTasks starts the task cache and returns the loops that run under
// the status Lease. It starts nothing and returns no loop when the feature
// signal is off.
func startAgentTasks(ctx context.Context, dyn dynamic.Interface, st agentstore.Store, ready *sandboxrelay.Ready, logger *slog.Logger) ([]func(context.Context), error) {
	if os.Getenv("VARROA_AGENT_TASKS") != "1" {
		return nil, nil
	}
	options, err := validate.OptionsFromEnv()
	if err != nil {
		return nil, fmt.Errorf("agent tasks: %w", err)
	}
	limit, err := taskaccept.MaxPerTenantFromEnv()
	if err != nil {
		return nil, fmt.Errorf("agent tasks: %w", err)
	}
	tasks := taskcache.New(dyn, limit, logger)
	go tasks.Run(ctx)
	ticker := &taskstatus.Ticker{
		Cache:         tasks,
		Writer:        taskWriter{dyn: dyn},
		Store:         st,
		SandboxStatus: ready.Status,
		Validate:      options,
		Fence:         activity.TenantFence,
		Now:           time.Now,
		Logger:        logger,
	}
	return []func(context.Context){ticker.Run}, nil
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
