package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const (
	// agentTaskWriteTimeout bounds one write on the operator. It stays under
	// taskapi.WriteTimeout, so the operator returns its own reply first.
	agentTaskWriteTimeout = 25 * time.Second
	// agentTaskConcurrency limits the writes that one replica runs at a time on
	// one verb subject.
	agentTaskConcurrency = 4
	// agentTaskDeleteAttempts bounds the reads of a delete whose object changes
	// between the read and the delete. The status ticker writes the object too.
	agentTaskDeleteAttempts = 3
)

// agentTasksCells gives the reconciler the sender of the feature state for the cells.
// enabled is the signal of this operator. The operator of a member cluster has none, and
// it sets the sender too, because a cell must also get the value off.
func agentTasksCells(enabled bool, reconciler *controller.Reconciler, tr controller.AgentTasksStateTransport, logger *slog.Logger) {
	reconciler.SetAgentTasksState(&controller.AgentTasksStateSender{Enabled: enabled, Transport: tr, Now: time.Now, Logger: logger})
}

// agentTaskCluster is the slice of the cluster client that the checks read.
type agentTaskCluster interface {
	GetNamespace(ctx context.Context, name string) (*corev1.Namespace, error)
	ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error)
}

// agentTaskOps writes AgentTask objects for the write routes of the BFF.
type agentTaskOps struct {
	store   crdstore.Backend
	cluster agentTaskCluster
	logger  *slog.Logger
}

// agentTaskRefusal is a refused write. Error is safe for the caller.
type agentTaskRefusal struct{ code, message string }

func (e *agentTaskRefusal) Error() string { return e.message }

func refuseAgentTask(code, format string, args ...any) error {
	return &agentTaskRefusal{code: code, message: fmt.Sprintf(format, args...)}
}

// apply creates one task or replaces the spec of one task.
func (o agentTaskOps) apply(ctx context.Context, req taskapi.ApplyRequest) error {
	tenant, err := o.checkTarget(ctx, req.Tenant, req.Namespace)
	if err != nil {
		return err
	}
	_, err = o.cluster.GetNamespace(ctx, req.Namespace)
	if apierrors.IsNotFound(err) {
		return refuseAgentTask(taskapi.CodeNamespace, "the namespace %q does not exist", req.Namespace)
	}
	if err != nil {
		return fmt.Errorf("read namespace: %w", err)
	}
	if err := o.checkCredentials(ctx, tenant, &req.Spec); err != nil {
		return err
	}
	req.Spec.TenantRef = v1alpha1.AgentTaskTenantRef{Name: req.Tenant}
	if req.Create {
		err = crdstore.Create(ctx, o.store, &v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: req.Name},
			Spec:       req.Spec,
		})
	} else {
		// The mutation keeps the metadata of the object, such as the labels of a
		// GitOps tool, and it tests the Tenant on the version that it replaces.
		_, err = crdstore.Mutate(ctx, o.store, req.Name, req.Namespace, func(live *v1alpha1.AgentTask) (bool, error) {
			if live.Spec.TenantRef.Name != req.Tenant {
				return false, agentTaskNotFound(req.Tenant, req.Namespace, req.Name)
			}
			live.Spec = *req.Spec.DeepCopy()
			return true, nil
		})
	}
	switch {
	case apierrors.IsAlreadyExists(err):
		return refuseAgentTask(taskapi.CodeExists, "the namespace %q already holds an AgentTask named %q", req.Namespace, req.Name)
	case apierrors.IsNotFound(err):
		return agentTaskNotFound(req.Tenant, req.Namespace, req.Name)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return refuseAgentTask(taskapi.CodeInvalid, "%s", apiServerText(err))
	}
	return err
}

// remove deletes one task of the Tenant.
func (o agentTaskOps) remove(ctx context.Context, req taskapi.DeleteRequest) error {
	if _, err := o.checkTarget(ctx, req.Tenant, req.Namespace); err != nil {
		return err
	}
	var err error
	for range agentTaskDeleteAttempts {
		var live *v1alpha1.AgentTask
		live, err = crdstore.Get[v1alpha1.AgentTask](ctx, o.store, req.Name, req.Namespace)
		if apierrors.IsNotFound(err) || err == nil && live.Spec.TenantRef.Name != req.Tenant {
			return agentTaskNotFound(req.Tenant, req.Namespace, req.Name)
		}
		if err != nil {
			return fmt.Errorf("read agent task: %w", err)
		}
		err = crdstore.DeleteIfUnchanged[v1alpha1.AgentTask](ctx, o.store, req.Name, req.Namespace, string(live.UID), live.ResourceVersion)
		if !apierrors.IsConflict(err) {
			return err
		}
	}
	return err
}

// checkTarget applies the Tenant and namespace rules of each write, and
// returns the Tenant.
func (o agentTaskOps) checkTarget(ctx context.Context, tenant, namespace string) (*v1alpha1.Tenant, error) {
	t, err := crdstore.Get[v1alpha1.Tenant](ctx, o.store, tenant, "")
	if apierrors.IsNotFound(err) || err == nil && t.Spec.Pipelines == nil {
		return nil, refuseAgentTask(taskapi.CodeTenant, "the pipelines tenant %q does not exist", tenant)
	}
	if err != nil {
		return nil, fmt.Errorf("read tenant: %w", err)
	}
	if !slices.Contains(t.Spec.Namespaces, namespace) {
		return nil, refuseAgentTask(taskapi.CodeNamespace, "the tenant %q does not list the namespace %q", tenant, namespace)
	}
	return t, nil
}

// checkCredentials refuses a reach entry with a declaration that the Tenant does
// not have for its tasks, and one that names a forge credential of the Tenant.
// Only the operator uses those Secrets. A reach Secret is in the agent namespace of
// the Tenant, whatever the namespace of the task is.
func (o agentTaskOps) checkCredentials(ctx context.Context, tenant *v1alpha1.Tenant, spec *v1alpha1.AgentTaskSpec) error {
	if problems := validate.Declarations(spec, tenant); len(problems) > 0 {
		return refuseAgentTask(taskapi.CodeInvalid, "%s: %s", problems[0].Field, problems[0].Message)
	}
	namesSecret := func(r v1alpha1.AgentTaskReach) bool { return r.Credential != nil && r.Credential.SecretRef != nil }
	if !slices.ContainsFunc(spec.Reach, namesSecret) {
		return nil
	}
	namespace := tenant.Spec.Pipelines.AgentNamespace
	if namespace == "" {
		return refuseAgentTask(taskapi.CodeInvalid, "reach: the Tenant has no agent namespace")
	}
	records, err := o.cluster.ListSecrets(ctx, namespace, v1alpha1.TenantCredentialSelector)
	if err != nil {
		return fmt.Errorf("list tenant credentials: %w", err)
	}
	for i, r := range spec.Reach {
		if !namesSecret(r) {
			continue
		}
		name := r.Credential.SecretRef.Name
		if slices.ContainsFunc(records, func(rec map[string][]byte) bool { return string(rec["_name"]) == name }) {
			return refuseAgentTask(taskapi.CodeInvalid,
				"reach[%d].credential: the reach entry %q names the Secret %q, which is a forge credential of the tenant", i, r.Host, name)
		}
	}
	return nil
}

func agentTaskNotFound(tenant, namespace, name string) error {
	return refuseAgentTask(taskapi.CodeNotFound, "the tenant %q has no AgentTask %q in the namespace %q", tenant, name, namespace)
}

// apiServerText returns the message of the API server, which names the refused
// field, without the text that a caller of the client wraps around it.
func apiServerText(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return status.Status().Message
	}
	return err.Error()
}

// handleAgentTaskApply answers one operator.<cluster>.agenttasks.apply request.
// A replica that does not own the shard of the Tenant returns nil, so it sends
// no reply.
func handleAgentTaskApply(ctx context.Context, ops agentTaskOps, enter shardEnterer, data []byte) []byte {
	var req taskapi.ApplyRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return ops.reply(taskapi.VerbApply, "", "", "", "", refuseAgentTask(taskapi.CodeInvalid, "the request is not valid"))
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, agentTaskWriteTimeout)
	defer cancel()
	return ops.reply(taskapi.VerbApply, req.Tenant, req.Namespace, req.Name, req.Actor, ops.apply(rctx, req))
}

// handleAgentTaskDelete answers one operator.<cluster>.agenttasks.delete
// request. The ownership rule is the same as handleAgentTaskApply.
func handleAgentTaskDelete(ctx context.Context, ops agentTaskOps, enter shardEnterer, data []byte) []byte {
	var req taskapi.DeleteRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return ops.reply(taskapi.VerbDelete, "", "", "", "", refuseAgentTask(taskapi.CodeInvalid, "the request is not valid"))
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, agentTaskWriteTimeout)
	defer cancel()
	return ops.reply(taskapi.VerbDelete, req.Tenant, req.Namespace, req.Name, req.Actor, ops.remove(rctx, req))
}

// reply logs the outcome of one write and encodes it. A fault keeps its cause in
// the log only.
func (o agentTaskOps) reply(verb, tenant, namespace, name, actor string, err error) []byte {
	log := o.logger.With("verb", verb, "tenant", tenant, "namespace", namespace, "task", name, "actor", actor)
	out := taskapi.Reply{OK: err == nil}
	var refusal *agentTaskRefusal
	switch {
	case err == nil:
		log.Info("agent task written")
	case errors.As(err, &refusal):
		out.Code, out.Error = refusal.code, refusal.message
		log.Info("agent task write refused", "code", refusal.code)
	default:
		out.Code, out.Error = taskapi.CodeInternal, "the operator cannot write the agent task now; try again"
		log.Error("agent task write failed", "error", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		// The reply holds only strings and a boolean, so this is unreachable.
		return nil
	}
	return data
}

// agentTaskRunner serves one agent task verb on every replica. It subscribes
// with no queue group, because only the shard owner of the Tenant may answer.
type agentTaskRunner struct {
	busConn *bus.Conn
	cluster string
	verb    string
	handle  func(ctx context.Context, data []byte) []byte
	logger  *slog.Logger
}

// NeedLeaderElection reports that the runner runs on every replica.
func (r *agentTaskRunner) NeedLeaderElection() bool { return false }

// Start serves the verb until ctx ends.
func (r *agentTaskRunner) Start(ctx context.Context) error {
	subject := bus.OperatorAgentTasksSubject(r.cluster, r.verb)
	sub, err := r.busConn.ServeRequestsConcurrently(subject, "", agentTaskConcurrency, func(data []byte) []byte {
		return r.handle(ctx, data)
	})
	if err != nil {
		return fmt.Errorf("subscribe agent task %s: %w", r.verb, err)
	}
	<-ctx.Done()
	if err := sub.Unsubscribe(); err != nil {
		r.logger.Warn("unsubscribe agent task verb failed", "verb", r.verb, "error", err)
	}
	return nil
}
