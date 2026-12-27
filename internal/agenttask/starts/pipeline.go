package starts

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// taskBranchPrefix starts the name of each branch that a run of a task pushes.
const taskBranchPrefix = "varroa/"

// taskRefMessage is the text of the task_status event of a run that does not start at the
// commit of its build.
const taskRefMessage = "The run used the ref of the task and not the commit of the build."

// PipelineStart is the answer to one ask of a build. Outcome is Created, Skipped,
// Existing, or Refused. Session is empty for Refused, and Reason is a refusal reason of
// pipeapi only for Refused.
type PipelineStart struct {
	Session agent.Session
	Outcome Outcome
	Reason  string
}

func refusedStart(reason string) PipelineStart {
	return PipelineStart{Outcome: Refused, Reason: reason}
}

// branchFacts is what a start on a task branch read before the lock.
type branchFacts struct {
	// row is the newest record of the branch, or nil.
	row *store.PullRequestRow
	// pull is nil when the start did not read the forge.
	pull *forgeapi.PullInfoReply
}

// StartPipeline runs the start check of a build. Its order differs from the order of
// Create, and it always answers the build: no ask is dropped. An error means that the
// same ask can get an answer later. The unique index of the pipeline keys lets one key
// make one row, also when two asks use two locks.
func (c *Creator) StartPipeline(ctx context.Context, ask pipeapi.StartAsk, pulls FollowUps) (PipelineStart, error) {
	for {
		if !c.Cache.Synced() {
			return PipelineStart{}, ErrNotSynced
		}
		t, tenant := askedTask(c.Cache.Snapshot(), ask)
		if t == nil {
			return refusedStart(pipeapi.ReasonTaskNotAvailable), nil
		}
		// A read of the operator under the lock would hold a connection of the pool.
		ready, _ := c.SandboxReady(ctx, ask.Tenant)
		facts, err := pulls.branch(ctx, t, tenant.UID, ask)
		if err != nil {
			return PipelineStart{}, err
		}
		out, err := c.startLocked(ctx, ask, t.Namespace, ready, facts)
		if !errors.Is(err, errStale) {
			return out, err
		}
	}
}

// startLocked runs the check under the lock of the task in the namespace. errStale means
// that facts are old.
func (c *Creator) startLocked(ctx context.Context, ask pipeapi.StartAsk, namespace string, ready bool, facts branchFacts) (PipelineStart, error) {
	var out PipelineStart
	s, events, created, expired, err := c.PG.CreateUnderLockBefore(ctx, "agenttask:"+namespace+"/"+ask.Task, ask.Deadline,
		func(ctx context.Context, tx pgx.Tx) (agent.Session, []agent.EventInput, bool, error) {
			row, events, answer, err := c.decidePipeline(ctx, tx, ask, namespace, ready, facts)
			if errors.Is(err, errStale) {
				var late bool
				if err := tx.QueryRow(ctx, `SELECT clock_timestamp() > $1`, ask.Deadline).Scan(&late); err != nil {
					return agent.Session{}, nil, false, fmt.Errorf("read the clock: %w", err)
				}
				if late {
					out = refusedStart(pipeapi.ReasonExpired)
					return agent.Session{}, nil, false, nil
				}
			}
			if err != nil {
				return agent.Session{}, nil, false, err
			}
			if answer != nil {
				out = *answer
				return agent.Session{}, nil, false, nil
			}
			return row, events, true, nil
		})
	switch {
	case err != nil:
		return PipelineStart{}, err
	case expired:
		return refusedStart(pipeapi.ReasonExpired), nil
	case !created:
		return out, nil
	}
	c.notify(s, len(events))
	if s.State == agent.StateSkipped {
		return PipelineStart{Session: s, Outcome: Skipped}, nil
	}
	return PipelineStart{Session: s, Outcome: Created}, nil
}

// decidePipeline applies the checks under the lock. It returns the new row, or an answer
// that writes no row.
func (c *Creator) decidePipeline(ctx context.Context, tx pgx.Tx, ask pipeapi.StartAsk, namespace string, ready bool, facts branchFacts) (agent.Session, []agent.EventInput, *PipelineStart, error) {
	fail := func(err error) (agent.Session, []agent.EventInput, *PipelineStart, error) {
		return agent.Session{}, nil, nil, err
	}
	answer := func(p PipelineStart) (agent.Session, []agent.EventInput, *PipelineStart, error) {
		return agent.Session{}, nil, &p, nil
	}
	key := pipeapi.Key(ask.Caller.RunID, ask.Caller.StepID, ask.Caller.Attempt)
	old, err := c.PG.SessionByPipelineKeyTx(ctx, tx, key)
	switch {
	case err == nil:
		snap, err := snapshot.Read(old)
		if err != nil {
			return fail(err)
		}
		if !sameCaller(snap.Caller, ask.Caller) {
			return answer(refusedStart(pipeapi.ReasonTaskNotAvailable))
		}
		return answer(PipelineStart{Session: old, Outcome: Existing})
	case !errors.Is(err, store.ErrNotFound):
		return fail(err)
	}

	now := c.Now().UTC()
	t, tenant := askedTask(c.Cache.Snapshot(), ask)
	if t == nil || t.Namespace != namespace || !accept.Enabled(t) || ask.Caller.Tenant != ask.Tenant {
		return answer(refusedStart(pipeapi.ReasonTaskNotAvailable))
	}
	index := pipelineTrigger(t, ask.Caller)
	if index < 0 {
		return answer(refusedStart(pipeapi.ReasonTaskNotAvailable))
	}
	settings, err := c.Settings(ctx, tx)
	if err != nil {
		return fail(fmt.Errorf("read settings: %w", err))
	}

	snap := snapshot.From(t, tenant, startreq.StartRequest{
		TriggerType: v1alpha1.AgentTaskTriggerPipeline, TriggerIndex: index, TriggerKey: key,
		Inputs: ask.Inputs, RequestedBy: pipeapi.Actor(ask.Caller.Tenant, ask.Caller.RunID),
	}, settings, c.Validate, c.Cluster, now)
	snap.Caller = &snapshot.Caller{
		Cluster: ask.Caller.Cluster, Tenant: ask.Caller.Tenant, RunID: ask.Caller.RunID,
		StepID: ask.Caller.StepID, Attempt: ask.Caller.Attempt, Wait: ask.Caller.Wait,
	}
	principal := accept.Principal(t)
	number := 0
	var skip agent.SkipReason
	if onTaskBranch(t, ask) {
		round, err := c.checkBranch(ctx, tx, t, tenant.UID, ask, facts)
		if err != nil {
			return fail(err)
		}
		if round.refused != "" {
			return answer(refusedStart(round.refused))
		}
		skip = round.skip
		if skip != agent.SkipNotOwnPullRequest {
			number = facts.row.Record.Number
			snap.Trigger.Type, snap.Cause, snap.PullRequest = startreq.TriggerFollowUp, ask.Cause, round.record
		}
	}
	if skip == "" && settings.Paused {
		skip = agent.SkipKillSwitch
	}
	if skip == "" {
		// A build never ends the run of another caller.
		limits := snap.Limits
		limits.ConcurrencyPolicy = v1alpha1.AgentTaskConcurrencySkip
		if skip, _, err = c.capacity(ctx, tx, principal, limits, snap.Tenant, ready, now); err != nil {
			return fail(err)
		}
	}
	taskRef := false
	switch {
	case skip != "":
		snap.PullRequest = nil
	case snap.PullRequest != nil || snap.Workspace == nil:
	case usableRevision(t, ask.Trusted):
		snap.Build = &snapshot.BuildRevision{Ref: ask.Trusted.Ref, Commit: ask.Trusted.Commit}
	default:
		taskRef = true
	}
	row, events, err := newRow(snap, principal, number, skip, "", now)
	if err != nil {
		return fail(err)
	}
	if taskRef {
		ev, err := agent.NewEvent(agent.EventTaskStatus, agent.TaskStatusPayload{Phase: agent.PhaseTaskRef, Message: taskRefMessage})
		if err != nil {
			return fail(err)
		}
		events = append(events, ev)
	}
	return row, events, nil, nil
}

// usableRevision reports whether the run can start at the revision. A ref without a commit
// would start the run at the tip of a ref that the task does not name.
func usableRevision(t *v1alpha1.AgentTask, r *pipeapi.Revision) bool {
	return r != nil && followup.SameRepository(t, r.Repository) && forgeurl.IsFullRef(r.Ref) && forgeurl.IsCommitSHA(r.Commit)
}

// askedTask returns the accepted task of the ask and its Tenant object, or nil. The UID
// tells the Tenant object of the admission from a later one with the same name.
func askedTask(in accept.Input, ask pipeapi.StartAsk) (*v1alpha1.AgentTask, *v1alpha1.Tenant) {
	t, ok := accept.Resolve(in, ask.Tenant, ask.Task)
	if !ok {
		return nil, nil
	}
	tenant := accept.TenantOf(in, t)
	if tenant == nil || tenant.UID != ask.TenantUID {
		return nil, nil
	}
	return t, tenant
}

// sameCaller compares the parts that name one attempt of one step. The wait mode and the
// job path do not name it.
func sameCaller(stored *snapshot.Caller, c pipeapi.Caller) bool {
	return stored != nil && stored.Cluster == c.Cluster && stored.Tenant == c.Tenant &&
		stored.RunID == c.RunID && stored.StepID == c.StepID && stored.Attempt == c.Attempt
}

// pipelineTrigger returns the index of the first pipeline trigger that permits the job of
// the caller, or -1.
func pipelineTrigger(t *v1alpha1.AgentTask, c pipeapi.Caller) int {
	for i, trigger := range t.Spec.Triggers {
		if trigger.Type == v1alpha1.AgentTaskTriggerPipeline && jobMatches(trigger.Jobs, c.Tenant, c.JobPath) {
			return i
		}
	}
	return -1
}

// jobMatches reports whether jobs permits the job path. The path starts with the folder
// of the tenant, and an entry does not. An entry is one path, or a folder with a last /*
// for each job below it. An empty list permits each job of the tenant.
func jobMatches(jobs []string, tenant, path string) bool {
	job, ok := strings.CutPrefix(path, tenant+"/")
	if !ok || job == "" {
		return false
	}
	if len(jobs) == 0 {
		return true
	}
	for _, entry := range jobs {
		folder, below := strings.CutSuffix(entry, "/*")
		switch {
		case strings.Contains(folder, "*"):
		case below && folder != "" && strings.HasPrefix(job, folder+"/"):
			return true
		case !below && job == entry:
			return true
		}
	}
	return false
}

// onTaskBranch reports whether the start is a round or no run.
func onTaskBranch(t *v1alpha1.AgentTask, ask pipeapi.StartAsk) bool {
	return t.Spec.Outputs.PullRequest != nil && strings.HasPrefix(ask.SourceBranch, taskBranchPrefix)
}

// mayOwn reports whether the record and the build can name one pull request of the task.
// The heads and the state need the forge.
func mayOwn(row store.PullRequestRow, t *v1alpha1.AgentTask, tenantUID types.UID, ask pipeapi.StartAsk) bool {
	return followup.Owns(row, t, tenantUID) && ask.Trusted != nil && followup.SameRepository(t, ask.Trusted.Repository)
}

// branch reads the record of the branch of the build, and then the pull request on the
// forge when the record can be the one of the task.
func (f FollowUps) branch(ctx context.Context, t *v1alpha1.AgentTask, tenantUID types.UID, ask pipeapi.StartAsk) (branchFacts, error) {
	var out branchFacts
	if !onTaskBranch(t, ask) {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
	defer cancel()
	row, err := f.Records.PullRequestRowOfBranch(ctx, accept.Principal(t), ask.SourceBranch)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("read the record of the branch: %w", err)
	}
	out.row = &row
	if !mayOwn(row, t, tenantUID, ask) {
		return out, nil
	}
	pull, err := f.pull(ctx, ask.Tenant, row.Record.Repository, row.Record.Number)
	if err != nil {
		return out, err
	}
	out.pull = &pull
	return out, nil
}

// branchRound is the result of checkBranch. One of the fields is set.
type branchRound struct {
	record  *agent.PullRequest
	skip    agent.SkipReason
	refused string
}

// checkBranch applies the task branch rule under the lock. The first line that applies
// wins. The old facts come first, because they must not decide about a changed head.
// checkFollowUp has another order, and it drops a request that this rule answers.
func (c *Creator) checkBranch(ctx context.Context, tx pgx.Tx, t *v1alpha1.AgentTask, tenantUID types.UID, ask pipeapi.StartAsk, facts branchFacts) (branchRound, error) {
	notOwn := branchRound{skip: agent.SkipNotOwnPullRequest}
	row, err := c.PG.PullRequestRowOfBranchTx(ctx, tx, accept.Principal(t), ask.SourceBranch)
	found := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return branchRound{}, fmt.Errorf("read the record of the branch: %w", err)
	}
	if found != (facts.row != nil) || found && (row.ID != facts.row.ID || row.Record.Head != facts.row.Record.Head) {
		return branchRound{}, errStale
	}
	if !found || !mayOwn(row, t, tenantUID, ask) {
		return notOwn, nil
	}
	if facts.pull == nil {
		// An edit of the task during the wait for the lock made the record its own.
		return branchRound{}, errStale
	}
	pull, ok := followUpOf(row, *facts.pull)
	switch {
	case !ok || pull.State != forge.PullOpen || pull.Head != row.Record.Head || pull.Head != ask.Trusted.Commit:
		return notOwn, nil
	case !followup.HasCause(t, ask.Cause):
		return branchRound{refused: pipeapi.ReasonFollowUpNotAllowed}, nil
	case row.Active():
		return branchRound{skip: agent.SkipPullRequestBusy}, nil
	case row.Record.Round >= followup.MaxRounds:
		return branchRound{skip: agent.SkipFollowUpLimit}, nil
	}
	rec := startRecord(row.Record, *pull, row.Record.Round+1)
	return branchRound{record: &rec}, nil
}
