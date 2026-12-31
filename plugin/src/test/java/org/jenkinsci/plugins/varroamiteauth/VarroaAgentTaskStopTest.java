package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;

import com.google.common.util.concurrent.Futures;

import hudson.model.Computer;
import hudson.model.Result;

import java.io.IOException;
import java.lang.reflect.Field;
import java.time.Duration;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.TaskKey;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskWaitWorkTest.Program;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.FlowInterruptedException;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/** The stop of an agent task step. */
public class VarroaAgentTaskStopTest {

    private static final String KILL_GRACE = WorkflowRun.class.getName() + ".killGracePeriod";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() throws Exception {
        // The time of a real Jenkins. A unit test gives a stop 3 seconds, which one repeat of the cancel can take.
        System.setProperty(KILL_GRACE, "PT15S");
        harness.start(tmp.getRoot().toPath());
    }

    @After
    public void tearDown() {
        harness.stop();
        System.clearProperty(KILL_GRACE);
    }

    /** An abort cancels the waited task run: the step ends only after the recorder stored the request. */
    @Test
    public void stoppedStepWaitsForTheRecorder() throws Exception {
        CountDownLatch stored = new CountDownLatch(1);
        harness.onCancel = body -> stored.getCount() > 0 ? TaskStepHarness.reason("NOT_READY") : TaskStepHarness.running();
        WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review')");
        TaskStepHarness.await("wait", () -> harness.statuses().size() > 1);

        run.getExecutor().interrupt();
        TaskStepHarness.await("repeated cancel", () -> harness.cancels().size() > 3);
        assertTrue(run.isBuilding());
        assertEquals(1, VarroaTaskWaitAction.entries(run).size());
        stored.countDown();

        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        j.assertLogNotContains("Forcibly terminating", run);
        assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        assertEquals(harness.starts().get(0).getString("step_id"), harness.cancels().get(0).getString("step_id"));
    }

    /** Three stops do not block while the mite does not answer, and they make one sender. */
    @Test
    public void stoppedStepDoesNotBlock() throws Exception {
        // The client of the harness ends a call after 5 seconds, and a stop that waits for the call would then return.
        VarroaCrossTenantOps.setClientForTesting(new MiteLoopbackClient(harness.stub.baseUrl(),
                new LoopbackTokenFile(tmp.getRoot().toPath().resolve("token"), System::currentTimeMillis),
                Duration.ofSeconds(60)));
        CountDownLatch arrived = new CountDownLatch(1);
        CountDownLatch answer = new CountDownLatch(1);
        harness.onCancel = body -> {
            arrived.countDown();
            try {
                answer.await(60, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
            return TaskStepHarness.running();
        };
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha")).started();
        TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());

        try {
            for (int i = 0; i < 3; i++) {
                InterruptedException cause = new InterruptedException("stop " + i);
                // The stub holds the reply for 60 seconds, so a stop that waits for it fails here.
                Computer.threadPoolForRemoting.submit(() -> {
                    step.execution.stop(cause);
                    return null;
                }).get(20, TimeUnit.SECONDS);
                assertTrue("the cancel left", arrived.await(20, TimeUnit.SECONDS));
                assertFalse("the reply is held", step.outcome.isDone());
            }
        } finally {
            answer.countDown();
        }

        assertEquals("the first cause ends the step", "stop 0", step.failure().getMessage());
        assertEquals("three stops send one request", 1, harness.cancels().size());
    }

    /** A failed read of the live steps does not end the repeats of a cancel. */
    @Test
    public void stoppedStepRepeatsAfterAFailedLookup() throws Exception {
        harness.onCancel = body -> harness.cancels().size() < 2
                ? TaskStepHarness.reason("NOT_READY") : TaskStepHarness.running();
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        Direct step = TaskStepHarness.direct(run).started();
        AtomicInteger reads = new AtomicInteger();
        Program program = new Program(run, Futures.immediateFuture(null), () -> {
            switch (reads.incrementAndGet()) {
                case 1:
                    return Futures.immediateFailedFuture(new IllegalStateException("no answer"));
                case 2:
                    throw new IllegalStateException("no program");
                default:
                    return Futures.immediateFuture(List.of(step.execution));
            }
        });
        Field execution = WorkflowRun.class.getDeclaredField("execution");
        execution.setAccessible(true);
        Object real = execution.get(run);
        execution.set(run, program);
        try {
            step.execution.stop(new InterruptedException("stopped"));
            assertEquals("stopped", step.failure().getMessage());
        } finally {
            execution.set(run, real);
        }
        assertEquals(3, reads.get());
        assertEquals(2, harness.cancels().size());
    }

    /** A save that throws does not leave the stop, so Jenkins does not end the step before the answer of its cancel. */
    @Test
    public void stoppedStepCancelsWhenTheSaveThrows() throws Exception {
        CountDownLatch answer = new CountDownLatch(1);
        harness.onCancel = body -> {
            try {
                answer.await(4, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
            return TaskStepHarness.running();
        };
        AtomicBoolean broken = new AtomicBoolean();
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha"), true, () -> {
            if (broken.get()) {
                throw new IllegalStateException("no save");
            }
            return Futures.immediateFuture(null);
        }).started();
        TaskStepHarness.await("wait", () -> harness.statuses().size() > 1);
        broken.set(true);
        step.execution.stop(new InterruptedException("stopped"));
        TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
        assertFalse("the reply is held", step.outcome.isDone());
        answer.countDown();
        assertEquals("stopped", step.failure().getMessage());
        assertEquals(1, harness.cancels().size());
    }

    /** A saved program with no result, or with a name that Jenkins does not know, gives ABORTED. */
    @Test
    public void restoredStopWithNoKnownResultIsAborted() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (String saved : new String[] {null, "OTHER"}) {
            CountDownLatch restored = new CountDownLatch(1);
            harness.onCancel = body -> restored.getCount() > 0
                    ? TaskStepHarness.reason("NOT_READY") : TaskStepHarness.running();
            Direct step = TaskStepHarness.direct(run).started();
            step.execution.stop(new FlowInterruptedException(Result.NOT_BUILT, true));
            synchronized (step.execution) {
                set(step.execution, "stopCause", null);
                set(step.execution, "stopResult", saved);
            }
            restored.countDown();
            // The mock is no step of the build, so the test sends the cancel again as a resume does.
            set(step.execution, "cancelling", false);
            step.execution.onResume();
            assertEquals(saved, Result.ABORTED, ((FlowInterruptedException) step.failure()).getResult());
        }
    }

    /**
     * A stop before the resume can find no build. It leaves no exception, because Jenkins would end the step with
     * no cancel, and the resume sends that cancel. When the resume finds no build either, it ends the step one time
     * with the interruption, and the wait entry stays for the periodic work.
     */
    @Test
    public void stopBeforeTheResumeKeepsTheCancel() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (boolean found : new boolean[] {true, false}) {
            harness.stub.requests.clear();
            Direct step = TaskStepHarness.direct(run).started();
            TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
            step.buildIsMissing = true;
            // A restored execution knows no build, and it has no scheduled poll.
            synchronized (step.execution) {
                set(step.execution, "run", null);
                step.execution.stop(new InterruptedException("stopped"));
            }
            assertFalse(step.outcome.isDone());
            assertEquals(0, harness.cancels().size());
            step.buildIsMissing = !found;
            step.execution.onResume();
            assertEquals("stopped", step.failure().getMessage());
            assertEquals(found ? 1 : 0, harness.cancels().size());
            assertEquals(!found, step.hasEntry());
            step.execution.stop(new InterruptedException("again"));
            verify(step.execution.getContext(), times(1)).onFailure(any());
        }
    }

    /** With no stop, a resume that finds no build ends nothing. Jenkins ends the step at the exception of a later stop. */
    @Test
    public void stopAfterAResumeWithNoBuildThrows() throws Exception {
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha")).started();
        TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
        step.buildIsMissing = true;
        synchronized (step.execution) {
            set(step.execution, "run", null);
            step.execution.onResume();
        }
        assertThrows(IOException.class, () -> step.execution.stop(new InterruptedException("stopped")));
        assertFalse(step.outcome.isDone());
        assertEquals(0, harness.cancels().size());
        assertTrue(step.hasEntry());
    }

    private static void set(Object target, String name, Object value) throws ReflectiveOperationException {
        Field field = VarroaAgentTaskExecution.class.getDeclaredField(name);
        field.setAccessible(true);
        field.set(target, value);
    }

    /** A stop after a long wait repeats its cancel soon, because Jenkins ends the step by force after 15 seconds. */
    @Test
    public void aStopBeginsANewCadence() throws Exception {
        harness.onCancel = body -> harness.cancels().size() < 2
                ? TaskStepHarness.reason("NOT_READY") : TaskStepHarness.running();
        WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review')");
        TaskStepHarness.await("wait", () -> harness.statuses().size() > 1);
        Field since = VarroaAgentTaskExecution.class.getDeclaredField("phaseSinceNanos");
        since.setAccessible(true);
        since.setLong(TaskStepHarness.executionOf(run), System.nanoTime() - TimeUnit.HOURS.toNanos(1));
        VarroaPollPolicy.resetBoundsForTesting();

        run.getExecutor().interrupt();
        TaskStepHarness.await("first cancel", () -> !harness.cancels().isEmpty());
        long before = System.nanoTime();
        TaskStepHarness.await("second cancel", () -> harness.cancels().size() > 1);
        long millis = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - before);
        assertTrue("the second cancel left after " + millis + " ms", millis < 10_000);
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        j.assertLogNotContains("Forcibly terminating", run);
        assertEquals(2, harness.cancels().size());
    }

    /** A step that lost its right ends, and `NOT_CORE` ends a stopped step. */
    @Test
    public void stoppedStepEndsOnAPermanentAnswer() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (String reason : List.of("NOT_OWNER", "NOT_CORE")) {
            harness.stub.requests.clear();
            harness.onCancel = body -> TaskStepHarness.reason(reason);
            Direct step = TaskStepHarness.direct(run).started();
            step.execution.stop(new InterruptedException("stopped"));
            assertEquals("stopped", step.failure().getMessage());
            assertFalse(step.hasEntry());
            assertEquals(1, harness.cancels().size());
        }
    }

    @Test
    public void endsCancelTable() {
        for (Reply end : List.of(TaskStepHarness.running(), TaskStepHarness.pending(), TaskStepHarness.completed(null),
                TaskStepHarness.row("refused", ""), TaskStepHarness.row("start_lost", ""),
                TaskStepHarness.row("cancelled", ""), TaskStepHarness.reason("NOT_WAITED"),
                TaskStepHarness.reason("RUN_ENDED"), TaskStepHarness.reason("NOT_OWNER"),
                TaskStepHarness.reason("NOT_FOUND"), TaskStepHarness.reason("NOT_CORE"),
                TaskStepHarness.reason("FEATURE_OFF"), new Reply(404, "404 page not found\n"))) {
            assertTrue(end.status + " " + end.body, ends(end));
        }
        for (Reply other : new Reply[] {TaskStepHarness.reason("NOT_READY"), TaskStepHarness.reason("THROTTLED"),
            TaskStepHarness.reason("INVALID_REQUEST"), TaskStepHarness.code("UNAVAILABLE"),
            TaskStepHarness.code("INTERNAL"), new Reply(500, "oops"),
            new Reply(400, "{\"code\":\"UNAVAILABLE\"}"), new Reply(503, "{\"code\":\"UNAVAILABLE\"}"), new Reply(200, "{}"), null}) {
            assertFalse(other == null ? "no answer" : other.body, ends(other));
        }
    }

    private boolean ends(Reply reply) {
        harness.onCancel = body -> reply;
        return VarroaTaskOps.endsCancel(VarroaTaskOps.cancel(new TaskKey("alpha", TaskStepHarness.RUN_ID, "s", 1), null));
    }
}
