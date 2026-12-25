package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Computer;
import hudson.model.Executor;
import hudson.model.Job;
import hudson.model.Queue;
import hudson.model.Run;
import hudson.model.queue.WorkUnit;

import java.util.HashSet;
import java.util.Set;

import jenkins.model.Jenkins;
import jenkins.model.queue.AsynchronousExecution;

/**
 * The builds that hold an executor, and the part of them that a restart breaks.
 *
 * <p>The count reads the executors, so it finds a job at any folder depth. A build counts once,
 * also when it holds more than one executor: a Pipeline holds a one-off executor for its program
 * and one executor for each {@code node} block. A branch scan holds an executor and is no build,
 * so it does not count.
 *
 * <p>A restart breaks a build that cannot resume, such as a freestyle build, and a Pipeline
 * whose step in progress cannot resume, such as a checkout. Each executor answers that question
 * through {@link AsynchronousExecution#blocksRestart}, as in core's own safe restart. A Pipeline
 * that runs a shell step, or waits for an agent or an input, does not block a restart. Quiet-down
 * pauses such a Pipeline before its next step, so it does not end while Jenkins quiets down.
 *
 * <p>The home of a cell does not outlive the pod: the next pod continues a Pipeline from the copy
 * that {@link RunStatePusher} stored. While a cell quiets down, a Pipeline therefore blocks the
 * restart also until that copy holds its last change. No copy exists for a Pipeline
 * below the most durable level. A wait does not help it, because quiet-down pauses it too.
 */
final class RunningBuilds {

    /** The builds in progress. */
    final int running;

    /** The builds in progress that a restart breaks. */
    final int restartBlocking;

    private RunningBuilds(int running, int restartBlocking) {
        this.running = running;
        this.restartBlocking = restartBlocking;
    }

    /** Counts the builds on every executor. The caller holds the SYSTEM identity. */
    static RunningBuilds count(Jenkins jenkins) {
        Set<String> running = new HashSet<>();
        Set<String> restartBlocking = new HashSet<>();
        boolean needsCopy = VarroaCellAgentRelease.onCell() && jenkins.isQuietingDown();
        for (Computer computer : jenkins.getComputers()) {
            for (Executor executor : computer.getAllExecutors()) {
                Object build = buildOf(executor);
                if (build == null) {
                    continue;
                }
                String id = build instanceof Run
                        ? ((Run<?, ?>) build).getExternalizableId() : ((Job<?, ?>) build).getFullName();
                running.add(id);
                if (blocksRestart(executor) || (needsCopy && build instanceof Run
                        && RunStatePusher.owesPush(VarroaCacheSteps.runId((Run<?, ?>) build)))) {
                    restartBlocking.add(id);
                }
            }
        }
        return new RunningBuilds(running.size(), restartBlocking.size());
    }

    /**
     * Returns the {@link Run} that holds the executor, or null when the executor is idle or runs
     * no build. An executor that took a job and did not create the build yet answers the
     * {@link Job}, because that build starts also while Jenkins quiets down.
     */
    private static Object buildOf(Executor executor) {
        // The work unit is read first: an executor that starts its build
        // between the two reads then still answers a build.
        WorkUnit unit = executor.getCurrentWorkUnit();
        Queue.Executable executable = executor.getCurrentExecutable();
        if (executable == null) {
            if (unit == null) {
                return null;
            }
            executable = unit.work.getOwnerExecutable();
            if (executable == null) {
                Queue.Task owner = unit.work.getOwnerTask();
                return owner instanceof Job ? owner : null;
            }
        }
        while (executable != null && !(executable instanceof Run)) {
            executable = executable.getParentExecutable();
        }
        return executable;
    }

    /** Core's {@code RestartListener.Default} asks the same question. It is private there. */
    private static boolean blocksRestart(Executor executor) {
        AsynchronousExecution execution = executor.getAsynchronousExecution();
        return execution == null || execution.blocksRestart();
    }
}
