package api

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	branchRefPrefix = "refs/heads/"
	// taskBranchPrefix starts each branch that Varroa pushes. An event of such a
	// branch must not start the task that made it.
	taskBranchPrefix = "varroa/"
	// taskCommand starts the first line of a comment that asks for a run.
	taskCommand = "/varroa"
	// agitRefPrefix starts the head ref of a Gitea or Forgejo pull request with no
	// head branch. A person with read access can open it in the base repository.
	agitRefPrefix = "refs/pull/"
)

// ForgeEvent is one forge delivery that can start a run.
type ForgeEvent struct {
	startreq.ForgeInputs
	// Task and Cause come from the command line of a comment.
	Task, Cause string
	// Review is set for a review that requests changes. Such an event starts no trigger.
	Review *startreq.Review
}

// forgeDelivery is the part of a delivery that GitHub, Gitea, and Forgejo share.
type forgeDelivery struct {
	Action  string `json:"action"`
	Number  int    `json:"number"`
	Ref     string `json:"ref"`
	Before  string `json:"before"`
	After   string `json:"after"`
	Deleted bool   `json:"deleted"`
	Comment struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"comment"`
	Issue struct {
		Number      int             `json:"number"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	IsPull bool `json:"is_pull"`
	// GitHub sends id, state, and body. Gitea and Forgejo send content.
	Review struct {
		ID      int64  `json:"id"`
		State   string `json:"state"`
		Body    string `json:"body"`
		Content string `json:"content"`
	} `json:"review"`
	PullRequest *struct {
		Number int       `json:"number"`
		Head   forgeSide `json:"head"`
		Base   forgeSide `json:"base"`
	} `json:"pull_request"`
	Repository ghRepository `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
	} `json:"sender"`
}

type forgeSide struct {
	Ref  string        `json:"ref"`
	SHA  string        `json:"sha"`
	Repo *ghRepository `json:"repo"`
}

// forgeEvent maps a delivery to one of the five forge events. It answers false
// for each other delivery. The forge can also send a form body, which does not
// decode here.
func forgeEvent(forge string, h http.Header, body []byte) (ForgeEvent, bool) {
	name := forgeEventName(forge, h)
	if !slices.Contains([]string{"pull_request", "issue_comment", "push", githubReview, giteaRejected}, name) {
		return ForgeEvent{}, false
	}
	var d forgeDelivery
	if json.Unmarshal(body, &d) != nil {
		return ForgeEvent{}, false
	}
	repo, err := forgeurl.NormalizeRepoURL(d.Repository.HTMLURL)
	if err != nil {
		return ForgeEvent{}, false
	}
	e := ForgeEvent{ForgeInputs: startreq.ForgeInputs{Forge: forge, Repository: repo.String(), Sender: d.Sender.Login}}
	switch name {
	case "pull_request":
		e.Event = map[string]string{
			"opened": startreq.EventPullRequestOpened, "reopened": startreq.EventPullRequestReopened,
			// GitHub sends synchronize, and Gitea and Forgejo send synchronized.
			"synchronize": startreq.EventPullRequestSynchronize, "synchronized": startreq.EventPullRequestSynchronize,
		}[d.Action]
		if e.Event == "" || d.PullRequest == nil || d.Number < 1 || d.PullRequest.Head.SHA == "" {
			return ForgeEvent{}, false
		}
		head, base := d.PullRequest.Head, d.PullRequest.Base
		e.Number, e.HeadSHA, e.HeadRef, e.BaseSHA, e.BaseRef = d.Number, head.SHA, head.Ref, base.SHA, base.Ref
		// A head with no repository is a deleted fork.
		e.Fork = head.Repo == nil || !strings.EqualFold(head.Repo.FullName, d.Repository.FullName) || strings.HasPrefix(head.Ref, agitRefPrefix)
	case "issue_comment":
		onPull := d.IsPull || (len(d.Issue.PullRequest) > 0 && string(d.Issue.PullRequest) != "null")
		if d.Action != "created" || !onPull || d.Issue.Number < 1 || d.Comment.User.Login == "" {
			return ForgeEvent{}, false
		}
		if e.Task, e.Cause, e.Prompt = command(d.Comment.Body); e.Task == "" {
			return ForgeEvent{}, false
		}
		// The permission check reads the author of the comment.
		e.Event, e.Number, e.Sender = startreq.EventIssueCommentCreated, d.Issue.Number, d.Comment.User.Login
	case githubReview, giteaRejected:
		asked := name == githubReview && d.Action == "submitted" && strings.EqualFold(d.Review.State, "changes_requested") ||
			name == giteaRejected && d.Action == "reviewed"
		if !asked || d.PullRequest == nil || d.PullRequest.Head.SHA == "" || d.Sender.Login == "" {
			return ForgeEvent{}, false
		}
		e.Number, e.HeadSHA = cmp.Or(d.PullRequest.Number, d.Number), d.PullRequest.Head.SHA
		if e.Number < 1 {
			return ForgeEvent{}, false
		}
		e.Review = &startreq.Review{ID: d.Review.ID, Reviewer: d.Sender.Login, Body: startreq.CutText(cmp.Or(d.Review.Body, d.Review.Content))}
	case "push":
		// A deleted ref has no commit to run on.
		if d.Ref == "" || d.Deleted || strings.Trim(d.After, "0") == "" {
			return ForgeEvent{}, false
		}
		e.Event, e.HeadSHA, e.HeadRef, e.BaseSHA = startreq.EventPush, d.After, d.Ref, d.Before
	}
	return e, true
}

// command reads a comment. The first line is /varroa <task>, or /varroa <task> update.
// The prompt is the text below it. Each other comment answers an empty task.
func command(comment string) (task, cause, prompt string) {
	line, rest, _ := strings.Cut(comment, "\n")
	fields := strings.Fields(line)
	if !strings.HasPrefix(line, taskCommand) || len(fields) < 2 || len(fields) > 3 || fields[0] != taskCommand {
		return "", "", ""
	}
	if len(fields) == 3 {
		if fields[2] != agent.CauseUpdate {
			return "", "", ""
		}
		cause = agent.CauseUpdate
	}
	return fields[1], cause, strings.TrimSpace(rest)
}

// forgeMatch is one task that an event starts, and the index of its trigger.
type forgeMatch struct {
	task    *v1alpha1.AgentTask
	trigger int
}

// matchForgeTasks returns the accepted, enabled tasks of tenant that e starts.
func matchForgeTasks(in taskaccept.Input, tenant string, e ForgeEvent) []forgeMatch {
	if e.Event == startreq.EventPush && strings.HasPrefix(e.HeadRef, branchRefPrefix+taskBranchPrefix) {
		return nil
	}
	ownBranch := e.Event != startreq.EventPush && strings.HasPrefix(e.HeadRef, taskBranchPrefix)
	verdicts := taskaccept.Decide(in)
	var out []forgeMatch
	for i := range in.Tasks {
		t := &in.Tasks[i]
		if t.Spec.TenantRef.Name != tenant || !verdicts[taskaccept.KeyOf(t)].Accepted || !taskaccept.Enabled(t) {
			continue
		}
		if e.Task != "" && t.Name != e.Task || ownBranch && t.Spec.Outputs.PullRequest != nil {
			continue
		}
		index := slices.IndexFunc(t.Spec.Triggers, func(tr v1alpha1.AgentTaskTrigger) bool {
			return tr.Type == v1alpha1.AgentTaskTriggerForge && slices.Contains(tr.Events, e.Event) &&
				forgeurl.SameRepo(tr.Repository, e.Repository)
		})
		if index >= 0 {
			out = append(out, forgeMatch{task: t, trigger: index})
		}
	}
	return out
}

// startForgeTasks publishes one start request for each task of the Tenant of the
// door that the delivery starts. It has no answer: each fault is logged, and the
// queue flow goes on. The log holds no part of the body.
func (s *Server) startForgeTasks(ctx context.Context, tm *v1alpha1.Tenant, forge, path, delivery string, h http.Header, body []byte) {
	if !s.deps.AgentTasks || (!strings.HasPrefix(path, "github-webhook/") && !strings.HasPrefix(path, "gitea-webhook/")) {
		return
	}
	e, ok := forgeEvent(forge, h, body)
	if !ok {
		return
	}
	if s.deps.AgentTaskSource == nil || !s.deps.AgentTaskSource.Synced() {
		s.deps.Logger.Error("forge trigger: the agent tasks cannot be read", "tenant", tm.Name, "event", e.Event)
		return
	}
	in := s.deps.AgentTaskSource.Snapshot()
	// The forge can end its request early. The one limit covers each start and each
	// check, so the door still answers inside the wait of the forge.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentTaskStartTimeout)
	defer cancel()
	e.Delivery = delivery
	if e.Review != nil {
		s.startReviewed(ctx, in, tm, e)
		return
	}
	s.startMatches(ctx, tm, e, in, matchForgeTasks(in, tm.Name, e))
	if e.Event == startreq.EventPush {
		s.checkConflicts(ctx, in, tm, e)
	}
}

const (
	githubReview  = "pull_request_review"
	giteaRejected = "pull_request_rejected"
)

// followUpTasks returns the accepted, enabled tasks of the Tenant object of the door that
// have the cause and whose workspace is repo.
func followUpTasks(in taskaccept.Input, tm *v1alpha1.Tenant, repo, cause string) []*v1alpha1.AgentTask {
	verdicts := taskaccept.Decide(in)
	var out []*v1alpha1.AgentTask
	for _, t := range taskaccept.Find(in, tm.Name, "", "") {
		if !verdicts[taskaccept.KeyOf(t)].Accepted || !taskaccept.Enabled(t) ||
			!followup.HasCause(t, cause) || !followup.SameRepository(t, repo) {
			continue
		}
		// The cache can still hold the older object of the same name.
		if present := taskaccept.TenantOf(in, t); present != nil && present.UID == tm.UID {
			out = append(out, t)
		}
	}
	return out
}

// startReviewed publishes one start request for each task with the cause
// changes_requested. The agent runner drops it when the pull request is not of the task.
func (s *Server) startReviewed(ctx context.Context, in taskaccept.Input, tm *v1alpha1.Tenant, e ForgeEvent) {
	for _, t := range followUpTasks(in, tm, e.Repository, agent.CauseChangesRequested) {
		if serr := s.startAgentTask(ctx, startreq.StartRequest{
			Namespace: t.Namespace, Name: t.Name, Tenant: tm.Name, TenantUID: tm.UID,
			TriggerType: startreq.TriggerFollowUp, PullRequest: e.Number, Cause: agent.CauseChangesRequested, Review: e.Review,
			TriggerKey: followup.Key(t.UID, e.Number, e.HeadSHA, agent.CauseChangesRequested, e.Delivery),
		}); serr != nil {
			s.deps.Logger.Error("forge review: the run is not requested", "task", t.Namespace+"/"+t.Name, "status", serr.Status)
		}
	}
}

// checkConflicts publishes one conflict check for each recorded pull request that has the
// pushed branch as its target.
func (s *Server) checkConflicts(ctx context.Context, in taskaccept.Input, tm *v1alpha1.Tenant, e ForgeEvent) {
	base, ok := strings.CutPrefix(e.HeadRef, branchRefPrefix)
	if !ok || s.deps.AgentTaskConflict == nil || s.deps.Assistant == nil {
		return
	}
	for _, t := range followUpTasks(in, tm, e.Repository, agent.CauseConflict) {
		log := s.deps.Logger.With("task", t.Namespace+"/"+t.Name)
		records, err := s.deps.Assistant.Store.PullRequestsOfBase(ctx, taskaccept.Principal(t), string(t.UID), string(tm.UID), base)
		if err != nil {
			log.Error("forge push: read the pull requests of the task", "error", err)
			continue
		}
		for _, rec := range records {
			if err := s.deps.AgentTaskConflict(ctx, startreq.ConflictCheck{
				Namespace: t.Namespace, Name: t.Name, Tenant: tm.Name, TenantUID: tm.UID, TaskUID: t.UID,
				PullRequest: rec.Number, Target: e.HeadSHA,
			}); err != nil {
				log.Error("forge push: request the conflict check", "pullRequest", rec.Number, "error", err)
			}
		}
	}
}

// startMatches publishes one start request for each match.
func (s *Server) startMatches(ctx context.Context, tm *v1alpha1.Tenant, e ForgeEvent, in taskaccept.Input, matches []forgeMatch) {
	if len(matches) == 0 {
		return
	}
	// The door read tm from the API server, and the cache can still hold the older
	// object of the same name.
	if present := taskaccept.TenantOf(in, matches[0].task); present == nil || present.UID != tm.UID {
		s.deps.Logger.Error("forge trigger: the cache holds another Tenant object", "tenant", tm.Name, "event", e.Event)
		return
	}
	inputs, err := e.Map()
	if err != nil {
		s.deps.Logger.Error("forge trigger: encode the inputs", "tenant", tm.Name, "event", e.Event)
		return
	}
	for _, m := range matches {
		if serr := s.startAgentTask(ctx, startreq.StartRequest{
			Namespace: m.task.Namespace, Name: m.task.Name, Tenant: tm.Name, TenantUID: tm.UID,
			TriggerType: v1alpha1.AgentTaskTriggerForge, TriggerIndex: m.trigger,
			TriggerKey: startreq.ForgeKey(m.task.UID, e.Delivery), Inputs: inputs, Cause: e.Cause,
		}); serr != nil {
			s.deps.Logger.Error("forge trigger: the run is not requested", "task", m.task.Namespace+"/"+m.task.Name, "event", e.Event, "status", serr.Status)
		}
	}
}
