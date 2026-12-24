package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	// waitingEvery is the time between two visits of the waiting runs.
	waitingEvery = time.Minute
	waitingMax   = 500
	eventPage    = 200
	// systemActor resolves the approval of a run whose task or Tenant is gone.
	systemActor = "system"
)

// ForgeRelay sends the forge requests of a push to the operator.
type ForgeRelay interface {
	BundleCheck(ctx context.Context, cluster string, req forgeapi.BundleCheckRequest) (forgeapi.BundleCheckReply, error)
	PullRequest(ctx context.Context, cluster string, req forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, error)
	PullUpdate(ctx context.Context, cluster string, req forgeapi.PullUpdateRequest) (forgeapi.PullUpdateReply, error)
}

// FinishPullRequest handles the bundle of a run that ended with the exit code 0.
// A run with no bundle is not handled. An error means that a later tick tries
// again: each step is safe to repeat, also the push.
func (s *Supervisor) FinishPullRequest(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) (handled bool, err error) {
	if held, err := s.present(snap); err != nil || !held || sess.TaskReport().CancelRequested {
		if err == nil {
			s.end(ctx, sess, agent.StateCancelled, "", "")
		}
		return err == nil, err
	}
	if snap.Fork && snap.Outputs.PullRequest != nil && !snap.Probe {
		return true, s.endFork(ctx, sess)
	}
	bundle, result, err := s.results(ctx, sess.ID)
	if err != nil || bundle.SHA256 == "" || snap.Outputs.PullRequest == nil || snap.Workspace == nil {
		return false, err
	}
	run := sess.ID.String()
	check, err := s.Forge.BundleCheck(ctx, s.Cluster, forgeapi.BundleCheckRequest{
		Tenant: snap.Tenant, TenantUID: string(snap.TenantUID), Repo: snap.Workspace.Repository,
		RunID: run, SHA256: bundle.SHA256, BaseCommit: snap.BaseCommit, Target: targetHead(snap),
	})
	if err != nil {
		return false, fmt.Errorf("check the bundle: %w", err)
	}
	if !check.OK {
		state, code, err := checkEnd(check.Status)
		if err != nil {
			return false, fmt.Errorf("check the bundle: %w", err)
		}
		message := ""
		if code != "" {
			message = check.Code + ": " + check.Error
		}
		s.end(ctx, sess, state, code, message)
		return true, nil
	}
	args := approval.Arguments{
		Repo: snap.Workspace.Repository, SHA256: bundle.SHA256, Head: check.Head,
		Commits: check.Commits, Files: check.Files, Insertions: check.Insertions, Deletions: check.Deletions, Conflicts: check.Conflicts,
	}
	if snap.IsFollowUp() {
		p := snap.PullRequest
		args.Base, args.Branch, args.PullRequestNumber, args.PullRequestURL = p.Base, p.Branch, p.Number, p.URL
	} else {
		args.Base, args.Branch = approval.Base(snap), taskbundle.Branch(snap.Task.Name, run)
		args.Title, args.Body = pullText(result, snap.Task.Name, run)
	}
	if slices.Contains(snap.Grants, v1alpha1.AgentTaskUnattendedPullRequest) {
		if ended, err := s.push(ctx, sess, snap, args); err != nil || ended {
			return ended, err
		}
	}
	return s.askPerson(ctx, sess, approval.ToolOf(snap), args)
}

// targetHead is the only commit other than the start head that the bundle can merge.
func targetHead(snap snapshot.Snapshot) string {
	if !snap.IsFollowUp() {
		return ""
	}
	return snap.PullRequest.TargetHead
}

// errForge marks a fault of the forge that a later try can heal.
var errForge = errors.New("the forge failed")

// checkEnd maps a check that is not OK to the end of the run. An error means that a
// later try can get another answer. Only a fault of the bundle itself is
// bundle_refused.
func checkEnd(st forgeapi.Status) (agent.SessionState, agent.ErrorCode, error) {
	switch st.Code {
	case forgeapi.CodeBundleHash, forgeapi.CodeBundleRefs, forgeapi.CodeBundleInvalid, forgeapi.CodeBundleHistory,
		forgeapi.CodeBundleCommits, forgeapi.CodeBundleFiles:
		return agent.StateFailed, agent.CodeBundleRefused, nil
	case forgeapi.CodeTenantChanged:
		return agent.StateCancelled, "", nil
	case forgeapi.CodeNoMatchingCredential, forgeapi.CodeForgeUnsupported, forgeapi.CodeNotFound, forgeapi.CodeRepositoryTooLarge:
		return agent.StateFailed, agent.CodeForgeFailed, nil
	case forgeapi.CodeBundleGone, forgeapi.CodeForkRun, forgeapi.CodeInvalidRequest, forgeapi.CodeRepoURLInvalid:
		return agent.StateFailed, agent.CodeFinishFailed, nil
	case forgeapi.CodeForgeUnreachable, forgeapi.CodeForgeAuthFailed, forgeapi.CodeForgeWriteDenied:
		return "", "", fmt.Errorf("%w: %w", errForge, replyError(st.Code, st.Error))
	}
	return "", "", replyError(st.Code, st.Error)
}

// endFork completes a run for a fork. Its commits start at the head of the fork, so
// a branch would put the commits of the fork into the repository, where CI trusts
// each branch.
func (s *Supervisor) endFork(ctx context.Context, sess agent.Session) error {
	ev, err := agent.NewEvent(agent.EventTaskStatus, agent.TaskStatusPayload{
		Phase: agent.PhaseForkNoPullRequest, Message: "a run for a fork opens no pull request",
	})
	if err != nil {
		return err
	}
	s.endWith(ctx, sess, agent.StateCompleted, "", []agent.EventInput{ev})
	return nil
}

// cancelled reports whether a cancel waits for the push of the run.
func (s *Supervisor) cancelled(ctx context.Context, id uuid.UUID) (bool, error) {
	now, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the run: %w", err)
	}
	return now.TaskReport().CancelRequested, nil
}

// push opens the pull request of a granted run. It answers ended when no approval
// is necessary: the run ended, or another caller ended it.
func (s *Supervisor) push(ctx context.Context, sess agent.Session, snap snapshot.Snapshot, args approval.Arguments) (ended bool, err error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return false, fmt.Errorf("read the settings: %w", err)
	}
	began, err := s.Store.BeginPush(ctx, sess.ID)
	if err != nil {
		return false, fmt.Errorf("record the push: %w", err)
	}
	if !began {
		return true, nil
	}
	// The bundle check can take 90 seconds, so the objects can be different now.
	held, err := s.present(snap)
	if err != nil {
		return false, err
	}
	// The mark of an earlier push defers a cancel, also after a restart.
	stop, err := s.cancelled(ctx, sess.ID)
	if err != nil {
		return false, err
	}
	if !held || settings.Paused || stop {
		s.end(ctx, sess, agent.StateCancelled, "", "")
		return true, nil
	}
	reply, err := s.Forge.PullRequest(ctx, s.Cluster, approval.PushRequest(sess.ID, snap, args))
	if ctx.Err() != nil {
		// The replica lost the lease or it stops. The next owner repeats the push.
		return false, ctx.Err()
	}
	if err == nil && reply.Code == forgeapi.CodePullRequestBusy {
		// Another pull request of the Tenant opens now, and this one did not start.
		// A later tick repeats it, so the grant keeps its effect. A cancel that
		// waits for the answer of the forge takes effect here.
		stop, err := s.cancelled(ctx, sess.ID)
		if err != nil {
			return false, err
		}
		if stop {
			s.end(ctx, sess, agent.StateCancelled, "", "")
			return true, nil
		}
		return false, replyError(reply.Code, reply.Error)
	}
	if code, text, final := followup.PushEnd(reply.Code); err == nil && final {
		s.end(ctx, sess, agent.StateFailed, code, text)
		return true, nil
	}
	if err == nil && !reply.OK {
		err = replyError(reply.Code, reply.Error)
	}
	if err == nil {
		if err := s.Store.SetPullRequest(ctx, sess.ID, approval.Pushed(sess.ID, snap, args, reply)); err != nil {
			return false, fmt.Errorf("record the pull request: %w", err)
		}
		s.end(ctx, sess, agent.StateCompleted, "", "")
		return true, nil
	}
	s.warn(ctx, "open the pull request of the run", sess.ID, err)
	if world, werr := s.world(); werr != nil {
		return false, werr
	} else if !world.tasks[string(snap.Task.UID)] {
		s.end(ctx, sess, agent.StateCancelled, "", "")
		return true, nil
	}
	return false, nil
}

// askPerson stops the sandbox and parks the run on its approval.
func (s *Supervisor) askPerson(ctx context.Context, sess agent.Session, tool string, args approval.Arguments) (handled bool, err error) {
	if err := s.stopSandbox(ctx, sess); err != nil {
		return false, fmt.Errorf("stop the sandbox: %w", err)
	}
	if err := s.Store.SetTaskContext(ctx, sess.ID, []string{agent.CtxReport, agent.ReportStopped}, true); err != nil {
		return false, fmt.Errorf("record the stop: %w", err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return false, err
	}
	a := agent.Approval{
		ID: uuid.New(), CallID: "pull-request-" + uuid.NewString(), Tool: tool, TargetKind: agent.TargetNone,
		Arguments: raw, RequestedAt: s.Now(), ExpiresAt: s.Now().Add(s.ApprovalExpiry()),
	}
	requested, err := agent.NewEvent(agent.EventApprovalRequested, agent.ApprovalRequestedPayload{
		ApprovalID: a.ID.String(), CallID: a.CallID, Tool: a.Tool, TargetKind: a.TargetKind, ExpiresAt: a.ExpiresAt,
	})
	if err != nil {
		return false, err
	}
	outcome, err := s.Store.CreateTaskApproval(ctx, sess.ID, a, requested)
	if err != nil {
		return false, fmt.Errorf("create the approval: %w", err)
	}
	s.Logger.Info("agent task pull request needs approval", "run", sess.ID, "tenant", sess.Tenant, "outcome", outcome)
	return true, nil
}

// world is the present view of the objects.
func (s *Supervisor) world() (*view, error) {
	if !s.Cache.Synced() {
		return nil, errors.New("the task cache is not ready")
	}
	return newView(s.Cache.Snapshot(), false), nil
}

// present reports whether the Tenant object of the run still exists.
func (s *Supervisor) present(snap snapshot.Snapshot) (bool, error) {
	world, err := s.world()
	if err != nil {
		return false, err
	}
	return world.sameTenant(snap), nil
}

// results reads the two result events of a run: the record of the bundle, which
// only the BFF writes, and the result file.
func (s *Supervisor) results(ctx context.Context, id uuid.UUID) (bundle agent.BundlePayload, result any, err error) {
	after := 0
	for {
		events, err := s.Store.Events(ctx, id, after, eventPage)
		if err != nil {
			return bundle, nil, fmt.Errorf("read the events: %w", err)
		}
		for _, ev := range events {
			after = ev.Seq
			if ev.Type != agent.EventResult {
				continue
			}
			var keys map[string]json.RawMessage
			if json.Unmarshal(ev.Payload, &keys) != nil {
				continue
			}
			if raw, ok := keys["result"]; ok {
				_ = json.Unmarshal(raw, &result)
			} else if err := json.Unmarshal(ev.Payload, &bundle); err != nil {
				return bundle, nil, fmt.Errorf("read the bundle record: %w", err)
			}
		}
		if len(events) < eventPage {
			return bundle, result, nil
		}
	}
}

// pullText returns the title and the body of the pull request. The result file is
// not trusted, so the text gets the limits of the forge rules.
func pullText(result any, task, run string) (title, body string) {
	fields, _ := result.(map[string]any)
	text := func(key string) string {
		v, _ := fields[key].(string)
		return strings.ToValidUTF8(v, "\uFFFD")
	}
	title = strings.Join(strings.Fields(text("title")), " ")
	if r := []rune(title); len(r) > forgeurl.MaxTitleLen {
		title = string(r[:forgeurl.MaxTitleLen])
	}
	if forgeurl.ValidateTitle(title) != nil {
		title = task + ": changes of run " + taskbundle.ShortID(run)
	}
	body = text("body")
	if len(body) > forgeurl.MaxBodyBytes {
		body = strings.ToValidUTF8(body[:forgeurl.MaxBodyBytes], "")
	}
	return title, body
}

// denyOrphans denies the approval of each waiting run whose task or Tenant object
// is gone. A live claim stays, and a later visit tries again.
func (s *Supervisor) denyOrphans(ctx context.Context, world *view) {
	rows, err := s.Store.WaitingTaskRuns(ctx, waitingMax)
	if err != nil {
		s.warn(ctx, "list the waiting agent task runs", uuid.Nil, err)
		return
	}
	for _, sess := range rows {
		snap, err := snapshot.Read(sess)
		if err == nil && world.holds(snap) {
			continue
		}
		page, err := s.Store.ListApprovals(ctx, store.ApprovalQuery{SessionID: sess.ID, State: agent.ApprovalPending, Limit: 1})
		if err != nil {
			s.warn(ctx, "read the approval of the run", sess.ID, err)
			continue
		}
		for _, a := range page.Items {
			if _, _, err := approval.Deny(ctx, s.Store, sess, a.ID, systemActor, "the task or the tenant of the run is gone"); err != nil {
				s.warn(ctx, "deny the approval of the run", sess.ID, err)
			}
		}
	}
}
