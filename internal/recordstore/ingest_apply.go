package recordstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// ErrUnknownKind means an envelope's kind is outside the kinds
// ingestKinds lists. The consumer acknowledges and drops such an event;
// it can never become readable.
var ErrUnknownKind = errors.New("unknown ingest kind")

// ErrMalformedEnvelope means an envelope's run_id is not a valid UUID,
// or its typed payload does not decode. The consumer acknowledges and
// drops such an event; a permanent input error can never become
// readable, so it must not retry forever.
var ErrMalformedEnvelope = errors.New("malformed ingest envelope")

// ApplyResult reports a non-error outcome of Ingester.Apply the caller
// still needs to act on.
type ApplyResult struct {
	// Conflict is true when a run.started write hit the run_intents
	// build-number UNIQUE constraint. The recorder stored the run with a
	// null build number and moved the intent to CONSUMED with a null
	// build number. The caller acknowledges the message and counts
	// recorder_ingest_conflict_total.
	Conflict bool

	// ConflictRunID and ConflictNumber name the run that already holds
	// the reported number, for the caller's log line.
	ConflictRunID  string
	ConflictNumber int64

	// NumberTakenFrom names the unstarted run whose grant a run.started
	// took, because Jenkins built the arriving run under that number.
	NumberTakenFrom string

	// NumberMismatch is true when a run.started reported a build number
	// other than the grant it applied. The caller counts
	// recorder_ingest_number_mismatch_total and logs both numbers.
	NumberMismatch   bool
	MismatchGranted  int64
	MismatchReported int64

	// Truncated is true when a job.schedules envelope reported
	// truncation. The recorder upserted every carried row and deleted
	// none. The caller acknowledges the message and counts
	// recorder_schedules_truncated_total.
	Truncated bool

	// ScheduleStale is true when a job.schedules envelope's time was not
	// newer than its cell's stored watermark. The write changed no row.
	// The caller acknowledges the message and counts it.
	ScheduleStale bool

	// BranchesStale is true when a job.branches envelope's time was not
	// newer than its cell's branch watermark. The write changed no row.
	BranchesStale bool

	// InventoryAhead is true when a job.schedules or job.branches
	// envelope's taken time was more than jobInventoryMaxSkew ahead of
	// the recorder clock. The write changed no row and kept the cell's
	// watermark. InventoryAheadBy is the amount by which the taken time
	// was ahead.
	InventoryAhead   bool
	InventoryAheadBy time.Duration

	// RefusedRows names each row of a job.schedules or job.branches
	// envelope that Postgres refused for its data. The recorder stored
	// every other row and raised the watermark. The caller acknowledges
	// the message and logs each refused row.
	RefusedRows []RefusedInventoryRow

	// TriggerFailedReason holds the reason code of a run.trigger_failed
	// envelope the recorder stored, or skipped because a row already
	// exists. The caller acknowledges the message and counts
	// recorder_ingest_trigger_failed_total with that reason code.
	TriggerFailedReason string

	// TriggerFailedStored reports whether that envelope's insert wrote a
	// row. It is false when the conflict clause skipped the insert,
	// because a redelivery or a real run already holds the run id.
	TriggerFailedStored bool

	// TriggerAcceptedStored reports whether a run.trigger_accepted
	// envelope's insert wrote a row or moved an accepted-only row to a new
	// cell. It is false when the conflict clause skipped the write, because
	// a redelivery or a real run already holds the run id. The caller acknowledges the message and counts
	// recorder_ingest_trigger_accepted_total with a stored attribute.
	TriggerAcceptedStored bool

	// ResumeFailedCleared reports whether a run.resume_failed envelope
	// returned a run to the armed state. It is false for a reason code
	// that proves the target reached the build load, and false when the
	// guard matched no row. The caller acknowledges the message either
	// way and logs the outcome.
	ResumeFailedCleared bool

	// ResumeFailedReason holds that envelope's reason code, for the
	// caller's log line.
	ResumeFailedReason string

	// ResumeFailedInstance holds the instance the failed command named.
	// The envelope's own CellInstance is the cell's current registered
	// instance, which an INSTANCE_MISMATCH failure proves is a different
	// pod, so a log line that read it would name the wrong target.
	ResumeFailedInstance string

	// CommandRefusedStored reports whether a run.command_refused envelope
	// wrote its notice onto the run. It is false when no run row matched
	// the guard, or when the run already holds a newer notice. The caller
	// acknowledges the message either way and counts
	// recorder_ingest_command_refused_total.
	CommandRefusedStored bool

	// CommandRefused holds that envelope's command name, for the caller's
	// counter and log line.
	CommandRefused string

	// RunCancelledStored reports whether a run.cancelled envelope ended its
	// queued run. It is false when the row is not a QUEUED row of the
	// sending cell that records no build. The caller acknowledges the
	// message either way.
	RunCancelledStored bool

	// RunCancelledWaitCleared reports whether that write deleted the run's
	// wait row, so notify publishes one wait notification.
	RunCancelledWaitCleared bool

	// SupersededStart is true when a run.started reported a build number
	// below the intent's stored number from an instance other than the
	// intent's current owner: the ledger moved and refreshed the intent
	// after that build was authorized. The recorder wrote nothing. The
	// caller acknowledges the message and counts
	// recorder_ingest_superseded_start_total. SupersededReported,
	// SupersededStored, and SupersededOwner carry the two numbers and
	// the owning instance for the caller's log line.
	SupersededStart    bool
	SupersededReported int64
	SupersededStored   int64
	SupersededOwner    string

	// RefusedSource is true when a run.source write carried a seq below
	// the stored source_seq. The merge then left every stored value in
	// place, so the caller acknowledges the message and publishes
	// nothing.
	RefusedSource bool

	// RefusedInput is true when a run.input write carried a seq below
	// the stored inputs_seq, and when the run already holds a terminal
	// status. The write then left every stored value in place, so the
	// caller acknowledges the message and publishes nothing.
	RefusedInput bool

	// ForeignSender is true when a run.stage, run.changes, run.source,
	// run.input, or run.provenance envelope came from a cell instance that
	// does not own the run (senderOwnsRun). It is also true when a run.tests, run.quality,
	// or run.artifacts envelope, or a run.log envelope with no gateway
	// fact, came from such an instance on a cell run
	// (senderOwnsCompletion). The recorder wrote nothing. The caller
	// acknowledges the message, logs it, and publishes nothing.
	ForeignSender bool

	// AdoptedOwner is true when the write moved the run to its sender, the
	// replacement pod of a controller with no cell role
	// (adoptReplacementPod). Apply publishes the owner move signal after
	// the commit.
	AdoptedOwner bool

	// ReleasedFleetLocks names every fleet lock a terminal run.completed
	// write released, one entry per deleted row, so notify publishes one
	// lock notification per row. Every other kind releases none.
	ReleasedFleetLocks []ReleasedFleetLock

	// CompletedOwner reports whether a run.completed envelope came from
	// the instance that owns the run. Only that write sets the terminal
	// columns. A completion from any other instance merges an audit fact
	// into the payload and changes no terminal column, so its notification
	// carries no status and no result.
	CompletedOwner bool

	// RunDuplicate reports whether a stored run.trigger_accepted, a
	// run.started, or an owner run.completed write left the envelope's own
	// run DUPLICATE. Its notification then carries the status DUPLICATE
	// in place of the kind's own status.
	RunDuplicate bool

	// MarkedDuplicate is the run notification of another run that the
	// duplicate backstop of a run.started write marked DUPLICATE. It
	// carries the marked row's own identity. It is nil when the backstop
	// marked no other run.
	MarkedDuplicate *RunNotification
}

// Ingester applies one IngestEnvelope to the record tables inside a
// single transaction. It is the write path the durable consumer calls
// for every delivered message.
type Ingester struct {
	pool          *pgxpool.Pool
	conn          *bus.Conn
	logger        *slog.Logger
	fanoutEval    *GrantEvaluator
	fanoutMetrics *UpstreamFanoutMetrics
	sweepMetrics  *InterruptedMetrics
	stateDeleter  ObjectDeleter
	notifier      *RunNotifier
	activityPub   *activity.Publisher
	// activityRetention is the activity window. Zero sets no lower bound.
	activityRetention time.Duration

	// webhookDashboardURL is the dashboard base URL a webhook payload's
	// url field prefixes. webhookNudge wakes the dispatcher after a
	// terminal write enqueues a delivery.
	webhookDashboardURL string
	webhookNudge        func()

	// restoreRead reads the restore_commit_status action after an owner
	// completion commits. A nil value reads with restoreStatusAction. A
	// test sets a failing read here.
	restoreRead func(ctx context.Context, q restoreQuerier, intent *intentRow) (*LedgerAction, error)
}

// NewIngester returns an Ingester over pool. conn publishes a ledger
// action the duplicate backstop raises; a nil conn skips publishing,
// which a test with no bus connection relies on.
func NewIngester(pool *pgxpool.Pool, conn *bus.Conn, logger *slog.Logger) *Ingester {
	if logger == nil {
		logger = slog.Default()
	}
	return &Ingester{pool: pool, conn: conn, logger: logger}
}

// SetUpstreamFanout enables the fan-out round design.md D9 runs after
// every owner run.completed write. An Ingester built with no call to
// this method runs no fan-out, which is what every existing NewIngester
// caller keeps getting.
func (g *Ingester) SetUpstreamFanout(evaluator *GrantEvaluator, metrics *UpstreamFanoutMetrics) {
	g.fanoutEval = evaluator
	g.fanoutMetrics = metrics
}

// SetWebhooks enables the completion webhook. Each owner run.completed
// that carries a result enqueues one delivery in its own transaction when
// the tenant declares a webhook. dashboardURL prefixes the payload's url
// field, and an empty value omits the field. nudge runs after the commit
// that enqueued a delivery, and it must never block. A nil nudge leaves
// delivery to the dispatcher's own tick.
func (g *Ingester) SetWebhooks(dashboardURL string, nudge func()) {
	g.webhookDashboardURL = dashboardURL
	g.webhookNudge = nudge
}

// SetSweepMetrics gives the ingest path the sweep's own counters. It
// counts the re-fire marker self-heal a rejected trigger performs, and
// the resume outcome a failed resume answers. One object carries both,
// because the takeover already holds it: a second setter and a second
// field would let one missed call drop a counter in silence.
//
// It follows SetUpstreamFanout's own convention. An Ingester built with
// no call to this method still heals the marker and still answers the
// resume, and counts nothing, because every add is a no-op on a nil
// receiver.
func (g *Ingester) SetSweepMetrics(metrics *InterruptedMetrics) {
	g.sweepMetrics = metrics
}

// SetStateDeleter enables the run-state cleanup that follows a run's
// real terminal write, the recorder's own cap refusal, and a drop. An
// Ingester built with no call to this method deletes nothing, which every
// existing caller keeps getting.
func (g *Ingester) SetStateDeleter(d ObjectDeleter) {
	g.stateDeleter = d
}

// SetRunNotifier enables the live run notifications the BFF streams. An
// Ingester built with no call to this method publishes nothing, which
// every test with no bus relies on.
func (g *Ingester) SetRunNotifier(n *RunNotifier) {
	g.notifier = n
}

// SetActivityPublisher sets the publisher that sends each activity row the
// ingest writes, after the commit. An Ingester built with no call to this
// method writes the rows and publishes nothing, which every test with no bus
// relies on.
func (g *Ingester) SetActivityPublisher(p *activity.Publisher) {
	g.activityPub = p
}

// SetActivityRetention sets the activity window. The ingest writes no activity
// row that is older. An Ingester built with no call to this method has no such
// bound.
func (g *Ingester) SetActivityRetention(d time.Duration) {
	g.activityRetention = d
}

// ActivityPublisher returns the publisher that SetActivityPublisher set.
func (g *Ingester) ActivityPublisher() *activity.Publisher {
	return g.activityPub
}

// notify publishes one ingest envelope's live notifications: the run
// notification the kind earns, the run notification of another run the
// write marked DUPLICATE, one lock notification per fleet lock the write
// released, and one wait notification when a queued cancel cleared the
// run's wait row. It publishes nothing for a nil notifier or a failed
// write. The families are independent facts about one commit, so a write
// that earns no run notification still publishes the others it owes.
func (g *Ingester) notify(env IngestEnvelope, res ApplyResult, err error) {
	if err != nil || g.notifier == nil {
		return
	}
	if n, ok := notificationFor(env, res); ok {
		g.notifier.Notify(n)
	}
	if res.MarkedDuplicate != nil {
		g.notifier.Notify(*res.MarkedDuplicate)
	}
	for _, lock := range res.ReleasedFleetLocks {
		g.notifier.Notify(lockNotification(lock.Cluster, lock.Tenant, lock.JobPath, lock.LockName, env.RunID, FleetLockStateReleased))
	}
	if res.RunCancelledWaitCleared {
		g.notifier.Notify(RunNotification{Kind: "wait", Cluster: env.Cluster, Tenant: env.Tenant,
			JobPath: env.JobPath, RunID: env.RunID, State: WaitStateCleared})
	}
}

// errDropObjectsLeft reports a drop that committed while its objects are still
// in the store. The consumer delivers the drop again.
var errDropObjectsLeft = errors.New("the objects of a dropped run are still stored")

// Apply writes env to the record tables. It returns ErrIntentMissing
// when no run_intents row exists for env.RunID, ErrUnknownKind when
// env.Kind is outside the kinds ingestKinds lists, and
// ErrMalformedEnvelope when env.RunID is not a valid UUID or a typed
// payload does not decode. Any other error is a retryable database
// failure. A nil error and a false ApplyResult.Conflict mean the write
// committed cleanly. Apply never waits for an announce: it is
// ApplyDelivery with waitAnnounce false.
func (g *Ingester) Apply(ctx context.Context, env IngestEnvelope) (ApplyResult, error) {
	return g.ApplyDelivery(ctx, env, false)
}

// ApplyDelivery is Apply for one delivery of a stream message. With
// waitAnnounce true, an event that the replacement pod of a controller
// with no cell role sends before the operator announces that pod writes
// nothing and answers ErrAwaitingAnnounce (awaitingAnnounceSQL). With
// waitAnnounce false, the same event takes the rule of any other sender.
//
// The time of an activity row comes from the sender, so it can be in a month
// with no activity partition. The failed transaction wrote nothing.
// ApplyDelivery then makes that partition and applies the event again. One
// delivery makes at most activityPartitionsPerDelivery partitions, and the next
// delivery continues.
func (g *Ingester) ApplyDelivery(ctx context.Context, env IngestEnvelope, waitAnnounce bool) (ApplyResult, error) {
	for made := 0; ; made++ {
		result, err := g.applyDelivery(ctx, env, waitAnnounce)
		var missing *noActivityPartitionError
		if !errors.As(err, &missing) || made == activityPartitionsPerDelivery {
			return result, err
		}
		if err := ensureActivityPartitionForTime(ctx, g.pool, missing.ts); err != nil {
			return ApplyResult{}, err
		}
	}
}

// activityPartitionsPerDelivery bounds the partitions that one delivery of a
// build envelope makes.
const activityPartitionsPerDelivery = 4

func (g *Ingester) applyDelivery(ctx context.Context, env IngestEnvelope, waitAnnounce bool) (ApplyResult, error) {
	if !IsKnownKind(env.Kind) {
		return ApplyResult{}, fmt.Errorf("%w: %s", ErrUnknownKind, env.Kind)
	}

	// job.schedules carries no run_id and needs no run_intents row: the
	// message describes a cell, not a run. Every other kind's write goes
	// through the run_intents-anchored path below.
	if env.Kind == KindJobSchedules {
		return g.applyJobSchedules(ctx, env)
	}
	if env.Kind == KindJobBranches {
		return g.applyJobBranches(ctx, env)
	}

	// run.trigger_failed and run.trigger_accepted each write the only
	// record of its run when no other event has arrived, so no intent
	// needs to exist before either one. Both take the same early route.
	if env.Kind == KindRunTriggerFailed {
		res, err := g.applyTriggerFailed(ctx, env)
		g.notify(env, res, err)
		return res, err
	}
	if env.Kind == KindRunTriggerAccepted {
		res, err := g.applyTriggerAccepted(ctx, env)
		g.notify(env, res, err)
		return res, err
	}

	// run.resume_failed touches one runs row and nothing else. The run
	// already holds an intent, but this write needs none of it, so the
	// kind takes the same early route the two trigger kinds take.
	if env.Kind == KindRunResumeFailed {
		res, err := g.applyResumeFailed(ctx, env)
		g.notify(env, res, err)
		return res, err
	}

	// run.command_refused touches one runs row and nothing else, like
	// run.resume_failed.
	if env.Kind == KindRunCommandRefused {
		res, err := g.applyCommandRefused(ctx, env)
		g.notify(env, res, err)
		return res, err
	}

	// run.cancelled ends one runs row that records no build, so it needs
	// no intent either.
	if env.Kind == KindRunCancelled {
		res, err := g.applyRunCancelled(ctx, env)
		g.notify(env, res, err)
		return res, err
	}

	runID, err := uuid.Parse(env.RunID)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("%w: run_id is not a valid uuid: %v", ErrMalformedEnvelope, err)
	}

	dispatched, err := g.applyOnce(ctx, runID, env, false, waitAnnounce)
	result := ApplyResult{}
	if err != nil {
		if !isBuildNumberConflict(err) {
			return result, err
		}
		dispatched, err = g.applyOnce(ctx, runID, env, true, waitAnnounce)
		if err != nil {
			return result, err
		}
		// The retry can answer superseded on its own: the first attempt
		// released the intent lock when it rolled back, and a claim can
		// move and refresh the intent before the retry reads it. No
		// null-number run was stored then, so Conflict stays false.
		if !dispatched.supersededStart {
			result.Conflict = true
			result.ConflictRunID = dispatched.conflictRunID
			result.ConflictNumber = dispatched.conflictNumber
			g.logger.Warn("run.started build number conflict; stored run with a null build number",
				"runID", env.RunID, "buildNumber", dispatched.conflictNumber,
				"holderRunID", dispatched.conflictRunID)
		}
	}
	if dispatched.numberTakenFrom != "" {
		result.NumberTakenFrom = dispatched.numberTakenFrom
		g.logger.Warn("run.started took the build number of an unstarted grant",
			"runID", env.RunID, "holderRunID", dispatched.numberTakenFrom)
	}
	if dispatched.numberMismatch {
		result.NumberMismatch = true
		result.MismatchGranted = dispatched.mismatchGranted
		result.MismatchReported = dispatched.mismatchReported
	}
	if dispatched.supersededStart {
		result.SupersededStart = true
		result.SupersededReported = dispatched.supersededReported
		result.SupersededStored = dispatched.supersededStored
		result.SupersededOwner = dispatched.supersededOwner
	}
	if dispatched.refusedSource {
		result.RefusedSource = true
	}
	if dispatched.refusedInput {
		result.RefusedInput = true
	}
	result.ForeignSender = dispatched.foreignSender
	result.AdoptedOwner = dispatched.adoptedOwner
	result.ReleasedFleetLocks = dispatched.releasedFleetLocks
	result.CompletedOwner = dispatched.completedOwner
	result.RunDuplicate = dispatched.runDuplicate
	result.MarkedDuplicate = dispatched.markedDuplicate
	publishActivityAfterCommit(g.activityPub, &dispatched.activity)

	// The owner move signal goes out after the commit, so a gateway that
	// reads the ledger on the signal finds the new owner. The move needs
	// the envelope's cluster to equal the intent's cluster.
	if dispatched.adoptedOwner {
		g.logger.Info("the replacement pod of a controller with no cell role took over the run",
			"runID", env.RunID, "kind", env.Kind, "cellInstance", env.CellInstance)
		if perr := PublishOwnerMove(g.conn, env.Cluster, env.RunID); perr != nil {
			g.logger.Warn("publish owner move failed", "runID", env.RunID, "error", perr)
		}
	}

	actions := []*LedgerAction{dispatched.action}
	if dispatched.restoreCheck != nil {
		actions = append(actions, g.readRestoreAction(ctx, env, dispatched.restoreCheck))
	}
	for _, action := range actions {
		if action == nil || g.conn == nil {
			continue
		}
		if perr := PublishLedgerAction(g.conn, *action); perr != nil {
			g.logger.Error("publish ledger action failed", "kind", action.Kind, "error", perr)
		}
	}

	// The upstream fan-out (design.md D9) runs after the transaction that
	// recorded env has committed, in this same handler, never inside it:
	// it reads the grant evaluator over several queries and publishes on
	// the bus, and a lost publish must never roll runs back. It runs only
	// for the run's real terminal write, dispatch's own owner test.
	if dispatched.fanout != nil && g.fanoutEval != nil {
		deps := FanoutDeps{Pool: g.pool, Evaluator: g.fanoutEval, Conn: g.conn, Metrics: g.fanoutMetrics}
		if fanoutErr := RunUpstreamFanout(ctx, deps, *dispatched.fanout, time.Now().UTC(), g.logger); fanoutErr != nil {
			g.logger.Error("upstream fan-out round failed", "runID", env.RunID, "error", fanoutErr)
		}
	}

	// The dispatcher nudge runs after the commit, so the dispatcher never
	// leases a row the transaction has not made visible. A lost nudge
	// costs latency only: the dispatcher's own tick finds the row.
	if dispatched.webhookEnqueued && g.webhookNudge != nil {
		g.webhookNudge()
	}

	// The run-state cleanup runs after the commit, never inside it: a
	// lost object delete must never roll the record back. The hourly
	// backstop repairs a recorder that stops between the two.
	var stateErr error
	if dispatched.stateCleanup != "" && g.stateDeleter != nil {
		stateErr = deleteRunStateExceptScript(ctx, g.stateDeleter, dispatched.stateCleanup, dispatched.stateCleanupFiles)
		if stateErr != nil {
			g.logger.Error("delete run state failed", "runID", dispatched.stateCleanup, "error", stateErr)
		}
	}

	// A dropped run also loses its restart copy. The hourly backstop does
	// not read a live run, so a failed delete of a drop is an error of the
	// delivery. The repeated drop changes no record and deletes again.
	var dropErr error
	if dispatched.restartCopyCleanup != "" && g.stateDeleter != nil {
		copyErr := g.stateDeleter.DeletePrefix(ctx, blob.RestartSourcePrefix(dispatched.restartCopyCleanup))
		if err := errors.Join(stateErr, copyErr); err != nil {
			dropErr = fmt.Errorf("%w: %w", errDropObjectsLeft, err)
		}
	}

	// The superseded-object delete runs at the same place and for the
	// same reason. It is best effort: a failed delete leaves one object,
	// which the retention round's prefix delete removes with the run's record.
	if dispatched.stateKeyCleanup != "" && g.stateDeleter != nil {
		if delErr := g.stateDeleter.Delete(ctx, dispatched.stateKeyCleanup); delErr != nil {
			g.logger.Error("delete superseded run-state object failed",
				"runID", env.RunID, "key", dispatched.stateKeyCleanup, "error", delErr)
		}
	}

	// The live notification joins the other post-commit sites: it runs
	// after the commit, never inside it, and a lost publish never rolls a
	// record back.
	g.notify(env, result, nil)

	return result, dropErr
}

// dispatchResult is what dispatch reports for one write, beyond a plain
// error: a pending LedgerAction for run.started's duplicate backstop,
// for a run.completed write that was this run's real terminal write,
// the producer identity Apply feeds the fan-out round, for a
// run.started that described a superseded grant, the superseded fields
// Apply copies onto its ApplyResult, for a run.source write the
// guard refused, the refusal flag Apply copies onto its ApplyResult,
// and for a terminal run.completed write the fleet locks it released,
// which Apply copies onto its ApplyResult too.
type dispatchResult struct {
	action *LedgerAction

	// restoreCheck is the intent of an owner run.completed that carries a
	// result. Apply reads the restore_commit_status action for it after the
	// commit, and publishes that action after action, because one
	// completion can need both.
	restoreCheck *intentRow

	fanout *FanoutProducer

	// activity holds the activity rows of the terminal write. Apply publishes
	// them after the commit.
	activity activityOutbox

	// webhookEnqueued is set when a terminal write enqueued a completion
	// webhook delivery. Apply nudges the dispatcher after the commit.
	webhookEnqueued bool

	// stateCleanup names the run whose run-state objects Apply deletes
	// after the transaction commits. It is set on a run's real terminal
	// write, the same owner test the fan-out uses, on the recorder's own
	// cap refusal, and on a drop.
	stateCleanup string

	// stateCleanupFiles is the run's mesh file list, read inside the same
	// transaction that sets stateCleanup. The cleanup keeps the entry
	// RunScriptObjectKey selects and deletes every other entry by key. A
	// terminal write passes a non-nil list, empty for a NULL or
	// undecodable column. The run-state cap and a drop leave it nil, so the
	// cleanup deletes the whole prefix.
	stateCleanupFiles []runStateFile

	// stateKeyCleanup names one exact run-state object key Apply deletes
	// after the transaction commits. A run-state upsert that supersedes
	// another push sets it, and so does a refused push of an earlier owner, so the stored bytes of a run stay
	// equal to the bytes its record counts.
	stateKeyCleanup string

	// restartCopyCleanup names the run whose restart copy Apply deletes after
	// the transaction commits. Only a drop of the run state sets it.
	restartCopyCleanup string

	supersededStart    bool
	supersededReported int64
	supersededStored   int64
	supersededOwner    string

	// numberTakenFrom names the unstarted run whose grant a run.started
	// took. conflictRunID and conflictNumber name the started run that
	// holds the reported number on the null-number retry.
	numberTakenFrom string
	conflictRunID   string
	conflictNumber  int64

	// numberMismatch is true when a run.started reported a build number
	// other than its grant.
	numberMismatch   bool
	mismatchGranted  int64
	mismatchReported int64

	// refusedSource is true when a run.source write carried a seq below
	// the stored source_seq, so the merge changed no stored value. The
	// kind raises no ledger action either way.
	refusedSource bool

	// refusedInput is true when a run.input write carried a seq below the
	// stored inputs_seq, and when the run already holds a terminal
	// status, so the write changed no stored set.
	refusedInput bool

	// foreignSender is true when senderOwnsRun refused a running-build
	// fact, or senderOwnsCompletion refused a completion fact or a stored
	// run-state file, so dispatch wrote no fact of the sender.
	foreignSender bool

	// adoptedOwner is true when adoptReplacementPod moved the run to the
	// sender before the write.
	adoptedOwner bool

	// releasedFleetLocks names every fleet lock a terminal run.completed
	// write released, one entry per deleted row. Apply copies it onto
	// its ApplyResult, the same two-hop path supersededStart and
	// refusedSource already take.
	releasedFleetLocks []ReleasedFleetLock

	// completedOwner is true when a run.completed write was the run's real
	// terminal write. Apply copies it onto its ApplyResult.
	completedOwner bool

	// runDuplicate is true when a run.started or an owner run.completed
	// write left its own run DUPLICATE. markedDuplicate is the
	// notification of another run that the duplicate backstop marked.
	// Apply copies both onto its ApplyResult.
	runDuplicate    bool
	markedDuplicate *RunNotification
}

// applyOnce runs one attempt of env's write in its own transaction.
func (g *Ingester) applyOnce(ctx context.Context, runID uuid.UUID, env IngestEnvelope, nullBuildNumber, waitAnnounce bool) (dispatchResult, error) {
	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return dispatchResult{}, fmt.Errorf("begin ingest transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	intent, err := loadIntent(ctx, tx, runID)
	if err != nil {
		return dispatchResult{}, err
	}

	result, err := g.dispatch(ctx, tx, intent, env, nullBuildNumber, waitAnnounce)
	if err != nil {
		return dispatchResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return dispatchResult{}, fmt.Errorf("commit ingest transaction: %w", err)
	}
	return result, nil
}

// dispatch first lets the replacement pod of a controller with no cell
// role take over the run (adoptReplacementPod), then runs the write for
// env.Kind. Every owner rule of the write then reads the moved owner.
// With waitAnnounce true, an event that no move admitted and that can
// come from the unannounced replacement pod answers ErrAwaitingAnnounce
// and writes nothing (awaitsAnnounce).
func (g *Ingester) dispatch(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope, nullBuildNumber, waitAnnounce bool) (dispatchResult, error) {
	adopted, err := adoptReplacementPod(ctx, tx, intent, env)
	if err != nil {
		return dispatchResult{}, err
	}
	if !adopted && waitAnnounce {
		waits, err := awaitsAnnounce(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		if waits {
			return dispatchResult{}, ErrAwaitingAnnounce
		}
	}
	result, err := g.dispatchKind(ctx, tx, intent, env, nullBuildNumber)
	if err != nil {
		return dispatchResult{}, err
	}
	result.adoptedOwner = adopted
	return result, nil
}

// dispatchKind runs the write for env.Kind against tx. A running-build
// fact from a sender that does not own the run writes nothing. A
// completion fact from such a sender writes nothing on a cell run, and
// its run.log keeps only the gateway's facts. dispatchKind then answers
// foreignSender and no error, so the consumer acknowledges the message
// and never retries it.
func (g *Ingester) dispatchKind(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope, nullBuildNumber bool) (dispatchResult, error) {
	if runningFactKind(env.Kind) {
		owns, err := senderOwnsRun(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		if !owns || (env.Kind == KindRunProvenance && !senderIsNamedOwner(intent, env)) {
			return dispatchResult{foreignSender: true}, nil
		}
	}
	if completionFactKind(env.Kind) {
		owns, err := senderOwnsCompletion(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		if !owns {
			return dispatchResult{foreignSender: true}, nil
		}
	}
	switch env.Kind {
	case KindRunStarted:
		return applyRunStarted(ctx, tx, intent, env, nullBuildNumber)
	case KindRunStage:
		return dispatchResult{}, applyRunStage(ctx, tx, intent, env)
	case KindRunCompleted:
		owner, status, payload, releasedLocks, err := applyRunCompleted(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		if !owner {
			return dispatchResult{}, nil
		}
		files, filesErr := readRunStateFiles(ctx, tx, intent)
		if filesErr != nil {
			return dispatchResult{}, filesErr
		}
		res := dispatchResult{
			stateCleanup:       intent.runID.String(),
			stateCleanupFiles:  files,
			releasedFleetLocks: releasedLocks,
			completedOwner:     true,
			runDuplicate:       status == StatusDuplicate,
		}
		if payload.Result == nil {
			return res, nil
		}
		// A DUPLICATE run builds a revision that an older live run also
		// builds, and that run gives the revision's outcome. The
		// completion of a DUPLICATE run therefore writes no outcome
		// effect. The cleanup above and the source-gone status end still
		// run, because the run can hold its own locks, run state, and
		// pending commit status.
		if status != StatusDuplicate {
			if err := g.applyCompletionOutcome(ctx, tx, intent, env, payload, &res); err != nil {
				return dispatchResult{}, err
			}
		}
		if payload.SourceGone {
			action, err := sourceGoneEndStatus(ctx, tx, intent, *payload.Result)
			if err != nil {
				return dispatchResult{}, err
			}
			res.action = action
		}
		// The check also runs for a DUPLICATE run, because its own aborted
		// status can land after the result of the run that owns the
		// revision. Apply runs it after the commit, so its read can never
		// fail or delay the completion.
		res.restoreCheck = intent
		return res, nil
	case KindRunTests:
		return dispatchResult{}, applyRunTests(ctx, tx, intent, env)
	case KindRunQuality:
		return dispatchResult{}, applyRunQuality(ctx, tx, intent, env)
	case KindRunArtifacts:
		return dispatchResult{}, applyRunArtifacts(ctx, tx, intent, env)
	case KindRunChanges:
		return dispatchResult{}, applyRunChanges(ctx, tx, intent, env)
	case KindRunLog:
		owned, ok, err := ownedRunLog(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		if !ok {
			return dispatchResult{foreignSender: true}, nil
		}
		return dispatchResult{}, applyRunLog(ctx, tx, intent, owned)
	case KindRunHeartbeat:
		return dispatchResult{}, applyRunHeartbeat(ctx, tx, intent, env, g.logger)
	case KindRunSource:
		refused, err := applyRunSource(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		return dispatchResult{refusedSource: refused}, nil
	case KindRunInput:
		refused, err := applyRunInput(ctx, tx, intent, env)
		if err != nil {
			return dispatchResult{}, err
		}
		return dispatchResult{refusedInput: refused}, nil
	case KindRunProvenance:
		return dispatchResult{}, applyRunProvenance(ctx, tx, intent, env)
	case KindRunState:
		return applyRunState(ctx, tx, intent, env)
	default:
		return dispatchResult{}, fmt.Errorf("%w: %s", ErrUnknownKind, env.Kind)
	}
}

// applyCompletionOutcome writes the outcome effects of one owner
// run.completed that carries a result: the fan-out claim, the completion
// webhook row, and the build.failed activity row. It writes them in the
// terminal write's own transaction, so a rolled-back completion writes
// none of them. The caller checks payload.Result first.
func (g *Ingester) applyCompletionOutcome(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope,
	payload RunCompletedPayload, res *dispatchResult) error {
	// The fan-out round is the one part of the terminal path that is not
	// idempotent, so it runs behind its own at-most-once claim.
	claimed, err := claimFanoutRound(ctx, tx, intent.createdAt, intent.runID)
	if err != nil {
		return err
	}
	if claimed {
		res.fanout = &FanoutProducer{
			Cluster: intent.cluster,
			Tenant:  intent.tenant,
			JobPath: intent.jobPath,
			RunID:   intent.runID.String(),
			Result:  *payload.Result,
		}
	}
	enqueued, err := enqueueWebhookDelivery(ctx, tx, intent, payload, g.webhookDashboardURL)
	if err != nil {
		return err
	}
	res.webhookEnqueued = enqueued
	if isBuildFailure(*payload.Result) {
		return g.insertSenderActivity(ctx, tx, buildFailedEvent(intent, payload, env), &res.activity)
	}
	return nil
}

// insertSenderActivity writes the activity row of an ingested event whose time
// comes from the sender. It writes no row for a time older than the activity
// retention, or in a month after the ones that EnsurePartitions makes. So a wrong
// clock makes no partition that the retention round does not make itself.
func (g *Ingester) insertSenderActivity(ctx context.Context, tx pgx.Tx, e activity.Event, out *activityOutbox) error {
	now := time.Now().UTC()
	expired := g.activityRetention > 0 && now.Sub(e.Timestamp) > g.activityRetention
	if expired || !e.Timestamp.Before(partitionWindowEnd(now)) {
		g.logger.Warn("activity event with a time outside the activity window not stored",
			"type", e.Type, "tenant", e.Tenant, "itemPath", e.ItemPath, "timestamp", e.Timestamp)
		return nil
	}
	return insertActivityForPublish(ctx, tx, e, out)
}

// readRunStateFiles reads the run's mesh file list inside tx for the
// terminal cleanup. A missing row, a NULL column, and an undecodable list
// all answer an empty non-nil slice, so the cleanup deletes the whole
// prefix and never reads the list as the run-state cap's nil.
func readRunStateFiles(ctx context.Context, tx pgx.Tx, intent *intentRow) ([]runStateFile, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `
		SELECT payload->'mesh'->'files' FROM varroa.runs WHERE run_id = $1 AND created_at = $2
	`, intent.runID, intent.createdAt).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return []runStateFile{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read run-state file list: %w", err)
	}
	return runStateFilesOrEmpty(raw), nil
}
