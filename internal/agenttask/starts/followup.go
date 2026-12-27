package starts

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// FollowUp is what the caller read about a pull request before the lock. The start
// check reads the row again under the lock.
type FollowUp struct {
	Row store.PullRequestRow
	// State is open, closed, or merged. Head and Target are the present heads of the
	// pull request and of its base branch Base.
	State, Head, Base, Target string
	// Automatic is true when no person asked. The checks then drop the request in each
	// case in which a person gets a skipped run.
	Automatic bool
}

// Records reads the record of a pull request.
type Records interface {
	PullRequestRowOfBranch(ctx context.Context, principal, branch string) (store.PullRequestRow, error)
	PullRequestRow(ctx context.Context, principal string, number int) (store.PullRequestRow, error)
}

// FollowUps reads what the start check needs about the pull request of a task.
type FollowUps struct {
	Cache   Cache
	Records Records
	Forge   ForgeRelay
	Cluster string
}

// record returns the record row that gives the task of r the right to change the pull
// request. found is false when repo is not the workspace repository, or when no row
// passes followup.Owns.
func (f FollowUps) record(ctx context.Context, t *v1alpha1.AgentTask, tenantUID types.UID, repo string, number int) (row store.PullRequestRow, found bool, err error) {
	if !followup.SameRepository(t, repo) {
		return row, false, nil
	}
	row, err = f.Records.PullRequestRow(ctx, accept.Principal(t), number)
	if errors.Is(err, store.ErrNotFound) {
		return row, false, nil
	}
	if err != nil {
		return row, false, fmt.Errorf("read the record of the pull request: %w", err)
	}
	return row, followup.Owns(row, t, tenantUID), nil
}

// pull reads the pull request at this time. A pull request that does not exist answers
// the state closed and nothing else. A reply with no state comes from an operator of an
// earlier version, and it is an error, because the caller tries again.
func (f FollowUps) pull(ctx context.Context, tenant, repo string, number int) (forgeapi.PullInfoReply, error) {
	if f.Forge == nil {
		return forgeapi.PullInfoReply{}, errors.New("the forge relay is not configured")
	}
	reply, err := f.Forge.PullInfo(ctx, f.Cluster, forgeapi.PullInfoRequest{Tenant: tenant, Repo: repo, Number: number})
	switch {
	case err != nil:
		return reply, fmt.Errorf("read the pull request: %w", err)
	case reply.Code == forgeapi.CodeNotFound:
		return forgeapi.PullInfoReply{State: forge.PullClosed}, nil
	case !reply.OK:
		return reply, fmt.Errorf("read the pull request: %s: %s", reply.Code, reply.Error)
	case reply.HeadSHA == "" || reply.State == "" || reply.TargetSHA == "":
		return reply, errors.New("read the pull request: the reply has no head, no state, or no target commit")
	}
	return reply, nil
}

// followUpOf joins the two reads. ok is false when the pull request has another source
// branch now, because the record then gives no right any more.
func followUpOf(row store.PullRequestRow, pull forgeapi.PullInfoReply) (f *FollowUp, ok bool) {
	if pull.HeadSHA != "" && (pull.Fork || pull.HeadRef != row.Record.Branch) {
		return nil, false
	}
	return &FollowUp{Row: row, State: pull.State, Head: pull.HeadSHA, Base: pull.BaseRef, Target: pull.TargetSHA}, true
}

// byHand reads the facts of a request by hand for a pull request.
func (f FollowUps) byHand(ctx context.Context, r startreq.StartRequest) (Facts, error) {
	facts := Facts{Cause: r.Cause, PullRequest: r.PullRequest}
	t, tenant, err := f.task(r)
	if err != nil || t == nil {
		return facts, err
	}
	facts.Skip = agent.SkipNotOwnPullRequest
	if t.Spec.Workspace == nil {
		return facts, nil
	}
	ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
	defer cancel()
	repo := t.Spec.Workspace.Repository
	row, found, err := f.record(ctx, t, tenant, repo, r.PullRequest)
	if err != nil || !found {
		return facts, err
	}
	pull, err := f.pull(ctx, r.Tenant, repo, r.PullRequest)
	if err != nil {
		return facts, err
	}
	if followUp, ok := followUpOf(row, pull); ok {
		facts.Skip, facts.FollowUp = "", followUp
	}
	return facts, nil
}

// AutomaticFacts reads the pull request of an automatic follow-up. ok is false when no
// run can start, and the caller then writes no row. row is the record that the caller
// read.
func (f FollowUps) AutomaticFacts(ctx context.Context, t *v1alpha1.AgentTask, tenantUID types.UID, row store.PullRequestRow, cause string) (facts Facts, ok bool, err error) {
	if !followup.HasCause(t, cause) || !followup.Owns(row, t, tenantUID) {
		return facts, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
	defer cancel()
	pull, err := f.pull(ctx, t.Spec.TenantRef.Name, row.Record.Repository, row.Record.Number)
	if err != nil {
		return facts, false, err
	}
	followUp, ok := followUpOf(row, pull)
	if !ok || pull.State != forge.PullOpen || pull.HeadSHA != row.Record.Head {
		return facts, false, nil
	}
	followUp.Automatic = true
	return Facts{Cause: cause, PullRequest: row.Record.Number, FollowUp: followUp}, true, nil
}

// task returns the present task of r and the UID of its Tenant. A nil task means that
// the start check drops the request.
func (f FollowUps) task(r startreq.StartRequest) (*v1alpha1.AgentTask, types.UID, error) {
	if !f.Cache.Synced() {
		return nil, "", ErrNotSynced
	}
	t, tenant := present(f.Cache.Snapshot(), r)
	if t == nil {
		return nil, "", nil
	}
	return t, tenant.UID, nil
}

// errDrop means that an automatic request starts no run and writes no row.
var errDrop = errors.New("the follow-up is dropped")

// errStale means that the record changed after the reads of the caller.
var errStale = errors.New("the record of the pull request changed; the request comes again")

// checkFollowUp applies the rules of a follow-up under the lock. It returns the record
// of the new run, or the reason to skip it. It returns errDrop when an automatic request
// writes no row.
func (c *Creator) checkFollowUp(ctx context.Context, tx pgx.Tx, t *v1alpha1.AgentTask, tenantUID types.UID, number int, cause string, f FollowUp) (*agent.PullRequest, agent.SkipReason, error) {
	row, err := c.PG.PullRequestRowTx(ctx, tx, accept.Principal(t), number)
	owns := err == nil && followup.Owns(row, t, tenantUID)
	switch {
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return nil, "", err
	case f.Automatic && (!owns || !followup.HasCause(t, cause)):
		return nil, "", errDrop
	case !owns:
		return nil, agent.SkipNotOwnPullRequest, nil
	case row.Active():
		return nil, agent.SkipPullRequestBusy, nil
	case row.ID != f.Row.ID || row.Record.Head != f.Row.Record.Head:
		return nil, "", errStale
	case f.State != forge.PullOpen:
		return nil, agent.SkipPullRequestClosed, nil
	case f.Automatic && row.Record.Round >= followup.MaxRounds:
		return nil, agent.SkipFollowUpLimit, nil
	}
	round := 0
	if f.Automatic {
		round = row.Record.Round + 1
	}
	rec := startRecord(row.Record, f, round)
	return &rec, "", nil
}

// startRecord returns the record of a new run that starts at the present heads.
func startRecord(rec agent.PullRequest, f FollowUp, round int) agent.PullRequest {
	rec.Head, rec.StartHead, rec.TargetHead, rec.Base, rec.Round = f.Head, f.Head, f.Target, f.Base, round
	return rec
}
