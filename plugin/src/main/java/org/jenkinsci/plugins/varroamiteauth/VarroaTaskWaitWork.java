package org.jenkinsci.plugins.varroamiteauth;

import com.google.common.util.concurrent.FutureCallback;
import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.ListenableFuture;

import hudson.Extension;
import hudson.ExtensionList;
import hudson.init.InitMilestone;
import hudson.model.Computer;
import hudson.model.PeriodicWork;
import hudson.model.Run;
import hudson.model.listeners.ItemListener;

import java.io.IOException;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.TimeUnit;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.model.Jenkins;
import jenkins.util.Timer;

import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.TaskKey;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskWaitAction.Entry;
import org.jenkinsci.plugins.workflow.cps.CpsFlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionList;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionOwner;
import org.jenkinsci.plugins.workflow.steps.StepExecution;

/**
 * Sends the cancel of an agent task step that Jenkins ended by force. Such a step leaves its wait entry
 * in the build record, and no execution of the build has the id of that entry.
 *
 * <p>The work acts for a running build only. After the end of a build, the recorder cancels the task
 * runs that the build waited for.
 *
 * <p>Only a positive read of the executions is evidence. A program that is not loaded, a program that
 * completed, a read that fails, and a Jenkins that stops are none: each of them can answer an empty list
 * for a build with a live step.
 */
@Extension
public class VarroaTaskWaitWork extends PeriodicWork {

    private static final Logger LOGGER = Logger.getLogger(VarroaTaskWaitWork.class.getName());

    private static final long PERIOD_MILLIS = 5_000L;
    private static final long FAST_MILLIS = 60_000L;
    private static final long SLOW_MILLIS = 30_000L;

    /** The builds with a read in flight, by their external id. */
    private final Set<String> reading = ConcurrentHashMap.newKeySet();

    /** The lost executions, by build and execution. */
    private final Map<String, Lost> lost = new ConcurrentHashMap<>();

    private volatile boolean stopping;

    /** The cancels of one lost execution. */
    private static final class Lost {
        private final long sinceNanos = System.nanoTime();
        private long lastNanos;
        private boolean sent;
        private boolean sending;

        synchronized boolean take(long nowNanos) {
            if (sending || (sent && !due(TimeUnit.NANOSECONDS.toMillis(nowNanos - sinceNanos),
                    TimeUnit.NANOSECONDS.toMillis(nowNanos - lastNanos)))) {
                return false;
            }
            sent = true;
            sending = true;
            lastNanos = nowNanos;
            return true;
        }

        synchronized void answered() {
            sending = false;
        }
    }

    /** Marks the stop of Jenkins, which comes before {@code Jenkins.isTerminating()} is true. */
    @Extension
    public static class Stopping extends ItemListener {
        @Override
        public void onBeforeShutdown() {
            ExtensionList.lookupSingleton(VarroaTaskWaitWork.class).stopping = true;
        }
    }

    @Override
    public long getRecurrencePeriod() {
        return PERIOD_MILLIS;
    }

    /**
     * Whether a repeat of a cancel is due: at each run of the work in the first minute, and then each 30
     * seconds. Half a period of slack absorbs the jitter of the timer.
     */
    static boolean due(long lostForMillis, long sinceLastMillis) {
        return lostForMillis < FAST_MILLIS || sinceLastMillis >= SLOW_MILLIS - PERIOD_MILLIS / 2;
    }

    @Override
    protected void doRun() {
        if (stopping || Jenkins.get().getInitLevel() != InitMilestone.COMPLETED) {
            return;
        }
        Set<String> waiting = new HashSet<>();
        for (FlowExecution execution : FlowExecutionList.get()) {
            Run<?, ?> run = runOf(execution);
            if (run == null) {
                continue;
            }
            List<Entry> entries = VarroaTaskWaitAction.entries(run);
            if (!entries.isEmpty()) {
                waiting.add(run.getExternalizableId() + "/");
                read(run, execution, entries);
            }
        }
        lost.keySet().removeIf(id -> waiting.stream().noneMatch(id::startsWith));
    }

    /** Reads the live executions of one build. The program thread of the build only lists them. */
    void read(Run<?, ?> run, FlowExecution execution, List<Entry> first) {
        String build = run.getExternalizableId();
        if (!isLoaded(execution) || !reading.add(build)) {
            return;
        }
        ListenableFuture<List<StepExecution>> executions;
        try {
            executions = execution.getCurrentExecutions(false);
        } catch (RuntimeException e) {
            // The next run of the work reads this build again, and this run reads the other builds.
            executions = Futures.immediateFailedFuture(e);
        }
        Futures.addCallback(executions, new FutureCallback<List<StepExecution>>() {
            @Override
            public void onSuccess(List<StepExecution> live) {
                reading.remove(build);
                compare(run, execution, first, live);
            }

            @Override
            public void onFailure(Throwable t) {
                reading.remove(build);
                LOGGER.log(Level.FINE, "VarroaTaskWaitWork: could not read the steps of " + build, t);
            }
        }, Timer.get());
    }

    /** Package-private for testing. */
    void compare(Run<?, ?> run, FlowExecution execution, List<Entry> first, List<StepExecution> executions) {
        if (stopping || !isLoaded(execution) || !run.isBuilding()) {
            return;
        }
        Set<String> live = new HashSet<>();
        for (StepExecution step : executions) {
            if (step instanceof TaskExecution) {
                live.add(((TaskExecution) step).taskStepId());
            }
        }
        // An execution removes its entry before it ends, so an entry that is gone now had a live execution.
        Set<String> second = new HashSet<>();
        VarroaTaskWaitAction.entries(run).forEach(entry -> second.add(entry.executionId));
        for (Entry entry : first) {
            String id = run.getExternalizableId() + "/" + entry.executionId;
            if (live.contains(entry.executionId) || !second.contains(entry.executionId)) {
                lost.remove(id);
                continue;
            }
            Lost state = lost.computeIfAbsent(id, i -> new Lost());
            if (state.take(System.nanoTime())) {
                try {
                    Computer.threadPoolForRemoting.execute(() -> cancel(run, entry, state));
                } catch (RuntimeException | Error e) {
                    state.answered();
                    throw e;
                }
            }
        }
    }

    private static void cancel(Run<?, ?> run, Entry entry, Lost state) {
        try {
            TaskKey key = new TaskKey(run.getParent().getFullName(), VarroaRunRecorder.runIdOf(run),
                    entry.stepId, entry.attempt);
            if (VarroaTaskOps.endsCancel(VarroaTaskOps.cancel(key, entry.joinId()))) {
                VarroaTaskWaitAction.remove(run, entry.executionId);
            }
        } catch (IOException e) {
            LOGGER.log(Level.WARNING, "VarroaTaskWaitWork: could not save the build record of " + run, e);
        } finally {
            state.answered();
        }
    }

    /**
     * Whether the program of {@code execution} is in memory and still runs. The read of the executions
     * answers an empty list for a program with no promise, so this test comes first.
     */
    private static boolean isLoaded(FlowExecution execution) {
        if (!(execution instanceof CpsFlowExecution) || execution.isComplete()) {
            return false;
        }
        ListenableFuture<?> program = ((CpsFlowExecution) execution).programPromise;
        return program != null && program.isDone();
    }

    private static Run<?, ?> runOf(FlowExecution execution) {
        try {
            Object executable = execution.getOwner().getExecutable();
            return executable instanceof Run ? (Run<?, ?>) executable : null;
        } catch (IOException e) {
            LOGGER.log(Level.FINE, "VarroaTaskWaitWork: could not find the build of a program", e);
            return null;
        }
    }

    /** The program of a running build, or null. */
    static FlowExecution executionOf(Run<?, ?> run) {
        if (!run.isBuilding() || !(run instanceof FlowExecutionOwner.Executable)) {
            return null;
        }
        FlowExecutionOwner owner = ((FlowExecutionOwner.Executable) run).asFlowExecutionOwner();
        return owner == null ? null : owner.getOrNull();
    }
}
