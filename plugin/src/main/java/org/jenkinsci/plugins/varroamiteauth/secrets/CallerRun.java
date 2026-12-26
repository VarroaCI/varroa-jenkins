package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Executor;
import hudson.model.Job;
import hudson.model.Run;

import java.io.IOException;
import java.util.List;
import java.util.Optional;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.logging.Level;
import java.util.logging.Logger;

import org.jenkinsci.plugins.workflow.cps.CpsThread;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionList;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;

/**
 * Finds the run that asks for a credential on the calling thread. A library step, {@code resolveScm},
 * and the read of a Jenkinsfile name only the job.
 *
 * <p>An empty answer is always safe: the read is then a read of the job, which the recorder signs with
 * its own purpose.
 */
final class CallerRun {

    private static final Logger LOGGER = Logger.getLogger(CallerRun.class.getName());

    /** The most time that all runs of the job together get for their answer. */
    static final long LIMIT_MILLIS = 1_000L;

    /** The start of the thread names of {@link SynchronousNonBlockingStepExecution}, and of its status. */
    private static final String STEP_THREADS = SynchronousNonBlockingStepExecution.class.getName();
    private static final String STEP_STATUS = "running in thread: ";

    private CallerRun() {
    }

    static Optional<Run<?, ?>> find(Job<?, ?> job) {
        return find(job, LIMIT_MILLIS);
    }

    static Optional<Run<?, ?>> find(Job<?, ?> job, long limitMillis) {
        CpsThread thread = CpsThread.current();
        if (thread != null) {
            return liveRunOf(job, runOf(thread.getExecution()));
        }
        Executor executor = Executor.currentExecutor();
        if (executor != null) {
            return liveRunOf(job, executor.getCurrentExecutable());
        }
        // Only the thread of such a step can be in the status of one. Each other thread asks no run,
        // so a list of credentials never waits.
        return Thread.currentThread().getName().startsWith(STEP_THREADS)
                ? runOfStep(job, limitMillis) : Optional.empty();
    }

    private static Optional<Run<?, ?>> liveRunOf(Job<?, ?> job, Object executable) {
        return executable instanceof Run<?, ?> run && run.getParent() == job && run.isBuilding()
                ? Optional.of(run) : Optional.empty();
    }

    private static Object runOf(FlowExecution execution) {
        try {
            return execution.getOwner().getExecutable();
        } catch (IOException e) {
            LOGGER.log(Level.FINE, "CallerRun: the run of an execution is not known", e);
            return null;
        }
    }

    /** The run with a live step that names this thread. One run with no answer in time gives no run. */
    private static Optional<Run<?, ?>> runOfStep(Job<?, ?> job, long limitMillis) {
        String status = STEP_STATUS + Thread.currentThread().getName();
        long end = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(limitMillis);
        Run<?, ?> found = null;
        try {
            for (FlowExecution execution : FlowExecutionList.get()) {
                Optional<Run<?, ?>> run = liveRunOf(job, runOf(execution));
                if (run.isEmpty()) {
                    continue;
                }
                List<StepExecution> steps = execution.getCurrentExecutions(false)
                        .get(Math.max(0, end - System.nanoTime()), TimeUnit.NANOSECONDS);
                if (steps.stream().noneMatch(step -> step instanceof SynchronousNonBlockingStepExecution
                        && status.equals(step.getStatus()))) {
                    continue;
                }
                if (found != null) {
                    return Optional.empty();
                }
                found = run.get();
            }
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return Optional.empty();
        } catch (TimeoutException | ExecutionException e) {
            LOGGER.log(Level.FINE, "CallerRun: a run of " + job.getFullName() + " did not answer", e);
            return Optional.empty();
        }
        return Optional.ofNullable(found);
    }
}
