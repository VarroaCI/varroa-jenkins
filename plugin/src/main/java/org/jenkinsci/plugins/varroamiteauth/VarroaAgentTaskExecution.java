package org.jenkinsci.plugins.varroamiteauth;

import com.google.common.util.concurrent.FutureCallback;
import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.ListenableFuture;

import hudson.AbortException;
import hudson.model.Computer;
import hudson.model.Result;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.io.IOException;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.ThreadLocalRandom;
import java.util.concurrent.TimeUnit;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.model.CauseOfInterruption;
import jenkins.util.Timer;

import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.Kind;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.Purpose;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.TaskKey;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.TaskReply;
import org.jenkinsci.plugins.workflow.cps.CpsFlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowDurabilityHint;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.FlowInterruptedException;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepExecution;

/**
 * One call of the agent task step. The call has a random step id, which the saved program holds before
 * the first request leaves Jenkins. So a build that resumes, on this cell or on another one, continues
 * the same task run and never starts a second one.
 *
 * <p>A join is such an execution too. It has the key of its handle, an id of its own, and its own
 * checkpoint, and its first request is a status that names the join. {@link #start} only writes the wait
 * entry on the CPS thread, so {@code join()} suspends the script and blocks nothing.
 *
 * <p>The step blocks no thread while it waits. The Timer pool holds 10 threads for all of Jenkins, so it
 * only starts work. Each HTTP call runs on {@link Computer#threadPoolForRemoting}.
 *
 * <p>A waited start whose task cannot run now makes a new attempt after some time. Each attempt has the
 * step id of the call and a key, a checkpoint, and a limit of its own, and it uses the code of the first one.
 *
 * <p>Each callback names the phase and the attempt for which it was made, and it does nothing after
 * either changed. The monitor of the execution orders the callbacks. No thread holds it during a call of
 * the recorder or a save of the program.
 */
final class VarroaAgentTaskExecution extends StepExecution implements TaskExecution {

    private static final long serialVersionUID = 1L;

    private static final Logger LOGGER = Logger.getLogger(VarroaAgentTaskExecution.class.getName());

    private static final String RECORD = "the save of the build record";
    private static final String SAVE = "the save of the program";
    private static final String CHECKPOINT = "the checkpoint of the stored state";
    private static final String REQUEST = "the admission of the start";
    private static final String JOIN_REQUEST = "the answer of the join";

    /** What the step does now. The saved program holds it. */
    enum Phase {
        /** Saves the program, takes a checkpoint, and sends the start or the join until the recorder answers it. */
        STARTING,
        /** The recorder holds the reservation. The step polls until it has a task run. */
        ADMITTED,
        /**
         * The reservation has a task run. The step polls until that run ends. After a skipped run, it waits
         * here for the time of the next attempt.
         */
        LINKED,
        /** The step was stopped. It sends the cancel until the recorder answers it. */
        CANCELLING
    }

    /** The facts that permit the removal of the wait entry. With none of them, the entry stays. */
    private enum EntryFact {
        /** The step returns its handle, or it fails on the end state of its task run. With no wait, that run can go on. */
        RUN_ENDED,
        /** The recorder refused the step or failed its admission. */
        REFUSED,
        /** The recorder answered the cancel. */
        CANCEL_ANSWERED,
        /** No request for the key ever left Jenkins. */
        NO_REQUEST
    }

    private final String task;
    private final LinkedHashMap<String, String> inputs;
    private final boolean propagate;
    /** {@code true} for a start with {@code wait: false}. A program of an earlier version has no such field and waits. */
    private final boolean noWait;
    /** The id of a join, or null for a start. A program of an earlier version holds a start. */
    private final String joinId;

    /** The key of the present attempt. It changes only in {@link #nextAttempt}. */
    private volatile TaskKey key;
    private String stageId = "";
    private volatile Phase phase = Phase.STARTING;
    private volatile RunStatePusher.Checkpoint checkpoint;
    private volatile long deadlineMillis;
    /** The time of the next attempt, or 0 while no attempt is due. A program of an earlier version has 0. */
    private volatile long nextAttemptMillis;
    /** The name of the result of the interruption, for a resume. The program holds no exception and no cause. */
    private String stopResult;
    /** The id of the user who made the interruption, for a resume. */
    private String stopUser;

    /** {@code true} in the process that ran {@link #start}. A restored copy can be older than a request. */
    private transient boolean firstProcess;
    /** The step id and the attempt of the handle of a join, for {@link #start}. */
    private transient TaskKey handle;
    /** {@code true} after a request for the present key. */
    private transient boolean requestSent;
    /** {@code true} after a resume that did not find its build. */
    private transient boolean resumeFailed;
    private transient boolean finished;
    /** {@code true} while {@link #nextAttempt} saves the build record. */
    private transient boolean savesEntry;
    /** {@code true} when the step ended during that save, and the entry must go after it. */
    private transient boolean removeAfterSave;
    private transient boolean cancelling;
    private transient Throwable stopCause;
    private transient String operation;
    private transient String lastAnswer;
    private transient long phaseSinceNanos;
    private transient long notReadySinceNanos;
    private transient boolean notReady;
    private transient String shownState;
    private transient volatile Run<?, ?> run;

    private VarroaAgentTaskExecution(StepContext context, String task, Map<String, String> inputs, boolean wait,
            boolean propagate, String joinId) {
        super(context);
        this.task = task;
        this.inputs = new LinkedHashMap<>(inputs);
        this.noWait = !wait;
        this.propagate = propagate;
        this.joinId = joinId;
    }

    /** The execution of a start. */
    static VarroaAgentTaskExecution start(StepContext context, String task, Map<String, String> inputs, boolean wait,
            boolean propagate) {
        return new VarroaAgentTaskExecution(context, task, inputs, wait, propagate, null);
    }

    /** The execution of a join of the handle with {@code stepId} and {@code attempt}. */
    static VarroaAgentTaskExecution join(StepContext context, String stepId, int attempt) {
        VarroaAgentTaskExecution join =
                new VarroaAgentTaskExecution(context, "", Map.of(), true, true, UUID.randomUUID().toString());
        join.handle = new TaskKey("", "", stepId, attempt);
        return join;
    }

    @Override
    public String taskStepId() {
        return key == null ? "" : entry().executionId;
    }

    private Purpose purpose() {
        return joinId != null ? Purpose.JOIN
                : VarroaTaskArguments.isQualified(task) ? Purpose.START_QUALIFIED
                : noWait ? Purpose.START_NO_WAIT : Purpose.START;
    }

    private String verb() {
        return joinId == null ? "start" : "join";
    }

    // ---- The start ----

    @Override
    public boolean start() throws Exception {
        Run<?, ?> build = build();
        String runId = VarroaRunRecorder.runIdOf(build);
        if (runId.isEmpty()) {
            throw VarroaTaskArguments.refused(
                    "this build has no run id. Only a build that Varroa claimed can " + verb() + " an agent task");
        }
        FlowDurabilityHint level = getContext().get(FlowExecution.class).getDurabilityHint();
        if (level != FlowDurabilityHint.MAX_SURVIVABILITY) {
            throw VarroaTaskArguments.refused("the durability level of this build is " + level
                    + ". Set the durability level of the job to MAX_SURVIVABILITY");
        }
        String jobPath = build.getParent().getFullName();
        key = joinId == null ? new TaskKey(jobPath, runId, UUID.randomUUID().toString(), 1)
                : new TaskKey(jobPath, runId, handle.stepId, handle.attempt);
        stageId = VarroaTaskOps.stageId(getContext().get(FlowNode.class));
        VarroaTaskWaitAction.add(build, entry());
        synchronized (this) {
            firstProcess = true;
        }
        beginAttempt();
        return false;
    }

    /** The order of the first attempt after its wait entry: the save of the program, the checkpoint, and the request. */
    private void beginAttempt() {
        int attempt = key.attempt;
        beginStart(SAVE);
        afterSave(attempt, () -> takeCheckpoint(attempt));
    }

    /**
     * Begins the 2 minutes around the save, the checkpoint, and the request. A resume begins them
     * again: a restart or a move can take longer, and the step must send its start at least one time.
     */
    private void beginStart(String first) {
        int attempt = key.attempt;
        synchronized (this) {
            operation = first;
            phaseSinceNanos = System.nanoTime();
            deadlineMillis = System.currentTimeMillis() + VarroaPollPolicy.TASK_LIMIT_MILLIS;
        }
        later(() -> onDeadline(attempt), deadlineMillis - System.currentTimeMillis());
    }

    /** Saves the program, and runs {@code next} after that save. The CPS thread does the save, so nothing waits here. */
    private void afterSave(int attempt, Runnable next) {
        ListenableFuture<Void> save;
        try {
            save = getContext().saveState();
        } catch (RuntimeException e) {
            save = Futures.immediateFailedFuture(e);
        }
        Futures.addCallback(save, new FutureCallback<Void>() {
            @Override
            public void onSuccess(Void done) {
                guarded(next);
            }

            @Override
            public void onFailure(Throwable t) {
                AbortException failure = VarroaTaskArguments.refused("the save of the program failed: " + t);
                failure.initCause(t);
                failStart(attempt, failure);
            }
        }, Timer.get());
    }

    private void takeCheckpoint(int attempt) {
        synchronized (this) {
            if (!current(Phase.STARTING, attempt)) {
                return;
            }
            operation = CHECKPOINT;
        }
        RunStatePusher.Checkpoint taken;
        try {
            taken = RunStatePusher.checkpoint(run, key.runId, getContext().get(FlowExecution.class));
        } catch (IOException | InterruptedException e) {
            LOGGER.log(Level.FINE, "varroaAgentTask: the program of the build is gone", e);
            return;
        }
        if (taken.refused != null) {
            failStart(attempt, VarroaTaskArguments.refused(checkpointText(taken.refused)));
            return;
        }
        synchronized (this) {
            if (!current(Phase.STARTING, attempt)) {
                return;
            }
            checkpoint = taken;
        }
        afterSave(attempt, () -> sendStart(attempt));
    }

    private void sendStart(int attempt) {
        call(() -> {
            RunStatePusher.Checkpoint sent;
            TaskKey asked;
            synchronized (this) {
                if (!current(Phase.STARTING, attempt)) {
                    return;
                }
                requestSent = true;
                operation = joinId == null ? REQUEST : JOIN_REQUEST;
                sent = checkpoint;
                asked = key;
            }
            onStartReply(attempt, joinId == null
                    ? VarroaTaskOps.start(asked, sent, task, inputs, !noWait, stageId)
                    : VarroaTaskOps.join(asked, joinId, sent));
        });
    }

    private void onStartReply(int attempt, TaskReply reply) {
        synchronized (this) {
            if (!current(Phase.STARTING, attempt)) {
                return;
            }
            lastAnswer = reply.describe();
        }
        switch (reply.kind) {
            case ANSWER:
                onAdmission(Phase.STARTING, attempt, reply);
                return;
            case RETRY:
            case NO_ANSWER:
                later(() -> sendStart(attempt), nextDelay());
                return;
            default:
                failOnRefusal(Phase.STARTING, attempt, reply);
        }
    }

    private void onDeadline(int attempt) {
        String text;
        synchronized (this) {
            if (!current(Phase.STARTING, attempt)) {
                return;
            }
            text = "the " + verb() + " did not end in " + VarroaPollPolicy.TASK_LIMIT_MILLIS / 1000
                    + " seconds. The step waited for " + operation + (lastAnswer == null ? "" : ", and the last answer is " + lastAnswer);
        }
        String stopped = RunStatePusher.stopCauseOf(run, key.runId);
        failStart(attempt, VarroaTaskArguments.refused(
                stopped.isEmpty() ? text : text + ". " + checkpointText(stopped)));
    }

    /** Fails a start that has no answer. Only a start with proof that no request left Jenkins removes its entry. */
    private void failStart(int attempt, Throwable cause) {
        EntryFact fact;
        synchronized (this) {
            if (!claim(Phase.STARTING, attempt)) {
                return;
            }
            fact = firstProcess && !requestSent ? EntryFact.NO_REQUEST : null;
        }
        end(fact, () -> getContext().onFailure(cause));
    }

    private static String checkpointText(String cause) {
        switch (cause) {
            case RunStatePusher.CAUSE_STATE_DROPPED:
                return "Varroa dropped the stored state of this build (state-dropped), because the build read a value"
                        + " of the secrets engine. Start the task before that read, or in another build";
            case RunStatePusher.REASON_STATE_CAP:
                return "Varroa does not store the state of this build (state-cap), because the state is too large."
                        + " Make the state of the build smaller";
            case RunStatePusher.REASON_FOREIGN_RUN:
                return "Varroa does not store the state of this build (foreign-run), because another cell owns the run";
            case RunStatePusher.CAUSE_DURABILITY:
                return "Varroa does not store the state of this build (durability)."
                        + " Set the durability level of the job to MAX_SURVIVABILITY";
            default:
                return "this controller does not store the state of its builds (" + cause
                        + "). Run the job on a cell with the record store";
        }
    }

    // ---- The wait ----

    /** Acts on an answer that holds the row of the step. */
    private void onAdmission(Phase from, int attempt, TaskReply reply) {
        String admission = reply.get("admission");
        if ("pending".equals(admission)) {
            enter(from, attempt, Phase.ADMITTED);
            return;
        }
        if (!"accepted".equals(admission)) {
            fail(from, attempt, EntryFact.REFUSED,
                    VarroaTaskArguments.refused(trimmed(VarroaTaskOps.admissionText(reply, purpose()))));
            return;
        }
        String state = reply.get("state");
        // A start with no wait returns the handle of each task run that started, and a skipped one did not start.
        if (noWait && !VarroaTaskOps.STATE_SKIPPED.equals(state)) {
            finish(from, attempt, reply);
            return;
        }
        if (!VarroaTaskOps.hasEnded(state)) {
            if (enter(from, attempt, Phase.LINKED)) {
                show(reply);
            }
            return;
        }
        if (joinId == null && !noWait && VarroaTaskOps.isBusy(reply) && awaitNextAttempt(from, attempt, reply)) {
            return;
        }
        if (!propagate || VarroaTaskOps.STATE_COMPLETED.equals(state)) {
            finish(from, attempt, reply);
            return;
        }
        String text = VarroaTaskOps.endText(taskName(reply), reply);
        fail(from, attempt, EntryFact.RUN_ENDED, VarroaTaskOps.STATE_CANCELLED.equals(state)
                ? aborted(text) : VarroaTaskArguments.refused(trimmed(text)));
    }

    /**
     * Waits for the time of the next attempt after a skipped start, and answers {@code false} after the last
     * one. The saved time decides, so a resume in this wait continues it.
     */
    private boolean awaitNextAttempt(Phase from, int attempt, TaskReply reply) {
        String skipped = "attempt " + attempt + " of " + VarroaPollPolicy.TASK_ATTEMPTS + " of the task " + task
                + " did not start (skip reason " + reply.get("skip_reason") + "). ";
        if (attempt >= VarroaPollPolicy.TASK_ATTEMPTS) {
            print(skipped + "The step makes no new attempt");
            return false;
        }
        long delay;
        synchronized (this) {
            if (!current(from, attempt)) {
                return true;
            }
            // The limit of a start ends only the phase STARTING.
            phase = Phase.LINKED;
            long now = System.currentTimeMillis();
            if (nextAttemptMillis == 0L) {
                nextAttemptMillis = now + VarroaPollPolicy.taskAttemptMillis();
            }
            // The clock of another cell, or a clock that steps, gives a delay of at most one interval.
            delay = Math.max(0L, Math.min(nextAttemptMillis - now, VarroaPollPolicy.taskAttemptMillis()));
        }
        getContext().saveState();
        print(skipped + "The next attempt is in " + TimeUnit.MILLISECONDS.toSeconds(delay + 999L) + " seconds");
        later(() -> call(() -> nextAttempt(attempt)), delay);
        return true;
    }

    /**
     * Makes the attempt after {@code attempt}. The limit of the start begins before the save of the build
     * record, and no thread holds the monitor for that save. So a stop and the limit end the step while the
     * save stalls. The build record names the attempt before the checkpoint does.
     */
    private void nextAttempt(int attempt) {
        if (stoppedWithBuild(Phase.LINKED, attempt)) {
            return;
        }
        TaskKey next;
        synchronized (this) {
            if (!current(Phase.LINKED, attempt)) {
                return;
            }
            next = key.next();
            checkpoint = null;
            nextAttemptMillis = 0L;
            requestSent = false;
            lastAnswer = null;
            savesEntry = true;
            // Another branch can save the program here. The phase changes first, so that program repeats
            // the start of the earlier attempt and never polls for a start that nobody sent.
            phase = Phase.STARTING;
            key = next;
        }
        beginStart(RECORD);
        IOException failure = null;
        try {
            VarroaTaskWaitAction.makeEqual(run, entryOf(next));
        } catch (IOException e) {
            failure = e;
        } finally {
            entrySaved();
        }
        if (failure != null) {
            failStart(next.attempt, recordNotSaved(failure));
            return;
        }
        synchronized (this) {
            if (!current(Phase.STARTING, next.attempt)) {
                return;
            }
            operation = SAVE;
        }
        afterSave(next.attempt, () -> takeCheckpoint(next.attempt));
    }

    /**
     * Stops the step when Jenkins interrupted the build and the saved program does not know it. The build record
     * can be newer than the program after a crash or a move. Jenkins then ends each step by force some seconds
     * after the load, and a new attempt would start a task run for those seconds.
     *
     * <p>The build record holds two results. The one of the flow execution changes only at an interruption or at
     * the end of the program. The script changes only the one of the build, so that one says nothing here.
     */
    private boolean stoppedWithBuild(Phase in, int attempt) {
        FlowExecution flow;
        try {
            flow = getContext().get(FlowExecution.class);
        } catch (IOException | InterruptedException e) {
            LOGGER.log(Level.FINE, "varroaAgentTask: the program of the build is gone", e);
            return false;
        }
        Result result = flow instanceof CpsFlowExecution ? ((CpsFlowExecution) flow).getResult() : null;
        if (result == null || !result.isWorseThan(Result.SUCCESS)) {
            return false;
        }
        synchronized (this) {
            if (!current(in, attempt)) {
                return true;
            }
        }
        try {
            stop(new FlowInterruptedException(result, true));
        } catch (Exception e) {
            LOGGER.log(Level.WARNING, "varroaAgentTask: could not stop a step in " + run, e);
        }
        return true;
    }

    /** Ends the save of the entry of a new attempt, and removes the entry when the step ended during that save. */
    private void entrySaved() {
        boolean remove;
        synchronized (this) {
            savesEntry = false;
            remove = removeAfterSave;
        }
        if (remove) {
            removeEntry();
        }
    }

    private static AbortException recordNotSaved(IOException e) {
        return VarroaTaskArguments.refused("the save of the build record failed: " + e.getMessage());
    }

    /** Returns the handle of {@code reply}. */
    private void finish(Phase from, int attempt, TaskReply reply) {
        Map<String, Object> handle = VarroaTaskOps.handleMap(key, reply);
        if (claim(from, attempt)) {
            end(EntryFact.RUN_ENDED, () -> {
                if (noWait) {
                    show(reply);
                }
                getContext().onSuccess(handle);
            });
        }
    }

    /** A join has only the handle, so the recorder names its task. */
    private String taskName(TaskReply reply) {
        return joinId == null ? task : reply.get("task");
    }

    /** Moves to a phase that polls, and schedules the next poll. A stop in between wins. */
    private boolean enter(Phase from, int attempt, Phase next) {
        synchronized (this) {
            if (!current(from, attempt)) {
                return false;
            }
            if (from != next) {
                phase = next;
                phaseSinceNanos = System.nanoTime();
            }
        }
        if (from != next) {
            getContext().saveState();
        }
        later(() -> poll(next, attempt), nextDelay());
        return true;
    }

    private void poll(Phase in, int attempt) {
        call(() -> {
            synchronized (this) {
                if (!current(in, attempt)) {
                    return;
                }
            }
            // Each poll of a join names it. An effective join needs no checkpoint, so an old one does no harm.
            onStatusReply(in, attempt, joinId == null ? VarroaTaskOps.status(key)
                    : VarroaTaskOps.join(key, joinId, checkpoint));
        });
    }

    private void onStatusReply(Phase in, int attempt, TaskReply reply) {
        boolean expired;
        synchronized (this) {
            if (!current(in, attempt)) {
                return;
            }
            boolean again = reply.kind == Kind.RETRY && VarroaTaskOps.REASON_NOT_READY.equals(reply.reason);
            if (again && !notReady) {
                notReadySinceNanos = System.nanoTime();
            }
            notReady = again;
            expired = again && millisSince(notReadySinceNanos) >= VarroaPollPolicy.TASK_LIMIT_MILLIS;
        }
        if (expired) {
            // The task run can still have this build as its waiter, so the entry stays.
            fail(in, attempt, null, VarroaTaskArguments.refused("the recorder answered " + reply.describe() + " for "
                    + VarroaPollPolicy.TASK_LIMIT_MILLIS / 1000 + " seconds. Start the build again"));
            return;
        }
        switch (reply.kind) {
            case ANSWER:
                onAdmission(in, attempt, reply);
                return;
            case RETRY:
            case NO_ANSWER:
                later(() -> poll(in, attempt), nextDelay());
                return;
            default:
                failOnRefusal(in, attempt, reply);
        }
    }

    /** A refusal is a fact of the recorder. A fault such as {@code INTERNAL} is none, so its entry stays. */
    private void failOnRefusal(Phase in, int attempt, TaskReply reply) {
        String text = VarroaTaskOps.refusalText(run, reply, purpose());
        fail(in, attempt, reply.isRefusal() ? EntryFact.REFUSED : null,
                VarroaTaskOps.REASON_RUN_ENDED.equals(reply.reason)
                        ? aborted("Varroa ended the run of this build: " + text)
                        : VarroaTaskArguments.refused(trimmed(text)));
    }

    // ---- The stop ----

    @Override
    public void stop(Throwable cause) throws Exception {
        boolean first;
        synchronized (this) {
            if (finished || key == null) {
                return;
            }
            if (stopCause == null && stopResult == null) {
                stopCause = cause;
                saveInterruption(cause);
            }
            phase = Phase.CANCELLING;
        }
        try {
            build();
        } catch (IOException | InterruptedException | RuntimeException e) {
            synchronized (this) {
                if (resumeFailed && !finished) {
                    // No resume comes any more, so Jenkins ends the step, and VarroaTaskWaitWork cancels its entry.
                    throw e;
                }
            }
            // Jenkins ends the step at an exception of this method. The phase stays, so onResume() acts on it.
            LOGGER.log(Level.WARNING, "varroaAgentTask: the build of a stopped step is not loaded yet", e);
            return;
        }
        synchronized (this) {
            first = !cancelling;
            cancelling = true;
            if (first) {
                // A new cadence: the delay after a long wait is as long as the time that Jenkins gives a stop.
                phaseSinceNanos = System.nanoTime();
            }
        }
        try {
            getContext().saveState();
        } catch (RuntimeException e) {
            // Jenkins ends the step at an exception of this method, and only the answer of the cancel may do that.
            LOGGER.log(Level.WARNING, "varroaAgentTask: could not save the stop of a step in " + run, e);
        } finally {
            if (first) {
                sendCancel();
            }
        }
    }

    /** Keeps the plain values of an interruption in the saved program. The caller holds the monitor. */
    private void saveInterruption(Throwable cause) {
        if (!(cause instanceof FlowInterruptedException)) {
            return;
        }
        FlowInterruptedException interruption = (FlowInterruptedException) cause;
        stopResult = interruption.getResult().toString();
        for (CauseOfInterruption one : interruption.getCauses()) {
            if (one instanceof CauseOfInterruption.UserInterruption) {
                stopUser = ((CauseOfInterruption.UserInterruption) one).getUserId();
            }
        }
    }

    /** The cause of the stop. After a restart, this method builds it from the saved values. */
    private synchronized Throwable interruption() {
        if (stopCause != null) {
            return stopCause;
        }
        // Jenkins refuses a null name, and it answers FAILURE for an unknown one.
        String name = stopResult == null ? "" : stopResult;
        Result result = Result.fromString(name);
        if (!result.toString().equals(name)) {
            result = Result.ABORTED;
        }
        return stopUser == null ? new FlowInterruptedException(result, true)
                : new FlowInterruptedException(result, true, new CauseOfInterruption.UserInterruption(stopUser));
    }

    private void sendCancel() {
        call(() -> {
            synchronized (this) {
                if (!current(Phase.CANCELLING, key.attempt)) {
                    return;
                }
            }
            TaskReply reply = VarroaTaskOps.cancel(key, joinId);
            if (!VarroaTaskOps.endsCancel(reply)) {
                armCancel();
                return;
            }
            if (!claim(Phase.CANCELLING, key.attempt)) {
                return;
            }
            end(EntryFact.CANCEL_ANSWERED, () -> {
                if (reply.kind != Kind.ANSWER) {
                    print(VarroaTaskOps.refusalText(run, reply));
                }
                getContext().onFailure(interruption());
            });
        });
    }

    /**
     * Sends the cancel again while this execution is the step of its build. After Jenkins ended the step
     * by force, the entry has no live execution, and {@link VarroaTaskWaitWork} has the duty.
     */
    private void repeatCancel() {
        FlowExecution flow = VarroaTaskWaitWork.executionOf(run);
        if (flow == null) {
            armCancel();
            return;
        }
        Futures.addCallback(flow.getCurrentExecutions(false), new FutureCallback<List<StepExecution>>() {
            @Override
            public void onSuccess(List<StepExecution> live) {
                if (live.contains(VarroaAgentTaskExecution.this)) {
                    sendCancel();
                }
            }

            @Override
            public void onFailure(Throwable t) {
                LOGGER.log(Level.FINE, "varroaAgentTask: could not read the steps of the build", t);
                armCancel();
            }
        }, Timer.get());
    }

    /** Schedules the next cancel while the build runs and no answer ended the step. */
    private void armCancel() {
        synchronized (this) {
            if (!current(Phase.CANCELLING, key.attempt)) {
                return;
            }
        }
        later(this::repeatCancel, nextDelay());
    }

    // ---- The resume ----

    @Override
    public void onResume() {
        // The first attempt keeps its rule: a resume sends it again.
        if (joinId == null && phase == Phase.STARTING && key.attempt > 1 && stoppedWithBuild(Phase.STARTING, key.attempt)) {
            return;
        }
        Phase saved;
        synchronized (this) {
            try {
                if (finished || !build().isBuilding()) {
                    return;
                }
            } catch (IOException | InterruptedException e) {
                resumeFailed = true;
                LOGGER.log(Level.WARNING, "varroaAgentTask: the build of a restored step is gone", e);
                if (claim(Phase.CANCELLING, key.attempt)) {
                    // A stop came first, and nothing else ends its step. The entry stays for VarroaTaskWaitWork.
                    later(() -> end(null, () -> getContext().onFailure(interruption())), 0L);
                }
                return;
            }
            saved = phase;
            try {
                VarroaTaskWaitAction.makeEqual(run, entry());
            } catch (IOException e) {
                LOGGER.log(Level.WARNING, "varroaAgentTask: could not save the build record of " + run, e);
                if (saved == Phase.STARTING) {
                    // The checkpoint of a start names a push that holds the entry.
                    later(() -> failStart(key.attempt, recordNotSaved(e)), 0L);
                    return;
                }
            }
            phaseSinceNanos = System.nanoTime();
        }
        switch (saved) {
            case STARTING:
                beginStart(CHECKPOINT);
                if (checkpoint != null && checkpoint.epoch == RunStatePusher.pusherEpoch()) {
                    sendStart(key.attempt);
                } else {
                    later(() -> takeCheckpoint(key.attempt), 0L);
                }
                return;
            case CANCELLING:
                synchronized (this) {
                    if (cancelling) {
                        return;
                    }
                    cancelling = true;
                }
                sendCancel();
                return;
            default:
                poll(saved, key.attempt);
        }
    }

    // ---- The end ----

    /**
     * {@code true} while this execution waits in {@code in} for {@code attempt} and its build runs. A build that a
     * restored execution did not find counts as running. The caller holds the monitor.
     */
    private boolean current(Phase in, int attempt) {
        return !finished && phase == in && key.attempt == attempt && (run == null || run.isBuilding());
    }

    private void fail(Phase in, int attempt, EntryFact fact, Throwable cause) {
        if (claim(in, attempt)) {
            end(fact, () -> getContext().onFailure(cause));
        }
    }

    /** Claims the one outcome of the step. A caller that gets {@code true} must call {@link #end}. */
    private synchronized boolean claim(Phase in, int attempt) {
        if (!current(in, attempt)) {
            return false;
        }
        finished = true;
        return true;
    }

    /**
     * Completes the context after a claim, and is the one method that decides on the wait entry. The entry
     * goes before the context completes, so {@link VarroaTaskWaitWork} never sees an entry of a step that
     * ended in order. A null {@code fact} keeps the entry, and that work then cancels the key. A stalled save
     * of a new attempt holds the build record, so the step then ends first and {@link #entrySaved} removes the entry.
     */
    private void end(EntryFact fact, Runnable outcome) {
        try {
            if (fact != null && !removesAfterSave()) {
                removeEntry();
            }
        } finally {
            // No other callback can end a claimed step, so the outcome comes also when an Error passes here.
            outcome.run();
        }
    }

    /** Leaves the removal of the entry to {@link #entrySaved} while the save of that entry runs. */
    private synchronized boolean removesAfterSave() {
        removeAfterSave = savesEntry;
        return savesEntry;
    }

    private void removeEntry() {
        try {
            VarroaTaskWaitAction.remove(run, entry().executionId);
        } catch (IOException | RuntimeException e) {
            LOGGER.log(Level.WARNING, "varroaAgentTask: could not save the build record of " + run, e);
        }
    }

    private VarroaTaskWaitAction.Entry entry() {
        return entryOf(key);
    }

    private VarroaTaskWaitAction.Entry entryOf(TaskKey of) {
        return new VarroaTaskWaitAction.Entry(of.stepId, of.attempt, joinId == null ? of.stepId : joinId);
    }

    private Run<?, ?> build() throws IOException, InterruptedException {
        Run<?, ?> known = run;
        if (known == null) {
            known = getContext().get(Run.class);
            run = known;
        }
        return known;
    }

    private static FlowInterruptedException aborted(String text) {
        return new FlowInterruptedException(Result.ABORTED, true, new TaskEnded(text));
    }

    /** The refusal text adds the last period itself. */
    private static String trimmed(String text) {
        return text.endsWith(".") ? text.substring(0, text.length() - 1) : text;
    }

    /** Writes each new state of the task run to the build log. The line holds no input and no result. */
    private void show(TaskReply reply) {
        String state = reply.get("state");
        synchronized (this) {
            if (state.equals(shownState)) {
                return;
            }
            shownState = state;
        }
        String url = reply.get("url");
        print("the task run " + reply.get("task_run") + " of the task " + taskName(reply) + " is " + state
                + (url.isEmpty() ? "" : ". " + url));
    }

    private void print(String text) {
        try {
            getContext().get(TaskListener.class).getLogger().println("varroaAgentTask: " + text);
        } catch (IOException | InterruptedException | RuntimeException e) {
            LOGGER.log(Level.FINE, "varroaAgentTask: the log of the build is closed", e);
        }
    }

    private long nextDelay() {
        long elapsed;
        synchronized (this) {
            elapsed = millisSince(phaseSinceNanos);
        }
        return VarroaPollPolicy.nextTaskDelayMillis(elapsed, ThreadLocalRandom.current());
    }

    private static long millisSince(long nanos) {
        return TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - nanos);
    }

    private void later(Runnable work, long delayMillis) {
        Timer.get().schedule(() -> guarded(work), delayMillis, TimeUnit.MILLISECONDS);
    }

    /** Runs a call of the recorder. The pool has no thread limit, and a step uses at most one thread of it. */
    private void call(Runnable work) {
        Computer.threadPoolForRemoting.execute(() -> guarded(work));
    }

    /**
     * Runs one callback. A pool only logs an exception, and the step would then wait for ever. So the step
     * fails and keeps its entry, for {@link VarroaTaskWaitWork}. A stopped step tries its cancel again. An
     * {@link Error} passes, because the state of the process is then not known.
     */
    private void guarded(Runnable work) {
        try {
            work.run();
        } catch (RuntimeException e) {
            LOGGER.log(Level.WARNING, "varroaAgentTask: a callback of the step failed in " + run, e);
            Phase in;
            synchronized (this) {
                in = phase;
            }
            if (in == Phase.CANCELLING) {
                armCancel();
                return;
            }
            AbortException failure = VarroaTaskArguments.refused("the step stopped at an unexpected fault: " + e);
            failure.initCause(e);
            if (in == Phase.STARTING) {
                failStart(key.attempt, failure);
            } else {
                fail(in, key.attempt, null, failure);
            }
        }
    }

    /** The cause of an interruption that a person did not make in Jenkins. */
    private static final class TaskEnded extends CauseOfInterruption {
        private static final long serialVersionUID = 1L;

        private final String text;

        TaskEnded(String text) {
            this.text = text;
        }

        @Override
        public String getShortDescription() {
            return "varroaAgentTask: " + text;
        }
    }
}
