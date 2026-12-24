package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// maxDoorRunsPerEvent caps the runs that one re-run event starts. A pull
// request or a check suite that names more branch jobs starts the first
// this many.
const maxDoorRunsPerEvent = 8

// rerunWorkTimeout bounds the work of one accepted re-run event. The work
// runs after the door answers 202, so it has its own clock.
const rerunWorkTimeout = 60 * time.Second

// commentRefused is the activity event of a comment that matched the pattern
// of the tenant and started no run.
const commentRefused = "pipeline.comment_refused"

// commentRefusedWindow is the time in which one BFF replica publishes at most
// one commentRefused event for a tenant and a reason. Each person who can
// comment on a pull request can cause a refusal, so the bound keeps the audit
// history of the tenant.
const commentRefusedWindow = 10 * time.Minute

// commentRefusals holds the time of the last commentRefused event of each
// tenant and reason. The reasons are a fixed set, so the map stays small.
type commentRefusals struct {
	mu   sync.Mutex
	last map[[2]string]time.Time
}

// allow reports whether the event of tenant and reason may be published now.
func (c *commentRefusals) allow(tenant, reason string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := [2]string{tenant, reason}
	if at, ok := c.last[key]; ok && now.Sub(at) < commentRefusedWindow {
		return false
	}
	if c.last == nil {
		c.last = map[[2]string]time.Time{}
	}
	c.last[key] = now
	return true
}

// ghIssueComment is the subset of an issue_comment delivery that a re-run
// reads. GitHub, Gitea, and Forgejo share it. Only GitHub sends
// author_association.
type ghIssueComment struct {
	Action  string `json:"action"`
	Comment struct {
		Body              string `json:"body"`
		AuthorAssociation string `json:"author_association"`
		User              struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"comment"`
	Issue struct {
		Number      int `json:"number"`
		PullRequest *struct {
			HTMLURL string `json:"html_url"`
		} `json:"pull_request"`
	} `json:"issue"`
	Repository ghRepository `json:"repository"`
}

// ghRepository names the repository of a delivery.
type ghRepository struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	HTMLURL       string `json:"html_url"`
}

// ghCheckRun is the subset of a GitHub check_run delivery that a re-run reads.
type ghCheckRun struct {
	Action   string `json:"action"`
	CheckRun struct {
		ExternalID string `json:"external_id"`
		HeadSHA    string `json:"head_sha"`
	} `json:"check_run"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// ghCheckSuite is the subset of a GitHub check_suite delivery that a re-run
// reads.
type ghCheckSuite struct {
	Action     string `json:"action"`
	CheckSuite struct {
		HeadSHA      string `json:"head_sha"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_suite"`
	Repository ghRepository `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// forgeEventName reads the event name of a delivery of forge. Gitea and
// Forgejo also send X-GitHub-Event, so the name comes from their own header.
func forgeEventName(forge string, h http.Header) string {
	switch forge {
	case "github":
		return h.Get("X-GitHub-Event")
	case "gitea":
		if name := h.Get("X-Gitea-Event"); name != "" {
			return name
		}
		return h.Get("X-Forgejo-Event")
	}
	return ""
}

// rerunEvent names the event of a delivery that the door consumes itself. The
// door never buffers or replays such an event to Jenkins. Gitea and Forgejo
// have no check that a person can run again, so only a comment counts there.
func rerunEvent(forge, path string, h http.Header) (string, bool) {
	event := forgeEventName(forge, h)
	switch {
	case forge == "github" && strings.HasPrefix(path, "github-webhook/"):
		return event, event == "issue_comment" || event == "check_run" || event == "check_suite"
	case forge == "gitea" && strings.HasPrefix(path, "gitea-webhook/"):
		return event, event == "issue_comment"
	}
	return "", false
}

// tenantTriggers reads the re-run settings of a pipelines spec. A spec with
// no triggers block has no comment pattern and keeps check re-runs on. An
// invalid pattern answers nil, so no comment starts a run.
func tenantTriggers(p *v1alpha1.TenantPipelinesSpec) (*regexp.Regexp, bool) {
	if p == nil || p.Triggers == nil {
		return nil, true
	}
	checksRerun := true
	if p.Triggers.ChecksRerun != nil {
		checksRerun = *p.Triggers.ChecksRerun
	}
	if p.Triggers.CommentPattern == "" {
		return nil, checksRerun
	}
	pattern, err := regexp.Compile(p.Triggers.CommentPattern)
	if err != nil {
		slog.Warn("tenant comment trigger pattern does not compile; comment triggers are off", "error", err)
		return nil, checksRerun
	}
	return pattern, checksRerun
}

// doorTenantRef names the cell that holds a placed tenant. It reads the
// placement the way placedTenant does. An empty placement cluster means the
// local cluster. The bool is false when the tenant holds no cell.
func doorTenantRef(tm *v1alpha1.Tenant, local string) (TenantRef, bool) {
	if tm == nil || tm.Status.Placement == nil || tm.Status.Placement.Cell == "" {
		return TenantRef{}, false
	}
	cluster := tm.Status.Placement.Cluster
	if cluster == "" {
		cluster = local
	}
	return TenantRef{
		Cluster:    cluster,
		Namespace:  tm.Status.Placement.CellNamespace,
		Controller: tm.Status.Placement.Cell,
		Tenant:     tm.Name,
		TenantName: tm.Name,
		Folder:     tm.Name,
	}, true
}

// jobPathFromExternalID reads the job path out of a GitHub check run's
// external id. The id has the form "<job fullName>#<build number>". The
// job must sit under the tenant folder, and the build number must be
// decimal digits.
func jobPathFromExternalID(externalID, tenant string) (string, bool) {
	i := strings.LastIndex(externalID, "#")
	if i < 0 {
		return "", false
	}
	job, number := externalID[:i], externalID[i+1:]
	if !strings.HasPrefix(job, tenant+"/") || len(job) <= len(tenant)+1 {
		return "", false
	}
	if number == "" {
		return "", false
	}
	if _, err := strconv.ParseUint(number, 10, 64); err != nil {
		return "", false
	}
	return job, true
}

// commitSHA matches the full commit SHA that a check event names.
var commitSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// eventRevision reads the head commit of a check event. An empty value
// pins nothing. The bool is false for a value that is not a full commit
// SHA, and the caller then starts no run.
func eventRevision(headSHA string) (string, bool) {
	if headSHA == "" {
		return "", true
	}
	if !commitSHA.MatchString(headSHA) {
		return "", false
	}
	return strings.ToLower(headSHA), true
}

// triggerDoorRun publishes one TRIGGER_BUILD for jobPath to the job's home
// member, and wakes that member. The run carries the forge actor and the
// cause text. It uses the same intent key shape as a manual run. A
// non-empty revision pins the build to that commit. It must come from an
// event that passed the signature check of the door.
func (s *Server) triggerDoorRun(ctx context.Context, ref TenantRef, jobPath, revision, actor, cause string) error {
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("mint run id: %w", err)
	}
	runID := id.String()
	cmd := &mitev1.ImperativeCommand{
		CommandId: "trigger-build-" + runID,
		Type:      mitev1.CommandTypeTriggerBuild,
		TriggerBuild: &mitev1.TriggerBuildPayload{
			RunId:     runID,
			IntentKey: "manual:" + runID,
			JobPath:   jobPath,
			Actor:     actor,
			Cause:     cause,
			Revision:  revision,
		},
	}
	target, serr := s.homeRef(ctx, ref, jobPath)
	if serr != nil {
		return fmt.Errorf("resolve the job home: %s", serr.Message)
	}
	return s.publishStartCommand(ctx, target, cmd)
}

// acceptRerunEvent starts the work of one re-run event in the background.
// The caller answers 202 at once. The work reads the tenant as it stood
// when the door accepted the event.
func (s *Server) acceptRerunEvent(tm *v1alpha1.Tenant, tenant, forge, event, deliveryID string, body []byte) {
	snapshot := tm.DeepCopy()
	work := func() {
		ctx, cancel := context.WithTimeout(context.Background(), rerunWorkTimeout)
		defer cancel()
		s.handleRerunEvent(ctx, snapshot, tenant, forge, event, deliveryID, body)
	}
	if s.rerunSpawn != nil {
		s.rerunSpawn(work)
		return
	}
	go work()
}

// handleRerunEvent applies the trigger rules to one re-run event. Every
// refusal is logged at Info with the tenant, the event, and the delivery id.
// The payload is never logged.
func (s *Server) handleRerunEvent(ctx context.Context, tm *v1alpha1.Tenant, tenant, forge, event, deliveryID string, body []byte) {
	pattern, checksRerun := tenantTriggers(tm.Spec.Pipelines)
	local := ""
	if s.deps.Brood != nil {
		local = s.deps.Brood.LocalCluster()
	}
	ref, ok := doorTenantRef(tm, local)
	if !ok {
		s.refuseRerun(tenant, event, deliveryID, "the tenant holds no cell")
		return
	}
	switch event {
	case "issue_comment":
		s.rerunIssueComment(ctx, ref, tenant, forge, pattern, deliveryID, body)
	case "check_run":
		if !checksRerun {
			s.refuseRerun(tenant, event, deliveryID, "check re-runs are off")
			return
		}
		s.rerunCheckRun(ctx, ref, tenant, deliveryID, body)
	case "check_suite":
		if !checksRerun {
			s.refuseRerun(tenant, event, deliveryID, "check re-runs are off")
			return
		}
		s.rerunCheckSuite(ctx, ref, tenant, s.doorRunFence(tm, tenant), deliveryID, body)
	}
}

// doorRunFence answers the earliest creation time of a run that a re-run event
// may use to find a job (activity.TenantFence). An older run can belong to a
// deleted Tenant of the same name. A Tenant of a member cluster carries no
// creation time here, so the member clock answers for it. The zero time means
// that no creation time is known, and no fence applies then.
func (s *Server) doorRunFence(tm *v1alpha1.Tenant, tenant string) time.Time {
	created := tm.CreationTimestamp.Time
	if created.IsZero() {
		known, ok := s.deps.Authorizer.tenantCreatedAt(tenant)
		if !ok {
			return time.Time{}
		}
		created = known
	}
	return activity.TenantFence(created)
}

// rerunIssueComment starts the pull-request job of a writer's new comment
// that matches the tenant's pattern. The association test is a pre-filter for
// GitHub, because Gitea and Forgejo send no association. The forge permission
// read decides, and any failure refuses. The refusal of a comment that matches
// the pattern also becomes an activity event of the tenant.
func (s *Server) rerunIssueComment(ctx context.Context, ref TenantRef, tenant, forge string, pattern *regexp.Regexp, deliveryID string, body []byte) {
	const event = "issue_comment"
	var p ghIssueComment
	if err := json.Unmarshal(body, &p); err != nil {
		s.refuseRerun(tenant, event, deliveryID, "payload does not decode")
		return
	}
	if p.Action != "created" || p.Issue.PullRequest == nil {
		return
	}
	if pattern == nil || !pattern.MatchString(strings.TrimSpace(p.Comment.Body)) {
		return
	}
	login := p.Comment.User.Login
	actor := forge + ":" + login
	refuse := func(reason string) {
		s.refuseRerun(tenant, event, deliveryID, reason)
		if !s.commentRefusals.allow(tenant, reason, time.Now()) {
			return
		}
		s.notifyActivity(tenantTag(ref, ref.Folder).Apply(activity.Event{
			Type: commentRefused, Source: "api", Severity: "warning", Actor: actor, Cluster: ref.Cluster,
			Message: fmt.Sprintf("tenant %s: the comment of %s on %s#%d started no run: %s", tenant, login, p.Repository.FullName, p.Issue.Number, reason),
		}))
	}
	if forge == "github" {
		switch p.Comment.AuthorAssociation {
		case "OWNER", "MEMBER", "COLLABORATOR":
		default:
			refuse("the commenter is not an owner, member, or collaborator")
			return
		}
	}
	if s.deps.ForgePermission == nil || s.deps.RecordStore == nil {
		refuse("the forge permission check is not configured")
		return
	}
	reply, err := s.deps.ForgePermission.Permission(ctx, ref.Cluster, forgeapi.PermissionRequest{
		Tenant: tenant,
		Repo:   p.Repository.HTMLURL,
		Login:  login,
	})
	if err != nil {
		refuse("the permission read failed")
		return
	}
	if !reply.OK {
		refuse("the permission read refused: " + reply.Code)
		return
	}
	if !reply.CanWrite() {
		refuse("the commenter's permission is " + reply.Permission)
		return
	}
	jobs, err := s.deps.RecordStore.ChangeRequestJobs(ctx, ref.Cluster, tenant, p.Issue.PullRequest.HTMLURL)
	if err != nil {
		refuse("the job lookup failed")
		return
	}
	if len(jobs) == 0 {
		refuse("no job of the tenant builds the pull request")
		return
	}
	cause := fmt.Sprintf("Started by a pull request comment of %s on %s#%d", login, p.Repository.FullName, p.Issue.Number)
	s.startDoorRuns(ctx, ref, tenant, event, deliveryID, jobs, "", actor, cause)
}

// rerunCheckRun starts the job of a check re-run request. The job comes from
// the check's external id, and the id must name a job under the tenant folder.
// The run builds the commit of the check.
func (s *Server) rerunCheckRun(ctx context.Context, ref TenantRef, tenant, deliveryID string, body []byte) {
	const event = "check_run"
	var p ghCheckRun
	if err := json.Unmarshal(body, &p); err != nil {
		s.refuseRerun(tenant, event, deliveryID, "payload does not decode")
		return
	}
	if p.Action != "rerequested" {
		return
	}
	jobPath, ok := jobPathFromExternalID(p.CheckRun.ExternalID, tenant)
	if !ok {
		s.refuseRerun(tenant, event, deliveryID, "the external id names no job of this tenant")
		return
	}
	revision, ok := eventRevision(p.CheckRun.HeadSHA)
	if !ok {
		s.refuseRerun(tenant, event, deliveryID, "the head commit is not a full commit SHA")
		return
	}
	login := p.Sender.Login
	cause := "Started by a GitHub check re-run request of " + login
	s.startDoorRuns(ctx, ref, tenant, event, deliveryID, []string{jobPath}, revision, "github:"+login, cause)
}

// rerunCheckSuite starts the change-request jobs of the suite's pull requests
// and the jobs that hold the suite's head commit, or that built it in a run
// created at or after runFence. GitHub names no pull request in the suite of a
// fork, so only the commit finds that job. Each run builds the head commit.
func (s *Server) rerunCheckSuite(ctx context.Context, ref TenantRef, tenant string, runFence time.Time, deliveryID string, body []byte) {
	const event = "check_suite"
	var p ghCheckSuite
	if err := json.Unmarshal(body, &p); err != nil {
		s.refuseRerun(tenant, event, deliveryID, "payload does not decode")
		return
	}
	if p.Action != "rerequested" {
		return
	}
	if s.deps.RecordStore == nil {
		s.refuseRerun(tenant, event, deliveryID, "the job lookup is not configured")
		return
	}
	revision, ok := eventRevision(p.CheckSuite.HeadSHA)
	if !ok {
		s.refuseRerun(tenant, event, deliveryID, "the head commit is not a full commit SHA")
		return
	}
	var jobs []string
	seen := map[string]bool{}
	add := func(list []string) {
		for _, j := range list {
			if !seen[j] {
				seen[j] = true
				jobs = append(jobs, j)
			}
		}
	}
	for _, pr := range p.CheckSuite.PullRequests {
		url := p.Repository.HTMLURL + "/pull/" + strconv.Itoa(pr.Number)
		found, err := s.deps.RecordStore.ChangeRequestJobs(ctx, ref.Cluster, tenant, url)
		if err != nil {
			s.refuseRerun(tenant, event, deliveryID, "the job lookup failed")
			return
		}
		add(found)
	}
	if revision != "" {
		found, err := s.deps.RecordStore.RevisionJobs(ctx, ref.Cluster, tenant, revision, runFence)
		if err != nil {
			// The pull-request jobs above still run. Only the commit lookup is lost.
			s.refuseRerun(tenant, event, deliveryID, "the job lookup by commit failed")
		} else {
			add(found)
		}
	}
	login := p.Sender.Login
	cause := "Started by a GitHub check suite re-run request of " + login
	s.startDoorRuns(ctx, ref, tenant, event, deliveryID, jobs, revision, "github:"+login, cause)
}

// startDoorRuns triggers each job, up to maxDoorRunsPerEvent. A non-empty
// revision pins each run to that commit. A job that
// fails to trigger is logged and skipped, so the others still run.
func (s *Server) startDoorRuns(ctx context.Context, ref TenantRef, tenant, event, deliveryID string, jobs []string, revision, actor, cause string) {
	if len(jobs) == 0 {
		s.refuseRerun(tenant, event, deliveryID, "no job matches the event")
		return
	}
	if len(jobs) > maxDoorRunsPerEvent {
		s.deps.Logger.Info("tenant re-run capped",
			"tenant", tenant, "event", event, "delivery_id", deliveryID,
			"jobs", len(jobs), "limit", maxDoorRunsPerEvent)
		jobs = jobs[:maxDoorRunsPerEvent]
	}
	for _, job := range jobs {
		if err := s.triggerDoorRun(ctx, ref, job, revision, actor, cause); err != nil {
			s.deps.Logger.Warn("tenant re-run trigger failed",
				"tenant", tenant, "event", event, "delivery_id", deliveryID,
				"job_path", job, "error", err)
		}
	}
}

// refuseRerun logs one refused trigger at Info. The reason names the rule
// that refused, and never the payload.
func (s *Server) refuseRerun(tenant, event, deliveryID, reason string) {
	s.deps.Logger.Info("tenant re-run refused",
		"tenant", tenant, "event", event, "delivery_id", deliveryID, "reason", reason)
}
