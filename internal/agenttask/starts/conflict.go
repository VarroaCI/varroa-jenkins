package starts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// ConflictConsumerName is the durable consumer of the conflict checks.
const ConflictConsumerName = "agent-task-conflicts"

// ConflictConsumerConfig returns the config of the durable consumer. AckWait covers the
// read of the pull request (20 s) and the merge check (90 s), with a reserve of 40 s.
func ConflictConsumerConfig() *nats.ConsumerConfig {
	cfg := ConsumerConfig()
	cfg.Durable, cfg.FilterSubject, cfg.AckWait = ConflictConsumerName, startreq.ConflictWildcard, 150*time.Second
	return cfg
}

// MergeChecker asks the operator whether git can merge two commits.
type MergeChecker interface {
	MergeCheck(ctx context.Context, cluster string, req forgeapi.MergeCheckRequest) (forgeapi.MergeCheckReply, error)
}

// ConflictHandler takes a conflict check from the stream to a follow-up.
type ConflictHandler struct {
	Creator   RowCreator
	FollowUps FollowUps
	Merge     MergeChecker
	Logger    *slog.Logger
}

// RunConflicts pulls the conflict checks until ctx ends.
func RunConflicts(ctx context.Context, conn *bus.Conn, h ConflictHandler) {
	pull(ctx, conn, ConflictConsumerConfig(), h.Handle, h.Logger)
}

// Handle processes one message. A check that finds no conflict writes no row.
func (h ConflictHandler) Handle(ctx context.Context, msg Message, data []byte) {
	var c startreq.ConflictCheck
	if err := startreq.DecodeStrict(data, &c); err != nil || c.PullRequest < 1 || c.Target == "" {
		h.Logger.Warn("agent task conflict check: the message does not decode")
		_ = msg.Term()
		return
	}
	outcome, err := h.check(ctx, c)
	log := h.Logger.With("task", c.Namespace+"/"+c.Name, "pullRequest", c.PullRequest)
	if err != nil {
		log.Warn("agent task conflict check", "error", err.Error())
		_ = msg.NakWithDelay(retryDelay)
		return
	}
	log.Info("agent task conflict check", "outcome", outcome)
	_ = msg.Ack()
}

// finalMergeCodes list the answers of the operator that a repeat cannot change.
var finalMergeCodes = []string{
	forgeapi.CodeRepositoryTooLarge, forgeapi.CodeNoMatchingCredential, forgeapi.CodeForgeUnsupported,
	forgeapi.CodeNotFound, forgeapi.CodeTenantChanged,
}

func (h ConflictHandler) check(ctx context.Context, c startreq.ConflictCheck) (outcome string, err error) {
	t, tenantUID, err := h.FollowUps.task(startreq.StartRequest{Namespace: c.Namespace, Name: c.Name, Tenant: c.Tenant})
	if err != nil {
		return "", err
	}
	if t == nil || t.UID != c.TaskUID || tenantUID != c.TenantUID || !followup.HasCause(t, agent.CauseConflict) {
		return "the task changed", nil
	}
	row, err := h.FollowUps.Records.PullRequestRow(ctx, accept.Principal(t), c.PullRequest)
	if errors.Is(err, store.ErrNotFound) {
		return "no record", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the record of the pull request: %w", err)
	}
	facts, ok, err := h.FollowUps.AutomaticFacts(ctx, t, tenantUID, row, agent.CauseConflict)
	if err != nil {
		return "", err
	}
	// Another target head means that a newer push has its own message.
	if !ok || facts.FollowUp.Base != row.Record.Base || facts.FollowUp.Target != c.Target {
		return "the pull request changed", nil
	}
	reply, err := h.Merge.MergeCheck(ctx, h.FollowUps.Cluster, forgeapi.MergeCheckRequest{
		Tenant: c.Tenant, TenantUID: string(c.TenantUID), Repo: row.Record.Repository, Head: facts.FollowUp.Head, Target: c.Target,
	})
	switch {
	case err != nil:
		return "", fmt.Errorf("check the merge: %w", err)
	case !reply.OK && slices.Contains(finalMergeCodes, reply.Code):
		return reply.Code, nil
	case !reply.OK:
		return "", fmt.Errorf("check the merge: %s: %s", reply.Code, reply.Error)
	case reply.Result != forgeapi.MergeConflict:
		return reply.Result, nil
	}
	_, created, err := h.Creator.Create(ctx, startreq.StartRequest{
		Namespace: c.Namespace, Name: c.Name, Tenant: c.Tenant, TenantUID: c.TenantUID,
		TriggerType: startreq.TriggerFollowUp, PullRequest: c.PullRequest, Cause: agent.CauseConflict,
		TriggerKey: followup.Key(c.TaskUID, c.PullRequest, facts.FollowUp.Head, agent.CauseConflict, ""),
	}, facts)
	if err != nil {
		return "", err
	}
	return string(created), nil
}
