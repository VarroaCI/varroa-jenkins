package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
)

// Limits of the Tenant agent tools. A read returns at most one page of
// tenantAgentReadMaxLength bytes.
const (
	tenantAgentNoteMaxBytes      = 16384
	tenantAgentIssueTitleMax     = 256
	tenantAgentIssueBodyMax      = 65536
	tenantAgentWebhookMaxBytes   = 16 * 1024
	tenantAgentReadMaxLength     = 32768
	tenantAgentReadDefaultLength = 32768
)

// TenantAgentSource is the cached view of the TenantAgent, Tenant, and CatalogSource
// objects. The cache in internal/tenantagent/cache implements it.
type TenantAgentSource interface {
	List() []v1alpha1.TenantAgent
	ByUID(uid string) (*v1alpha1.TenantAgent, bool)
	AcceptInput() accept.Input
	CatalogSource(ns, name string) (*v1alpha1.CatalogSource, bool)
	Synced() bool
}

// ForgeRelay sends a forge request to the operator of a cluster. The
// forgerelay package implements it over the bus.
type ForgeRelay interface {
	Check(ctx context.Context, cluster string, req forgeapi.CheckRequest) (forgeapi.CheckReply, error)
	Read(ctx context.Context, cluster string, req forgeapi.ReadRequest) (forgeapi.ReadReply, error)
	PullRequest(ctx context.Context, cluster string, req forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, error)
	Issue(ctx context.Context, cluster string, req forgeapi.IssueRequest) (forgeapi.IssueReply, error)
	Review(ctx context.Context, cluster string, req forgeapi.ReviewRequest) (forgeapi.ReviewReply, error)
}

// ForgePermissionChecker reads the repository permission of one forge user
// through the operator of a cluster.
type ForgePermissionChecker interface {
	Permission(ctx context.Context, cluster string, req forgeapi.PermissionRequest) (forgeapi.PermissionReply, error)
}

// WebhookEnqueuer asks the recorder to queue one signed tenant webhook.
type WebhookEnqueuer interface {
	Enqueue(ctx context.Context, req recordstore.TenantAgentWebhookRequest) (recordstore.TenantAgentWebhookResponse, error)
}

// busWebhookEnqueuer is the WebhookEnqueuer over the core NATS request-reply
// subject bus.WebhookEnqueueSubject.
type busWebhookEnqueuer struct {
	conn *bus.Conn
}

// NewBusWebhookEnqueuer answers a WebhookEnqueuer over conn.
func NewBusWebhookEnqueuer(conn *bus.Conn) WebhookEnqueuer {
	return &busWebhookEnqueuer{conn: conn}
}

// Enqueue sends one request and decodes the reply.
func (b *busWebhookEnqueuer) Enqueue(ctx context.Context, req recordstore.TenantAgentWebhookRequest) (recordstore.TenantAgentWebhookResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return recordstore.TenantAgentWebhookResponse{}, fmt.Errorf("encode webhook request: %w", err)
	}
	msg, err := b.conn.RequestWithContext(ctx, bus.WebhookEnqueueSubject, data, runNotePostWait)
	if err != nil {
		return recordstore.TenantAgentWebhookResponse{}, fmt.Errorf("request webhook enqueue: %w", err)
	}
	var resp recordstore.TenantAgentWebhookResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return recordstore.TenantAgentWebhookResponse{}, fmt.Errorf("decode webhook reply: %w", err)
	}
	return resp, nil
}

// tenantAgentSessionID returns the session of the call, from the assistant loop
// or from a Tenant agent token. It returns uuid.Nil when neither is set.
func tenantAgentSessionID(ctx context.Context) uuid.UUID {
	if sc, ok := agent.SessionContextFrom(ctx); ok && sc.SessionID != uuid.Nil {
		return sc.SessionID
	}
	if sid, ok := auth.AgentSessionFrom(ctx); ok {
		if id, err := uuid.Parse(sid); err == nil {
			return id
		}
	}
	return uuid.Nil
}

// tenantAgentSession reads the session row of the call. It answers false when
// the call has no session or the assistant is off. The error is set when the
// call names a session that the store cannot return. A reader that pins its
// input to the session snapshot must refuse the call on that error.
func (s *Server) tenantAgentSession(ctx context.Context) (agent.Session, bool, error) {
	id := tenantAgentSessionID(ctx)
	if id == uuid.Nil || s.deps.Assistant == nil || s.deps.Assistant.Store == nil {
		return agent.Session{}, false, nil
	}
	sess, err := s.deps.Assistant.Store.GetSession(ctx, id)
	if err != nil {
		return agent.Session{}, false, err
	}
	return sess, true, nil
}

// errSessionUnavailable is the answer of a Tenant agent tool whose call names
// a session that the store cannot return.
var errSessionUnavailable = &ServiceError{Status: http.StatusServiceUnavailable, Message: "session snapshot is unavailable"}

// callerAgent returns the TenantAgent whose principal is the caller. It answers
// false when the caller is not a Tenant agent.
func callerAgent(claims *auth.Claims, in accept.Input) (*v1alpha1.TenantAgent, bool) {
	if claims == nil || !accept.IsPrincipal(claims.Subject) {
		return nil, false
	}
	for i := range in.TenantAgents {
		if accept.Principal(&in.TenantAgents[i]) == claims.Subject {
			return &in.TenantAgents[i], true
		}
	}
	return nil, false
}

// tenantAgentFor returns the accepted, enabled TenantAgent of tenant.
func (s *Server) tenantAgentFor(tenant string) (*v1alpha1.TenantAgent, bool) {
	if s.deps.TenantAgents == nil {
		return nil, false
	}
	return accept.AcceptedFor(s.deps.TenantAgents.AcceptInput(), tenant)
}

// tenantAgentsReady answers the 503 for a call made before the cache synced, or
// on a BFF with no Tenant agent wiring.
func (s *Server) tenantAgentsReady() *ServiceError {
	if s.deps.TenantAgents == nil || !s.deps.TenantAgents.Synced() {
		return &ServiceError{Status: http.StatusServiceUnavailable, Message: "tenant agents are not ready"}
	}
	return nil
}

// ReadRepoFileArgs names one read of a repository file or directory.
type ReadRepoFileArgs struct {
	Tenant string
	Path   string
	Repo   string
	Offset int64
	Length int64
}

// ReadRepoFile serves the read_repo_file tool. Inside a session the repository
// is the session's own repo, and a session reads no other one. A session with no repo of its own answers 404.
// Outside a session the repository is the Tenant agent's instructions source,
// and only that source needs the Tenant agent cache.
func (s *Server) ReadRepoFile(ctx context.Context, claims *auth.Claims, a ReadRepoFileArgs) (any, *ServiceError) {
	if s.deps.ForgeRelay == nil {
		return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "forge relay not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, a.Tenant)
	if fault := resolveFault(serr); fault != nil {
		return nil, fault
	}
	if serr != nil || len(refs) == 0 || !s.canReadPipeline(claims, refs[0], "") {
		return nil, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}
	sess, inSession, err := s.tenantAgentSession(ctx)
	if err != nil {
		// A session read never falls through to the live CatalogSource.
		return nil, errSessionUnavailable
	}
	revision := ""
	repo := a.Repo
	cluster := s.tenantAgentCluster()
	sessRepo, sessRevision := "", ""
	switch {
	case inSession && sess.Kind == agent.KindAgentTask:
		// The row of a task run holds a snapshot. The task gate of the MCP
		// server puts the workspace of the run in the context of the call.
		sc, _ := agent.SessionContextFrom(ctx)
		sessRepo, sessRevision = sc.String("repo"), sc.String("revision")
		if sessRepo != "" && sessRevision == "" {
			// An empty revision reads the default branch, which can move.
			return nil, &ServiceError{Status: http.StatusConflict, Message: "the base commit of the run is not recorded yet; call again"}
		}
	case inSession:
		sessRepo, _ = sess.Context["repo"].(string)
		sessRevision, _ = sess.Context["revision"].(string)
	}
	switch {
	case inSession && repo == "" && sessRepo != "":
		// A session reads the repository and revision it pinned at creation.
		// The live CatalogSource is never consulted for it.
		repo = sessRepo
		revision = sessRevision
		cluster = placementClusterOf(refs, cluster)
	case inSession && repo != "":
		if canonicalRepo(repo) != canonicalRepo(sessRepo) {
			return nil, &ServiceError{Status: http.StatusBadRequest, Message: "repo outside the session"}
		}
		revision = sessRevision
		cluster = placementClusterOf(refs, cluster)
	case inSession:
		return nil, &ServiceError{Status: http.StatusNotFound, Message: "no tracked repo for tenant " + a.Tenant}
	case repo != "":
		if !s.canWritePipeline(claims, refs[0], "") {
			return nil, &ServiceError{Status: http.StatusForbidden, Message: "repo needs the tenant write check outside a session"}
		}
		cluster = placementClusterOf(refs, cluster)
	default:
		if serr := s.tenantAgentsReady(); serr != nil {
			return nil, serr
		}
		ta, ok := s.tenantAgentFor(a.Tenant)
		if !ok || ta.Spec.Instructions == nil {
			return nil, &ServiceError{Status: http.StatusNotFound, Message: "no tracked repo for tenant " + a.Tenant}
		}
		src, ok := s.deps.TenantAgents.CatalogSource(ta.Namespace, ta.Spec.Instructions.Source)
		if !ok {
			return nil, &ServiceError{Status: http.StatusNotFound, Message: "no tracked repo for tenant " + a.Tenant}
		}
		repo = src.Spec.RepoURL
		revision = src.Status.ObservedRevision
	}
	reply, err := s.deps.ForgeRelay.Read(ctx, cluster, forgeapi.ReadRequest{
		Tenant: a.Tenant, Repo: repo, Path: a.Path, Revision: revision, Limit: forgeapi.MaxRead,
	})
	if err != nil {
		return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "forge relay: " + err.Error()}
	}
	if !reply.OK {
		return nil, &ServiceError{Status: http.StatusBadGateway, Message: reply.Code + ": " + reply.Error}
	}
	if reply.ReadDir != nil {
		return map[string]any{"revision": reply.Revision, "path": reply.Path, "entries": reply.Entries}, nil
	}
	if reply.ReadFile == nil {
		return nil, &ServiceError{Status: http.StatusBadGateway, Message: "forge returned no content"}
	}
	length := a.Length
	if length <= 0 || length > tenantAgentReadMaxLength {
		length = tenantAgentReadDefaultLength
	}
	offset := a.Offset
	if offset < 0 {
		offset = 0
	}
	content, sliced := sliceAtRune(reply.Content, offset, length)
	truncated := reply.Truncated || sliced
	return map[string]any{
		"revision":  reply.Revision,
		"path":      reply.Path,
		"size":      reply.Size,
		"offset":    offset,
		"length":    len(content),
		"truncated": truncated,
		"content":   content,
		"encoding":  reply.Encoding,
	}, nil
}

// placementClusterOf returns the cluster of the first tenant ref when it names
// one, and fallback otherwise. An explicit repository reads with the credentials
// of the cluster that hosts the tenant.
func placementClusterOf(refs []TenantRef, fallback string) string {
	if len(refs) > 0 && refs[0].Cluster != "" {
		return refs[0].Cluster
	}
	return fallback
}

// tenantAgentCluster is the cluster that answers forge requests: the core.
func (s *Server) tenantAgentCluster() string { return s.deps.CoreCluster }

// sliceAtRune returns the bytes from offset with at most length bytes. Both
// ends move to a rune boundary, so the result is valid UTF-8. The second
// result reports whether text was cut.
func sliceAtRune(text string, offset, length int64) (string, bool) {
	n := int64(len(text))
	if offset >= n {
		return "", n > 0
	}
	start := int(offset)
	for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
		start--
	}
	end := int(min(int64(start)+length, n))
	for end < len(text) && end > start && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[start:end], int64(start) > 0 || int64(end) < n
}

// PostNoteArgs names the target of one Tenant agent note.
type PostNoteArgs struct {
	Run    string
	Tenant string
	Job    string
	Body   string
}

// PostNote serves the post_note tool. A run note takes the tenant write check
// for the run's job. A job note takes the tenant read check. An agent caller
// needs the notes output on its own TenantAgent and gets one note per session,
// which the recorder enforces. A run of an agent task needs the notes output in
// its snapshot instead, and no TenantAgent is read for it. The tag names the resolved tenant and the job
// path of the run or of the job, for the tool's audit event.
func (s *Server) PostNote(ctx context.Context, claims *auth.Claims, a PostNoteArgs) (recordstore.RunNotePostResponse, TenantTag, *ServiceError) {
	isTask := agentTaskCaller(ctx)
	if !isTask {
		if serr := s.tenantAgentsReady(); serr != nil {
			return recordstore.RunNotePostResponse{}, TenantTag{}, serr
		}
	}
	if s.deps.RunNotePoster == nil {
		return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	if len(a.Body) == 0 || len(a.Body) > tenantAgentNoteMaxBytes {
		return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: "body must be 1 to 16384 bytes"}
	}
	// taskTenant is the Tenant of a task caller, and empty for each other caller.
	sessionID, sessionCluster, taskTenant := "", "", ""
	if isTask {
		call, serr := s.taskOutput(ctx, a.Tenant, func(o v1alpha1.AgentTaskOutputs) bool { return o.Notes })
		if serr != nil {
			return recordstore.RunNotePostResponse{}, TenantTag{}, serr
		}
		// The session cluster is the core. The placement of the Tenant names the
		// cluster of the job.
		sessionID, taskTenant = call.sess.ID.String(), call.snap.Tenant
	} else {
		sess, inSession, err := s.tenantAgentSession(ctx)
		if err != nil {
			// The recorder keys one note per session; a lost session id
			// would let one session post more.
			return recordstore.RunNotePostResponse{}, TenantTag{}, errSessionUnavailable
		}
		if inSession {
			sessionID, sessionCluster = sess.ID.String(), sess.Cluster
		}
		in := s.deps.TenantAgents.AcceptInput()
		if self, isAgent := callerAgent(claims, in); isAgent {
			if !self.Spec.Outputs.Notes {
				return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "notes are off for this tenant agent"}
			}
			if a.Tenant != "" && a.Tenant != self.Spec.TenantRef.Name {
				return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "a tenant agent writes notes for its own tenant only"}
			}
		}
	}

	post := recordstore.RunNotePostRequest{Principal: claims.Subject, SessionID: sessionID, Body: a.Body, Actor: ActorFrom(claims)}
	var tag TenantTag
	if a.Run != "" {
		run, serr := s.GetRun(ctx, claims, a.Run)
		if serr != nil {
			return recordstore.RunNotePostResponse{}, TenantTag{}, serr
		}
		if isTask && run.Tenant != taskTenant {
			return recordstore.RunNotePostResponse{}, TenantTag{}, errTaskTenant
		}
		refs, serr := s.resolveTenantTenants(ctx, claims, run.Tenant)
		if fault := resolveFault(serr); fault != nil {
			return recordstore.RunNotePostResponse{}, TenantTag{}, fault
		}
		if serr != nil || len(refs) == 0 || !s.canWritePipeline(claims, refs[0], run.JobPath) {
			return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "the tenant write check refused the note"}
		}
		post.RunID = run.RunID
		tag = storedTenantTag(run.Tenant, run.JobPath)
	} else {
		if a.Tenant == "" || a.Job == "" {
			return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: "a note names a run, or a tenant and a job"}
		}
		refs, serr := s.resolveTenantTenants(ctx, claims, a.Tenant)
		if fault := resolveFault(serr); fault != nil {
			return recordstore.RunNotePostResponse{}, TenantTag{}, fault
		}
		if serr != nil || len(refs) == 0 {
			return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
		}
		ref, jobPath, ok := s.tenantForJob(claims, refs, a.Tenant, a.Job)
		if !ok {
			return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
		}
		post.Tenant = a.Tenant
		post.JobPath = jobPath
		tag = tenantTag(ref, jobPath)
		post.Cluster = ref.Cluster
		if sessionCluster != "" {
			post.Cluster = sessionCluster
		}
	}
	if isTask {
		tag = storedTenantTag(taskTenant, taskTenant)
	}
	resp, err := s.deps.RunNotePoster.PostRunNote(ctx, post)
	if err != nil {
		return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	if resp.Error != "" {
		return recordstore.RunNotePostResponse{}, TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: resp.Error}
	}
	return resp, tag, nil
}

// OpenIssueArgs names one issue that a Tenant agent opens.
type OpenIssueArgs struct {
	Tenant string
	Title  string
	Body   string
	Labels []string
}

// OpenIssue serves the open_issue tool. The caller is the tenant's own agent, or
// a tenant writer. The tenant's TenantAgent must enable the issues output. The
// tag names the tenant folder of the TenantAgent's tenant, for the tool's audit
// event. A run of an agent task takes the issue output of its snapshot, and no
// TenantAgent is read for it.
func (s *Server) OpenIssue(ctx context.Context, claims *auth.Claims, a OpenIssueArgs) (forgeapi.IssueReply, TenantTag, *ServiceError) {
	isTask := agentTaskCaller(ctx)
	if !isTask {
		if serr := s.tenantAgentsReady(); serr != nil {
			return forgeapi.IssueReply{}, TenantTag{}, serr
		}
	}
	if s.deps.ForgeRelay == nil {
		return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "forge relay not configured"}
	}
	if a.Tenant == "" || a.Title == "" || len(a.Title) > tenantAgentIssueTitleMax || len(a.Body) > tenantAgentIssueBodyMax {
		return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: "tenant, title, and body must be within their limits"}
	}
	if isTask {
		return s.openTaskIssue(ctx, claims, a)
	}
	ta, ok := s.tenantAgentFor(a.Tenant)
	if !ok || ta.Spec.Outputs.Issues == nil {
		return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "issues are off for this tenant"}
	}
	in := s.deps.TenantAgents.AcceptInput()
	if self, isAgent := callerAgent(claims, in); isAgent {
		if self.Spec.TenantRef.Name != a.Tenant {
			return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "a tenant agent opens issues for its own tenant only"}
		}
	} else {
		refs, serr := s.resolveTenantTenants(ctx, claims, a.Tenant)
		if fault := resolveFault(serr); fault != nil {
			return forgeapi.IssueReply{}, TenantTag{}, fault
		}
		if serr != nil || len(refs) == 0 || !s.canWritePipeline(claims, refs[0], "") {
			return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "the tenant write check refused the issue"}
		}
	}
	reply, tag, _, serr := s.relayIssue(ctx, forgeapi.IssueRequest{
		Tenant:      a.Tenant,
		TenantAgent: forgeapi.TenantAgentRef{Namespace: ta.Namespace, Name: ta.Name, UID: string(ta.UID)},
		Title:       a.Title,
		Body:        a.Body,
		Labels:      a.Labels,
		Actor:       ActorFrom(claims),
		SessionID:   tenantAgentSessionID(ctx).String(),
	})
	return reply, tag, serr
}

// relayIssue sends one issue request to the operator and maps its answer. unknown
// is true when the call failed and the issue can exist.
func (s *Server) relayIssue(ctx context.Context, req forgeapi.IssueRequest) (reply forgeapi.IssueReply, tag TenantTag, unknown bool, serr *ServiceError) {
	reply, err := s.deps.ForgeRelay.Issue(ctx, s.tenantAgentCluster(), req)
	if err != nil && isOperatorUnavailable(err) {
		return forgeapi.IssueReply{}, TenantTag{}, false, &ServiceError{Status: http.StatusServiceUnavailable, Message: codeOperatorUnavailable + ": no operator received the issue request. No issue was opened. Call again."}
	}
	if err != nil && isOperatorTimeout(err) {
		return forgeapi.IssueReply{}, TenantTag{}, true, &ServiceError{Status: http.StatusGatewayTimeout, Message: codeOperatorTimeout + ": the operator did not answer in time. The issue can exist. Look in the repository, then call again later."}
	}
	if err != nil {
		return forgeapi.IssueReply{}, TenantTag{}, true, &ServiceError{Status: http.StatusBadGateway, Message: forgeapi.CodeForgeUnreachable + ": " + err.Error()}
	}
	if !reply.OK {
		return forgeapi.IssueReply{}, TenantTag{}, reply.Code == forgeapi.CodeOutcomeUnknown, &ServiceError{Status: forgeCodeStatus(reply.Code), Message: reply.Code + ": " + reply.Error}
	}
	return reply, storedTenantTag(req.Tenant, req.Tenant), false, nil
}

// SendWebhookArgs holds the JSON object that one agent webhook carries.
type SendWebhookArgs struct {
	Tenant string
	Body   json.RawMessage
}

// SendWebhook serves the send_webhook tool. It needs the webhook output on the
// tenant's TenantAgent and a webhook on the tenant, and queues one signed delivery.
// The tag names the tenant folder of the TenantAgent's tenant, for the tool's
// audit event. A run of an agent task takes the webhook output of its snapshot,
// and no TenantAgent is read for it.
func (s *Server) SendWebhook(ctx context.Context, claims *auth.Claims, a SendWebhookArgs) (string, TenantTag, *ServiceError) {
	isTask := agentTaskCaller(ctx)
	if !isTask {
		if serr := s.tenantAgentsReady(); serr != nil {
			return "", TenantTag{}, serr
		}
	}
	if s.deps.WebhookEnqueuer == nil {
		return "", TenantTag{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	if a.Tenant == "" || len(a.Body) == 0 || len(a.Body) > tenantAgentWebhookMaxBytes || !isJSONObjectBody(a.Body) {
		return "", TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: "tenant is required and body must be a JSON object of at most 16 KiB"}
	}
	if isTask {
		return s.sendTaskWebhook(ctx, claims, a)
	}
	ta, ok := s.tenantAgentFor(a.Tenant)
	if !ok || !ta.Spec.Outputs.Webhook {
		return "", TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "the webhook output is off for this tenant"}
	}
	in := s.deps.TenantAgents.AcceptInput()
	if self, isAgent := callerAgent(claims, in); isAgent && self.Spec.TenantRef.Name != a.Tenant {
		return "", TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "a tenant agent sends webhooks for its own tenant only"}
	}
	tenant := in.Tenants[a.Tenant]
	if tenant != nil && !declaresWebhook(tenant) {
		return "", TenantTag{}, errNoTenantWebhook
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, a.Tenant)
	if fault := resolveFault(serr); fault != nil {
		return "", TenantTag{}, fault
	}
	if serr != nil || len(refs) == 0 {
		return "", TenantTag{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}
	if _, isAgent := callerAgent(claims, in); !isAgent && !s.canWritePipeline(claims, refs[0], "") {
		return "", TenantTag{}, &ServiceError{Status: http.StatusForbidden, Message: "the tenant write check refused the webhook"}
	}
	sess, inSession, err := s.tenantAgentSession(ctx)
	if err != nil {
		// A delivery of a session carries that session, never a synthetic one.
		return "", TenantTag{}, errSessionUnavailable
	}
	req := recordstore.TenantAgentWebhookRequest{
		Event:     recordstore.WebhookEventTenantAgent,
		Cluster:   refs[0].Cluster,
		Tenant:    a.Tenant,
		Principal: claims.Subject,
		Body:      a.Body,
	}
	if inSession {
		req.SessionID = sess.ID.String()
		if run, ok := sess.Context["run"].(string); ok {
			req.RunID = run
		}
	}
	if req.SessionID == "" {
		req.SessionID = uuid.Must(uuid.NewV7()).String()
	}
	id, tag, _, serr := s.enqueueWebhook(ctx, req, tenant != nil)
	return id, tag, serr
}

// errNoTenantWebhook answers a message for a tenant that declares no webhook.
var errNoTenantWebhook = &ServiceError{Status: http.StatusBadRequest, Message: "no webhook is set for this tenant"}

func declaresWebhook(t *v1alpha1.Tenant) bool {
	return t.Spec.Pipelines != nil && t.Spec.Pipelines.Notifications != nil && t.Spec.Pipelines.Notifications.Webhook != nil
}

// enqueueWebhook queues one message with a new call id. declared is true when the
// Tenant object is known to declare a webhook. unknown is true when the call failed
// and the message can be in the queue.
func (s *Server) enqueueWebhook(ctx context.Context, req recordstore.TenantAgentWebhookRequest, declared bool) (id string, tag TenantTag, unknown bool, serr *ServiceError) {
	req.CallID = uuid.Must(uuid.NewV7()).String()
	resp, err := s.deps.WebhookEnqueuer.Enqueue(ctx, req)
	if err != nil {
		return "", TenantTag{}, !isOperatorUnavailable(err), &ServiceError{Status: http.StatusServiceUnavailable, Message: "the record store is not reachable"}
	}
	if !resp.OK && resp.Error == recordstore.TenantAgentWebhookErrNoPlacement {
		return "", TenantTag{}, false, &ServiceError{Status: http.StatusConflict, Message: "the tenant has a webhook, but it has no cell placement yet. Varroa sent no message. Call again when the tenant has a cell."}
	}
	if !resp.OK && resp.Error == recordstore.TenantAgentWebhookErrNoWebhook && declared {
		return "", TenantTag{}, false, &ServiceError{Status: http.StatusConflict, Message: "the tenant declares a webhook, but Varroa holds no usable webhook for it. The Notifications condition of the Tenant names the cause. Varroa sent no message."}
	}
	if !resp.OK {
		return "", TenantTag{}, resp.Error == recordstore.TenantAgentWebhookErrInternal, &ServiceError{Status: http.StatusBadRequest, Message: resp.Error}
	}
	return resp.DeliveryID, storedTenantTag(req.Tenant, req.Tenant), false, nil
}

// isJSONObjectBody reports whether raw is one JSON object.
func isJSONObjectBody(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil || m == nil {
		return false
	}
	return errors.Is(dec.Decode(&struct{}{}), io.EOF)
}
