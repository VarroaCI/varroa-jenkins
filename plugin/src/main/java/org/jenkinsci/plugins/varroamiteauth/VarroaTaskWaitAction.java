package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.InvisibleAction;
import hudson.model.Run;

import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;

/**
 * Holds one entry in the build record for each execution of the agent task step that has not ended
 * in order. An entry with no live execution is the evidence of a task run with no waiter, and
 * {@link VarroaTaskWaitWork} then sends its cancel.
 *
 * <p>Each writer saves the build record in the same call. A save that fails changes nothing.
 */
public final class VarroaTaskWaitAction extends InvisibleAction {

    /**
     * One entry: the key of the task run, and the id of the execution that waits for it. The execution id of
     * a start is its step id. A join has an id of its own, because one handle can have more than one join.
     */
    static final class Entry {
        final String stepId;
        final int attempt;
        final String executionId;

        Entry(String stepId, int attempt, String executionId) {
            this.stepId = stepId;
            this.attempt = attempt;
            this.executionId = executionId;
        }

        /** The {@code join_id} of the cancel of this entry, or null for the entry of a start. */
        String joinId() {
            return executionId.equals(stepId) ? null : executionId;
        }

        private boolean sameAs(Entry other) {
            return stepId.equals(other.stepId) && attempt == other.attempt && executionId.equals(other.executionId);
        }
    }

    private final CopyOnWriteArrayList<Entry> entries = new CopyOnWriteArrayList<>();

    /** The action of {@code run}, which this call attaches when the run has none. */
    private static VarroaTaskWaitAction of(Run<?, ?> run) {
        VarroaTaskWaitAction action = run.getAction(VarroaTaskWaitAction.class);
        if (action == null) {
            action = new VarroaTaskWaitAction();
            run.addAction(action);
        }
        return action;
    }

    /** The entries of {@code run}. A run with no action answers an empty list and gets no action. */
    static List<Entry> entries(Run<?, ?> run) {
        VarroaTaskWaitAction action = run.getAction(VarroaTaskWaitAction.class);
        return action == null ? List.of() : List.copyOf(action.entries);
    }

    /** Adds the entry of a new execution. */
    static void add(Run<?, ?> run, Entry entry) throws IOException {
        makeEqual(run, entry);
    }

    /**
     * Makes the entry of one execution equal to {@code entry}: adds an absent entry, and writes the
     * saved attempt over each other attempt. The two files of a restored copy can come from different
     * pushes, so the two can differ.
     */
    static void makeEqual(Run<?, ?> run, Entry entry) throws IOException {
        synchronized (run) {
            CopyOnWriteArrayList<Entry> live = of(run).entries;
            if (live.stream().anyMatch(entry::sameAs)) {
                return;
            }
            List<Entry> before = new ArrayList<>(live);
            live.removeIf(e -> e.executionId.equals(entry.executionId));
            live.add(entry);
            save(run, live, before);
        }
    }

    /** Removes the entry of the execution {@code executionId}. */
    static void remove(Run<?, ?> run, String executionId) throws IOException {
        synchronized (run) {
            VarroaTaskWaitAction action = run.getAction(VarroaTaskWaitAction.class);
            if (action == null) {
                return;
            }
            List<Entry> before = new ArrayList<>(action.entries);
            if (action.entries.removeIf(e -> e.executionId.equals(executionId))) {
                save(run, action.entries, before);
            }
        }
    }

    private static void save(Run<?, ?> run, CopyOnWriteArrayList<Entry> live, List<Entry> before)
            throws IOException {
        try {
            run.save();
        } catch (IOException | RuntimeException e) {
            live.clear();
            live.addAll(before);
            throw e;
        }
    }
}
