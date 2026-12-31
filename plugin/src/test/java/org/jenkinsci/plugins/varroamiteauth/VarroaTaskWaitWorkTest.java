package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;

import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.ListenableFuture;
import com.google.common.util.concurrent.SettableFuture;

import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.function.Supplier;

import org.jenkinsci.plugins.varroamiteauth.VarroaTaskWaitAction.Entry;
import org.jenkinsci.plugins.workflow.cps.CpsFlowExecution;
import org.jenkinsci.plugins.workflow.cps.CpsThreadGroup;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/** The periodic work that cancels an agent task step with no live execution. */
public class VarroaTaskWaitWorkTest {

    private static final Entry LOST = new Entry("lost-step", 1, "lost-step");

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    /** A work that only the test runs. The mark stops the scheduled one, which would cancel the entry of the test. */
    private static VarroaTaskWaitWork unscheduledWork() {
        new VarroaTaskWaitWork.Stopping().onBeforeShutdown();
        return new VarroaTaskWaitWork();
    }

    /** A program with a set load state and set step executions. Mockito cannot mock this class. */
    static final class Program extends CpsFlowExecution {
        private static final long serialVersionUID = 1L;

        private final transient Supplier<ListenableFuture<List<StepExecution>>> steps;
        private volatile boolean complete;
        private int reads;

        Program(WorkflowRun run, ListenableFuture<CpsThreadGroup> loaded, ListenableFuture<List<StepExecution>> steps)
                throws Exception {
            this(run, loaded, () -> steps);
        }

        Program(WorkflowRun run, ListenableFuture<CpsThreadGroup> loaded,
                Supplier<ListenableFuture<List<StepExecution>>> steps) throws Exception {
            super("", true, run.asFlowExecutionOwner());
            this.programPromise = loaded;
            this.steps = steps;
        }

        @Override
        public ListenableFuture<List<StepExecution>> getCurrentExecutions(boolean innerMostOnly) {
            reads++;
            return steps.get();
        }

        @Override
        public boolean isComplete() {
            return complete;
        }
    }

    /** A live execution of the step {@code stepId}. */
    private static StepExecution live(String stepId) {
        return new Live(stepId);
    }

    private static final class Live extends StepExecution implements TaskExecution {
        private static final long serialVersionUID = 1L;

        private final String stepId;

        Live(String stepId) {
            super(mock(StepContext.class));
            this.stepId = stepId;
        }

        @Override
        public String taskStepId() {
            return stepId;
        }

        @Override
        public boolean start() {
            return false;
        }
    }

    /** The work cancels an entry with no execution, and never one that a live step waits for. The new owner does it too. */
    @Test
    public void lostExecutionIsCancelledUntilTheRecorderAnswers() throws Throwable {
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review')");
            TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
            VarroaTaskWaitAction.add(run, LOST);
            TaskStepHarness.await("two cancels", () -> harness.cancels().size() >= 2);
            assertEquals("no answer keeps the entry", 2, VarroaTaskWaitAction.entries(run).size());
        });
        harness.stub.requests.clear();
        harness.onCancel = body -> TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).size() == 1);
            assertEquals(1, harness.cancels().size());
            assertEquals("lost-step", harness.cancels().get(0).getString("step_id"));
            assertEquals("alpha", harness.cancels().get(0).getString("caller_job_path"));
            assertEquals(TaskStepHarness.RUN_ID, harness.cancels().get(0).getString("caller_run_id"));
            harness.onStatus = body -> TaskStepHarness.completed(null);
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
        });
    }

    /** The cancel of a lost join names the join, and the cancel of a lost start names none. */
    @Test
    public void lostJoinIsCancelledByItsId() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            VarroaTaskWaitWork work = unscheduledWork();
            Program loaded = new Program(run, Futures.immediateFuture(null), Futures.immediateFuture(List.of()));
            Entry join = new Entry(TaskStepHarness.STARTED_STEP, 1, "lost-join");
            VarroaTaskWaitAction.add(run, LOST);
            VarroaTaskWaitAction.add(run, join);

            work.compare(run, loaded, List.of(LOST, join), List.of(live(TaskStepHarness.STARTED_STEP)));
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            assertEquals(2, harness.cancels().size());
            for (JSONObject cancel : harness.cancels()) {
                boolean start = "lost-step".equals(cancel.getString("step_id"));
                assertEquals(start ? "" : "lost-join", cancel.optString("join_id"));
                assertEquals(start ? "lost-step" : TaskStepHarness.STARTED_STEP, cancel.getString("step_id"));
            }
        });
    }

    /** An execution removes its entry during the read. */
    @Test
    public void lostExecutionIsInBothReads() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            VarroaTaskWaitWork work = unscheduledWork();
            Program loaded = new Program(run, Futures.immediateFuture(null), Futures.immediateFuture(List.of()));

            work.compare(run, loaded, List.of(LOST), List.of());
            VarroaTaskWaitAction.add(run, LOST);
            work.compare(run, loaded, List.of(), List.of());
            work.compare(run, loaded, List.of(LOST), List.of(live("lost-step")));
            Thread.sleep(500);
            assertEquals(0, harness.cancels().size());

            work.compare(run, loaded, List.of(LOST), List.of(live("another-step")));
            TaskStepHarness.await("cancel", () -> harness.cancels().size() == 1);
        });
    }

    /** A failed read is no evidence, and a build that still loads cancels nothing. A build has one read in flight. */
    @Test
    public void lostExecutionNeedsALoadedProgram() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            VarroaTaskWaitWork work = unscheduledWork();
            VarroaTaskWaitAction.add(run, LOST);
            ListenableFuture<List<StepExecution>> empty = Futures.immediateFuture(List.of());

            Program loading = new Program(run, SettableFuture.create(), empty);
            Program absent = new Program(run, null, empty);
            Program complete = new Program(run, Futures.immediateFuture(null), empty);
            complete.complete = true;
            for (Program program : List.of(loading, absent, complete)) {
                work.read(run, program, List.of(LOST));
                assertEquals("a program that is not loaded or complete is not read", 0, program.reads);
            }
            work.read(run, new Program(run, Futures.immediateFuture(null),
                    Futures.immediateFailedFuture(new IllegalStateException("no program"))), List.of(LOST));

            // The program completes between the read and its answer.
            SettableFuture<List<StepExecution>> late = SettableFuture.create();
            Program ending = new Program(run, Futures.immediateFuture(null), late);
            // The answer of the failed read above comes on another thread and frees the build.
            TaskStepHarness.await("read", () -> {
                work.read(run, ending, List.of(LOST));
                return ending.reads > 0;
            });
            work.read(run, ending, List.of(LOST));
            assertEquals(1, ending.reads);
            ending.complete = true;
            late.set(List.of());
            Thread.sleep(500);
            assertEquals(0, harness.cancels().size());

            Program live = new Program(run, Futures.immediateFuture(null), empty);
            TaskStepHarness.await("cancel", () -> {
                work.read(run, live, List.of(LOST));
                return !harness.cancels().isEmpty();
            });
        });
    }

    /** A read that throws does not hold the build: the next run of the work reads it again. */
    @Test
    public void lostExecutionIsReadAgainAfterAThrow() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            VarroaTaskWaitWork work = unscheduledWork();
            VarroaTaskWaitAction.add(run, LOST);
            work.read(run, new Program(run, Futures.immediateFuture(null), () -> {
                throw new IllegalStateException("no program");
            }), List.of(LOST));
            Program live = new Program(run, Futures.immediateFuture(null), Futures.immediateFuture(List.of()));
            TaskStepHarness.await("cancel", () -> {
                work.read(run, live, List.of(LOST));
                return !harness.cancels().isEmpty();
            });
        });
    }

    @Test
    public void lostExecutionIsDueByItsAge() {
        List<Long> sent = new CopyOnWriteArrayList<>();
        long last = 0;
        for (long now = 0; now <= 180_000; now += 5_000) {
            if (now == 0 || VarroaTaskWaitWork.due(now, now - last)) {
                sent.add(now / 1000);
                last = now;
            }
        }
        assertEquals(List.of(0L, 5L, 10L, 15L, 20L, 25L, 30L, 35L, 40L, 45L, 50L, 55L, 85L, 115L, 145L, 175L), sent);
        assertTrue(VarroaTaskWaitWork.due(59_999, 5_000));
        assertFalse(VarroaTaskWaitWork.due(60_000, 5_000));
    }
}
