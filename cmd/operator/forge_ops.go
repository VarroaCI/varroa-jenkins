package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/keylock"
)

// forgeRequestTimeout bounds one forge check or read on the operator, and it
// caps the work of one issue. It stays under the requester's
// forgeapi.RequestTimeout, so the operator returns its own reply first.
const forgeRequestTimeout = 25 * time.Second

// forgePullRequestTimeout limits the work of one pull-request request whose
// deadline is far in the future. The requester sets the deadline, so this is
// only an upper limit.
const forgePullRequestTimeout = 80 * time.Second

// forgeReplyMargin keeps time for the reply to reach the requester after the
// work ends.
const forgeReplyMargin = 5 * time.Second

// forgePullRequestReserve is the time that the operator keeps before the
// requester's deadline. The cleanup after a failed write runs for up to
// forgeops.CleanupTimeout. The deadline compares the requester's clock with
// this replica's clock. The reserve also absorbs a small clock skew.
const forgePullRequestReserve = forgeops.CleanupTimeout + forgeReplyMargin

// forgePullRequestMinBudget is the least work time that a pull request needs.
// A request with less time left is refused before any forge call.
const forgePullRequestMinBudget = 15 * time.Second

// forgeIssueReserve is the time that the operator keeps before an issue
// requester's deadline. No cleanup runs after an issue write. The margin also
// absorbs a small clock skew.
const forgeIssueReserve = forgeReplyMargin

// forgeIssueMinBudget is the least work time that an issue needs. A request
// with less time left is refused before any forge call.
const forgeIssueMinBudget = 10 * time.Second

// forgeConcurrency limits the forge requests that one replica runs at a
// time on one verb subject. forge.pullrequest also takes a lock for each
// Tenant, so two calls for one Tenant never race on one branch. The Tenant lock
// refuses a second call at once instead of waiting for the first.
const forgeConcurrency = 4

// forgeOps is the slice of *forgeops.Ops that the forge handlers call.
type forgeOps interface {
	Check(ctx context.Context, req forgeapi.CheckRequest) forgeapi.CheckReply
	Read(ctx context.Context, req forgeapi.ReadRequest) forgeapi.ReadReply
	Issue(ctx context.Context, req forgeapi.IssueRequest, releaseNamespace string) forgeapi.IssueReply
	PullRequest(ctx context.Context, req forgeapi.PullRequestRequest) forgeapi.PullRequestReply
	Permission(ctx context.Context, req forgeapi.PermissionRequest) forgeapi.PermissionReply
	PullInfo(ctx context.Context, req forgeapi.PullInfoRequest) forgeapi.PullInfoReply
	Review(ctx context.Context, req forgeapi.ReviewRequest) forgeapi.ReviewReply
	BundleCheck(ctx context.Context, req forgeapi.BundleCheckRequest) forgeapi.BundleCheckReply
	PullUpdate(ctx context.Context, req forgeapi.PullUpdateRequest) forgeapi.PullUpdateReply
	ReviewInfo(ctx context.Context, req forgeapi.ReviewInfoRequest) forgeapi.ReviewInfoReply
	MergeCheck(ctx context.Context, req forgeapi.MergeCheckRequest) forgeapi.MergeCheckReply
}

// shardEnterer registers work on a held ring shard. It returns false when the
// replica does not hold the shard.
type shardEnterer func(ctx context.Context, key string) (context.Context, func(), bool)

// handleForgeCheck answers one operator.<cluster>.forge.check request. A
// replica that does not own the Tenant's shard returns nil, so it sends no
// reply.
func handleForgeCheck(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.CheckRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge check decode failed", "error", err)
		return encodeForgeReply(forgeapi.CheckReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, forgeRequestTimeout)
	defer cancel()
	return encodeForgeReply(ops.Check(rctx, req))
}

// handleForgeRead answers one operator.<cluster>.forge.read request. The
// ownership rule is the same as handleForgeCheck.
func handleForgeRead(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.ReadRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge read decode failed", "error", err)
		return encodeForgeReply(forgeapi.ReadReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, forgeRequestTimeout)
	defer cancel()
	return encodeForgeReply(ops.Read(rctx, req))
}

// handleForgePermission answers one operator.<cluster>.forge.permission
// request. The ownership rule is the same as handleForgeCheck.
func handleForgePermission(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.PermissionRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge permission decode failed", "error", err)
		return encodeForgeReply(forgeapi.PermissionReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, forgeRequestTimeout)
	defer cancel()
	return encodeForgeReply(ops.Permission(rctx, req))
}

// handleForgePullInfo answers one operator.<cluster>.forge.pullinfo request. The
// ownership rule is the same as handleForgeCheck.
func handleForgePullInfo(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.PullInfoRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge pullinfo decode failed", "error", err)
		return encodeForgeReply(forgeapi.PullInfoReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, forgeRequestTimeout)
	defer cancel()
	return encodeForgeReply(ops.PullInfo(rctx, req))
}

// handleForgeReview answers one operator.<cluster>.forge.review request. The
// ownership rule and the deadline rule are the same as handleForgeIssue.
func handleForgeReview(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.ReviewRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge review decode failed", "error", err)
		return encodeForgeReply(forgeapi.ReviewReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	if req.Deadline.IsZero() {
		return encodeForgeReply(forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "deadline is required"}})
	}
	now := time.Now()
	work, ok := forgeWorkDeadline(now, req.Deadline, forgeIssueReserve, forgeRequestTimeout, forgeIssueMinBudget)
	if !ok {
		logger.Info("forge review has too little time left", "tenant", req.Tenant, "left", req.Deadline.Sub(now).Round(time.Second))
		return encodeForgeReply(forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeRequestExpired,
			Error: "too little time was left for the review, so none was posted. Call again."}})
	}
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.Review(rctx, req))
}

// handleForgeBundleCheck answers one operator.<cluster>.forge.bundlecheck request.
// The ownership rule and the deadline rule are the same as handleForgeIssue. The
// work is several git commands, so it gets the time of a pull request.
func handleForgeBundleCheck(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.BundleCheckRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge bundlecheck decode failed", "error", err)
		return encodeForgeReply(forgeapi.BundleCheckReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	if req.Deadline.IsZero() {
		return encodeForgeReply(forgeapi.BundleCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "deadline is required"}})
	}
	now := time.Now()
	work, ok := forgeWorkDeadline(now, req.Deadline, forgeReplyMargin, forgePullRequestTimeout, forgePullRequestMinBudget)
	if !ok {
		logger.Info("forge bundlecheck has too little time left", "tenant", req.Tenant, "left", req.Deadline.Sub(now).Round(time.Second))
		return encodeForgeReply(forgeapi.BundleCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeRequestExpired,
			Error: "too little time was left for the bundle check. Call again."}})
	}
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.BundleCheck(rctx, req))
}

// taskPullRequestEvent is the activity event of the pull request of a run.
func taskPullRequestEvent(cluster string, req forgeapi.PullRequestRequest, reply forgeapi.PullRequestReply) activity.Event {
	return activity.Event{
		Timestamp: time.Now().UTC(), Type: "agent_task.pull_request_opened", Source: "operator", Actor: "operator",
		Cluster: cluster, Severity: "info", ItemPath: req.Tenant, Tenant: activity.PipelinesTenant(req.Tenant), URL: reply.URL,
		Message: fmt.Sprintf("Task %s of tenant %s opened draft pull request #%d for run %s", req.Task, req.Tenant, reply.Number, req.Bundle.RunID),
	}
}

// bundleObjects reads the bundles of agent task runs. It opens the bucket for each
// read, because the BFF creates it and can start after the operator.
type bundleObjects struct{ conn *bus.Conn }

func (b bundleObjects) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	store, err := b.conn.ObjectStore(bus.AgentBundlesBucket)
	if err != nil {
		return nil, err
	}
	return store.Get(ctx, name)
}

// handleForgeIssue answers one operator.<cluster>.forge.issue request. The
// ownership rule is the same as handleForgeCheck: the shard owner of the
// Tenant's key opens the issue, and no other replica replies.
func handleForgeIssue(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, releaseNamespace string, data []byte) []byte {
	var req forgeapi.IssueRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge issue decode failed", "error", err)
		return encodeForgeReply(forgeapi.IssueReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	if req.Deadline.IsZero() {
		return encodeForgeReply(forgeapi.IssueReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "deadline is required"}})
	}
	now := time.Now()
	work, ok := forgeWorkDeadline(now, req.Deadline, forgeIssueReserve, forgeRequestTimeout, forgeIssueMinBudget)
	if !ok {
		logger.Info("forge issue has too little time left", "tenant", req.Tenant, "left", req.Deadline.Sub(now).Round(time.Second))
		return encodeForgeReply(forgeapi.IssueReply{Status: forgeapi.Status{Code: forgeapi.CodeRequestExpired,
			Error: "too little time was left for the issue, so none was opened. Call again."}})
	}
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.Issue(rctx, req, releaseNamespace))
}

// handleForgePullRequest answers one operator.<cluster>.forge.pullrequest
// request. The ownership rule is the same as handleForgeCheck. One request for
// each Tenant runs at a time on the replica. A second request for a Tenant is
// refused at once with pull_request_busy, so a request never holds a bus slot
// while it waits for a Tenant.
func handleForgePullRequest(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, locks *keylock.KeyLock, data []byte) []byte {
	var req forgeapi.PullRequestRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge pullrequest decode failed", "error", err)
		return encodeForgeReply(forgeapi.PullRequestReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	if req.Deadline.IsZero() {
		return encodeForgeReply(forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "deadline is required"}})
	}
	now := time.Now()
	work, ok := forgeWorkDeadline(now, req.Deadline, forgePullRequestReserve, forgePullRequestTimeout, forgePullRequestMinBudget)
	if !ok {
		logger.Info("forge pullrequest has too little time left", "tenant", req.Tenant, "left", req.Deadline.Sub(now).Round(time.Second))
		return pullRequestExpired()
	}
	key := forgeops.ShardKey(req.Tenant)
	if !locks.TryLock(key) {
		logger.Info("forge pullrequest refused, another pull request for the Tenant runs", "tenant", req.Tenant)
		return encodeForgeReply(forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodePullRequestBusy,
			Error: "another pull request for this Tenant is running, so none was opened. Call again after it ends."}})
	}
	defer locks.Unlock(key)
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.PullRequest(rctx, req))
}

// handleForgeReviewInfo reads one review with the shorter limit of a plain read.
func handleForgeReviewInfo(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.ReviewInfoRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge reviewinfo decode failed", "error", err)
		return encodeForgeReply(forgeapi.ReviewInfoReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	rctx, cancel := context.WithTimeout(wctx, forgeRequestTimeout)
	defer cancel()
	return encodeForgeReply(ops.ReviewInfo(rctx, req))
}

// handleForgeMergeCheck needs no lock of the Tenant, because it writes nothing.
func handleForgeMergeCheck(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, data []byte) []byte {
	var req forgeapi.MergeCheckRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge mergecheck decode failed", "error", err)
		return encodeForgeReply(forgeapi.MergeCheckReply{Status: invalidForgeStatus()})
	}
	wctx, leave, ok := enter(ctx, forgeops.ShardKey(req.Tenant))
	if !ok {
		return nil
	}
	defer leave()
	work, ok := forgeWorkDeadline(time.Now(), req.Deadline, forgeReplyMargin, forgePullRequestTimeout, forgePullRequestMinBudget)
	if !ok {
		return encodeForgeReply(forgeapi.MergeCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeRequestExpired, Error: "too little time was left for the check"}})
	}
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.MergeCheck(rctx, req))
}

// handleForgePullUpdate answers one operator.<cluster>.forge.pullupdate request. It
// holds the same lock of the Tenant as handleForgePullRequest. An update never deletes
// a branch, so it keeps no time for a cleanup.
func handleForgePullUpdate(ctx context.Context, logger *slog.Logger, ops forgeOps, enter shardEnterer, locks *keylock.KeyLock, data []byte) []byte {
	var req forgeapi.PullUpdateRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("forge pullupdate decode failed", "error", err)
		return encodeForgeReply(forgeapi.PullUpdateReply{Status: invalidForgeStatus()})
	}
	refuse := func(code, text string) []byte {
		return encodeForgeReply(forgeapi.PullUpdateReply{Status: forgeapi.Status{Code: code, Error: text}})
	}
	key := forgeops.ShardKey(req.Tenant)
	wctx, leave, ok := enter(ctx, key)
	if !ok {
		return nil
	}
	defer leave()
	if req.Deadline.IsZero() {
		return refuse(forgeapi.CodeInvalidRequest, "deadline is required")
	}
	work, ok := forgeWorkDeadline(time.Now(), req.Deadline, forgeReplyMargin, forgePullRequestTimeout, forgePullRequestMinBudget)
	if !ok {
		return refuse(forgeapi.CodeRequestExpired, "too little time was left for the update, so nothing was pushed. Call again.")
	}
	if !locks.TryLock(key) {
		return refuse(forgeapi.CodePullRequestBusy, "another pull request for this Tenant is running, so nothing was pushed. Call again after it ends.")
	}
	defer locks.Unlock(key)
	rctx, cancel := context.WithDeadline(wctx, work)
	defer cancel()
	return encodeForgeReply(ops.PullUpdate(rctx, req))
}

// taskPullRequestUpdatedEvent is the activity event of a push to the branch of an open
// pull request.
func taskPullRequestUpdatedEvent(cluster string, u forgeops.PullRequestUpdate) activity.Event {
	message := fmt.Sprintf("Task %s of tenant %s added %d commits to pull request #%d for run %s", u.Task, u.Tenant, u.Commits, u.Number, u.RunID)
	if u.MergedBase != "" {
		message = fmt.Sprintf("Task %s of tenant %s merged %s into pull request #%d for run %s", u.Task, u.Tenant, u.MergedBase, u.Number, u.RunID)
	}
	return activity.Event{
		Timestamp: time.Now().UTC(), Type: "agent_task.pull_request_updated", Source: "operator", Actor: "operator",
		Cluster: cluster, Severity: "info", ItemPath: u.Tenant, Tenant: activity.PipelinesTenant(u.Tenant), URL: u.URL,
		Message: message,
	}
}

// pullRequestExpired is the reply to a pull request whose deadline leaves too
// little work time when it arrives. No forge call runs for it.
func pullRequestExpired() []byte {
	return encodeForgeReply(forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeRequestExpired,
		Error: "too little time was left for the pull request, so none was opened. Call again."}})
}

// forgeWorkDeadline returns the end of the work time for a request that the
// requester stops waiting for at deadline. The work ends reserve before the
// deadline and at most limit after now. ok is false when less than minBudget
// of work time is left.
func forgeWorkDeadline(now, deadline time.Time, reserve, limit, minBudget time.Duration) (work time.Time, ok bool) {
	work = deadline.Add(-reserve)
	if ceil := now.Add(limit); work.After(ceil) {
		work = ceil
	}
	return work, work.Sub(now) >= minBudget
}

// invalidForgeStatus is the reply to a request that does not decode.
func invalidForgeStatus() forgeapi.Status {
	return forgeapi.Status{Code: forgeapi.CodeInvalidRequest, Error: "invalid request"}
}

// encodeForgeReply returns the JSON form of a reply. HTML escaping is off.
func encodeForgeReply(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// The reply types hold only strings and numbers, so this is unreachable.
		return nil
	}
	return buf.Bytes()
}

// forgeRunner serves one forge verb on every replica. It subscribes with no
// queue group, because only the Tenant's shard owner may answer, and a queue
// group could hand the request to a replica that does not hold the shard.
type forgeRunner struct {
	busConn *bus.Conn
	cluster string
	verb    string
	limit   int
	handle  func(ctx context.Context, data []byte) []byte
	logger  *slog.Logger
}

// NeedLeaderElection reports that the runner runs on every replica.
func (r *forgeRunner) NeedLeaderElection() bool { return false }

// Start serves the verb until ctx ends.
func (r *forgeRunner) Start(ctx context.Context) error {
	subject := bus.OperatorForgeSubject(r.cluster, r.verb)
	sub, err := r.busConn.ServeRequestsConcurrently(subject, "", r.limit, func(data []byte) []byte {
		return r.handle(ctx, data)
	})
	if err != nil {
		return fmt.Errorf("subscribe forge %s: %w", r.verb, err)
	}
	<-ctx.Done()
	if err := sub.Unsubscribe(); err != nil {
		r.logger.Warn("unsubscribe forge verb failed", "verb", r.verb, "error", err)
	}
	return nil
}
