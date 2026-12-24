package supervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const updateUnknownText = "Varroa could not confirm the update in 10 minutes. Look at the pull request."

// update merges the target branch into the pull request of the run. It uses no sandbox.
// last is true for the final call. With no answer, a later tick repeats the call, and
// the operator makes the same commit again.
func (s *Supervisor) update(ctx context.Context, sess agent.Session, snap snapshot.Snapshot, last bool) {
	reply, err := s.sendUpdate(ctx, sess, snap)
	switch {
	case errors.Is(err, errUpdateCancelled):
		s.end(ctx, sess, agent.StateCancelled, "", "")
		return
	case errors.Is(err, errUpdateEnded), ctx.Err() != nil:
		// Another caller ended the run, or this replica lost the lease or stops.
		return
	case err == nil && reply.OK && reply.Result == forgeapi.MergePushed:
		rec := *snap.PullRequest
		rec.Head = reply.Head
		if err = s.Store.SetPullRequest(ctx, sess.ID, rec); err == nil {
			s.end(ctx, sess, agent.StateCompleted, "", "")
			return
		}
	case err == nil && reply.OK && reply.Result == forgeapi.MergeUpToDate:
		s.end(ctx, sess, agent.StateCompleted, "", "")
		return
	case err == nil && reply.OK && reply.Result == forgeapi.MergeConflict:
		var outcome store.TaskOutcome
		if outcome, err = s.Store.UpdateConflict(ctx, sess.ID, s.Now()); err == nil {
			s.Logger.Info("agent task update has a conflict", "run", sess.ID, "tenant", sess.Tenant, "outcome", outcome)
			return
		}
	case err == nil && reply.OK:
		err = fmt.Errorf("the result %q is not known", reply.Result)
	case err == nil:
		if code, text, final := followup.PushEnd(reply.Code); final {
			s.end(ctx, sess, agent.StateFailed, code, text)
			return
		}
		// No credential of the Tenant can push, and a person waits for the answer.
		if reply.Code == forgeapi.CodeForgeWriteDenied {
			s.end(ctx, sess, agent.StateFailed, agent.CodeForgeFailed, reply.Code+": "+reply.Error)
			return
		}
		var state agent.SessionState
		var code agent.ErrorCode
		if state, code, err = checkEnd(reply.Status); err == nil {
			message := ""
			if code != "" {
				message = reply.Code + ": " + reply.Error
			}
			s.end(ctx, sess, state, code, message)
			return
		}
	}
	s.warn(ctx, "update the pull request of the run", sess.ID, err)
	if last {
		s.end(ctx, sess, agent.StateFailed, agent.CodeForgeFailed, updateUnknownText)
	}
}

var (
	errUpdateCancelled = errors.New("the update is cancelled")
	errUpdateEnded     = errors.New("another caller ended the run")
)

// sendUpdate does the checks of a push and then sends the request.
func (s *Supervisor) sendUpdate(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) (forgeapi.PullUpdateReply, error) {
	var none forgeapi.PullUpdateReply
	settings, err := s.Settings(ctx)
	if err != nil {
		return none, fmt.Errorf("read the settings: %w", err)
	}
	// From now on, a cancel waits for the answer of the forge.
	began, err := s.Store.BeginPush(ctx, sess.ID)
	if err != nil {
		return none, fmt.Errorf("record the push: %w", err)
	}
	if !began {
		return none, errUpdateEnded
	}
	held, err := s.present(snap)
	if err != nil {
		return none, err
	}
	stop, err := s.cancelled(ctx, sess.ID)
	if err != nil {
		return none, err
	}
	if !held || settings.Paused || stop {
		return none, errUpdateCancelled
	}
	p := snap.PullRequest
	return s.Forge.PullUpdate(ctx, s.Cluster, forgeapi.PullUpdateRequest{
		Tenant: snap.Tenant, TenantUID: string(snap.TenantUID), Repo: p.Repository, Task: snap.Task.Name,
		RunID: sess.ID.String(), OpenedBy: p.OpenedBy, Number: p.Number, URL: p.URL, Base: p.Base,
		Start: p.StartHead, Target: p.TargetHead, StartedAt: sess.StartedAt,
	})
}
