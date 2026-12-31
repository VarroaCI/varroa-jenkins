package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.hamcrest.Matchers.instanceOf;
import static org.hamcrest.Matchers.not;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.google.common.util.concurrent.Futures;

import hudson.AbortException;
import hudson.model.Cause;
import hudson.model.CauseAction;
import hudson.model.InvisibleAction;
import hudson.model.Result;

import java.lang.reflect.Field;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.function.Function;
import java.util.function.IntFunction;
import java.util.function.Predicate;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.FlowInterruptedException;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

import net.sf.json.JSONObject;

/** The wait of an agent task step and each of its ends. */
public class VarroaAgentTaskWaitTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private WorkflowRun run;

    @Before
    public void setUp() throws Exception {
        harness.start(tmp.getRoot().toPath());
        run = TaskStepHarness.idleBuild(j, "alpha");
    }

    @After
    public void tearDown() {
        harness.stop();
    }

    /** Answers the status poll {@code n}, which counts from 1. */
    private void polls(IntFunction<Reply> answers) {
        AtomicInteger n = new AtomicInteger();
        harness.onStatus = body -> answers.apply(n.incrementAndGet());
    }

    private Direct step(boolean propagate) throws Exception {
        return TaskStepHarness.direct(run, propagate, () -> Futures.immediateFuture(null)).started();
    }

    private static String stateOf(Direct step) throws Exception {
        return String.valueOf(((Map<?, ?>) step.outcome.get(60, TimeUnit.SECONDS)).get("state"));
    }

    /** A build record that cannot be saved at the end does not keep the result from the script. */
    @Test
    public void waitedStepEndsWhenTheRecordCannotBeSaved() throws Exception {
        BadAction bad = new BadAction();
        run.addAction(bad);
        polls(n -> {
            bad.broken = true;
            return TaskStepHarness.completed(null);
        });
        assertEquals("completed", stateOf(step(true)));
        bad.broken = false;
    }

    /** An action that Jenkins cannot write while it is broken. */
    private static final class BadAction extends InvisibleAction {
        private transient volatile boolean broken;

        @SuppressWarnings("unused")
        private Object writeReplace() {
            if (broken) {
                throw new IllegalStateException("no save");
            }
            return this;
        }
    }

    /** An Error in the removal of the entry passes, and the script still gets the result. */
    @Test
    public void waitedStepEndsWhenTheRemovalThrowsAnError() throws Exception {
        harness.onStatus = body -> TaskStepHarness.pending();
        Direct step = step(true);
        TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
        Field entries = VarroaTaskWaitAction.class.getDeclaredField("entries");
        entries.setAccessible(true);
        entries.set(run.getAction(VarroaTaskWaitAction.class), new BadEntries());
        harness.onStatus = body -> TaskStepHarness.completed(null);
        assertEquals("completed", stateOf(step));
    }

    private static final class BadEntries extends CopyOnWriteArrayList<VarroaTaskWaitAction.Entry> {
        private static final long serialVersionUID = 1L;

        @Override
        public boolean removeIf(Predicate<? super VarroaTaskWaitAction.Entry> filter) {
            throw new NoClassDefFoundError("no class");
        }
    }

    /** A reservation gets its task run, waits through an approval, and ends. The step leaves no entry. */
    @Test
    public void waitedStepLastsThroughAnApproval() throws Exception {
        TaskStepHarness.limit(500);
        harness.onStart = body -> TaskStepHarness.pending();
        polls(n -> n < 3 ? TaskStepHarness.pending()
                : n < 40 ? TaskStepHarness.state("waiting_approval", "") : TaskStepHarness.completed(null));
        Direct step = step(true);

        assertEquals("completed", stateOf(step));
        assertEquals("the wait has no limit of its own", 40, harness.statuses().size());
        assertEquals("one start", 1, harness.starts().size());
        assertFalse(step.hasEntry());
        assertEquals(0, harness.cancels().size());
    }

    /** An outage of the recorder does not end a wait, in either phase. */
    @Test
    public void waitedStepLastsThroughAnOutage() throws Exception {
        TaskStepHarness.limit(500);
        for (Reply admitted : new Reply[] {TaskStepHarness.pending(), TaskStepHarness.running()}) {
            harness.onStart = body -> admitted;
            polls(n -> n > 40 ? TaskStepHarness.completed(null)
                    : n % 3 == 0 ? null : n % 3 == 1 ? TaskStepHarness.code("UNAVAILABLE")
                    : TaskStepHarness.reason("THROTTLED"));
            assertEquals("completed", stateOf(step(true)));
        }
    }

    /** A short gap does not end a wait: a good answer ends the count of `NOT_READY`. */
    @Test
    public void waitedStepCountsNotReadyInARow() throws Exception {
        TaskStepHarness.limit(2000);
        polls(n -> n > 60 ? TaskStepHarness.completed(null)
                : n % 10 == 0 ? TaskStepHarness.running() : TaskStepHarness.reason("NOT_READY"));
        assertEquals("completed", stateOf(step(true)));
    }

    /** A pod that never becomes the owner does not wait for ever. */
    @Test
    public void waitedStepFailsAfterNotReadyToTheLimit() throws Exception {
        TaskStepHarness.limit(1000);
        polls(n -> TaskStepHarness.reason("NOT_READY"));
        Direct step = step(false);
        assertThat(step.failure().getMessage(), containsString("NOT_READY"));
        assertTrue("the task run can still wait for the build", step.hasEntry());
    }

    /** `INTERNAL` ends a start and a wait, also with propagate off. It is no fact about the row. */
    @Test
    public void waitedStepFailsOnInternal() throws Exception {
        polls(n -> TaskStepHarness.code("INTERNAL"));
        Direct wait = step(false);
        assertThat(wait.failure().getMessage(), containsString("INTERNAL"));
        assertTrue(wait.hasEntry());

        harness.onStart = body -> TaskStepHarness.code("INTERNAL");
        Direct start = step(false);
        assertThat(start.failure().getMessage(), containsString("INTERNAL"));
        assertEquals("the step fails at once", 2, harness.starts().size());
    }

    /** The mite cannot read a request, or it is too large. The code of both answers is the one of an outage. */
    @Test
    public void waitedStepFailsOnARequestThatTheMiteRefuses() throws Exception {
        polls(n -> new Reply(413, "{\"code\":\"UNAVAILABLE\"}"));
        Direct wait = step(false);
        assertThat(wait.failure().getMessage(), containsString("HTTP 413"));
        assertEquals(1, harness.statuses().size());
        assertTrue("the recorder said nothing about the row", wait.hasEntry());

        harness.onStart = body -> new Reply(400, "{\"code\":\"UNAVAILABLE\"}");
        Direct start = step(false);
        assertThat(start.failure().getMessage(), containsString("HTTP 400"));
        assertEquals("the step fails at once", 2, harness.starts().size());
        assertTrue(start.hasEntry());
    }

    /** A new mite process has a new token, and it does not know at first whether the feature is on. */
    @Test
    public void waitedStepLastsThroughARestartOfTheMite() throws Exception {
        Path token = tmp.getRoot().toPath().resolve("token");
        for (boolean atStart : new boolean[] {true, false}) {
            String present = atStart ? "second-token" : "third-token";
            AtomicInteger known = new AtomicInteger();
            Function<JSONObject, Reply> mite = body -> {
                List<StubLoopback.Recorded> calls = harness.stub.requestsFor("task_start".equals(body.getString("kind"))
                        ? MiteLoopbackClient.TASK_START_PATH : MiteLoopbackClient.TASK_STATUS_PATH);
                String sent = calls.get(calls.size() - 1).headers.get("Authorization");
                return !("Bearer " + present).equals(sent) ? new Reply(401, "{\"code\":\"UNAVAILABLE\"}")
                        : known.incrementAndGet() <= 3 ? new Reply(503, "{\"code\":\"UNAVAILABLE\"}")
                        : TaskStepHarness.completed(null);
            };
            harness.onStart = atStart ? mite : body -> TaskStepHarness.running();
            harness.onStatus = mite;
            // The client holds the token of the last process.
            VarroaTaskOps.status(new VarroaTaskOps.TaskKey("alpha", TaskStepHarness.RUN_ID, "s", 1));
            Files.writeString(token, present);
            assertEquals("completed", stateOf(step(true)));
        }
    }

    /** A save that throws at a change of the phase does not leave the step with no next poll. */
    @Test
    public void waitedStepFailsAtAnUnexpectedFault() throws Exception {
        harness.onStart = body -> TaskStepHarness.pending();
        // Two saves are before the request, and one is at each of the two changes of the phase.
        for (int failing = 3; failing <= 4; failing++) {
            int bad = failing;
            AtomicInteger saves = new AtomicInteger();
            Direct step = TaskStepHarness.direct(run, false, () -> {
                if (saves.incrementAndGet() == bad) {
                    throw new IllegalStateException("no save " + bad);
                }
                return Futures.immediateFuture(null);
            }).started();
            assertThat(step.failure().getMessage(), containsString("no save " + bad));
            assertTrue("the task run can still run", step.hasEntry());
        }
    }

    @Test
    public void endStates() throws Exception {
        ends("failed", "\"exit_code\":2,\"error_code\":\"command_failed\"", "failed", "exit code 2", "command_failed");
        ends("expired", "", "expired", "Approve the task run in time");
        ends("skipped", "\"skip_reason\":\"runs_per_day\"", "skipped", "runs_per_day", "Change the limit");
        ends("cancelled", "", "cancelled");
    }

    private void ends(String state, String fields, String... texts) throws Exception {
        Reply end = TaskStepHarness.state(state, fields);
        for (boolean atStart : new boolean[] {true, false}) {
            harness.onStart = body -> atStart ? end : TaskStepHarness.running();
            harness.onStatus = body -> end;

            Direct strict = step(true);
            Throwable failure = strict.failure();
            String text = failure.getMessage();
            if ("cancelled".equals(state)) {
                assertThat(failure, instanceOf(FlowInterruptedException.class));
                assertEquals(Result.ABORTED, ((FlowInterruptedException) failure).getResult());
                text = ((FlowInterruptedException) failure).getCauses().get(0).getShortDescription();
            } else {
                assertThat(failure, instanceOf(AbortException.class));
            }
            for (String want : texts) {
                assertThat(text, containsString(want));
            }
            assertFalse(state + " removes the entry", strict.hasEntry());

            Direct lenient = step(false);
            assertEquals("propagate: false returns the handle", state, stateOf(lenient));
            assertFalse(lenient.hasEntry());
        }
    }

    /** The build sees the end states as Jenkins results. */
    @Test
    public void endStatesOfABuild() throws Exception {
        harness.onStatus = body -> TaskStepHarness.state("cancelled", "");
        WorkflowRun denied = TaskStepHarness.build(j, "denied", "varroa.agentTask(task: 'review')");
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(denied));
        j.assertLogContains("of the task review is cancelled", denied);

        harness.onStatus = body -> TaskStepHarness.state("skipped", "\"skip_reason\":\"kill_switch\"");
        WorkflowRun skipped = TaskStepHarness.build(j, "skipped",
                "def h = varroa.agentTask(task: 'review', propagate: false); echo \"${h.state} by ${h.skipReason}\"");
        j.assertBuildStatusSuccess(j.waitForCompletion(skipped));
        j.assertLogContains("skipped by kill_switch", skipped);
    }

    /** `RUN_ENDED` interrupts the step for both values of propagate. */
    @Test
    public void endStatesOfTheLedger() throws Exception {
        harness.onStatus = body -> TaskStepHarness.reason("RUN_ENDED");
        for (boolean propagate : new boolean[] {true, false}) {
            Direct step = step(propagate);
            Throwable failure = step.failure();
            assertThat(failure, instanceOf(FlowInterruptedException.class));
            assertThat(((FlowInterruptedException) failure).getCauses().get(0).getShortDescription(),
                    containsString("Varroa ended the run of this build"));
            assertFalse(step.hasEntry());
        }
    }

    /** The recorder names a cause of the ledger, and the step adds only a cause of the job. */
    @Test
    public void unknownClass() throws Exception {
        harness.onStart = body -> TaskStepHarness.reason("BUILD_CLASS_UNKNOWN");
        run.addAction(new VarroaProvenanceAction(VarroaProvenanceAction.Code.SCM_REFSPEC));
        String remedy = VarroaProvenanceAction.text(VarroaProvenanceAction.Code.SCM_REFSPEC);

        String own = step(false).failure().getMessage();
        assertThat(own, containsString("the text of the recorder"));
        assertThat(own, containsString(remedy.substring(0, remedy.length() - 1)));

        for (Cause cause : new Cause[] {new VarroaReplayCause("source-run"),
            new VarroaRestartCause("source-run", "stage")}) {
            CauseAction causes = new CauseAction(cause);
            run.addAction(causes);
            String text = step(false).failure().getMessage();
            assertThat(text, containsString("the text of the recorder"));
            assertThat(text, not(containsString("SCM")));
            assertThat(text, not(containsString("refspec")));
            run.removeAction(causes);
        }
    }

    /** A cell with the feature off, a turn-off during a wait, and a turn-off during a cancel. */
    @Test
    public void featureOff() throws Exception {
        for (Reply off : new Reply[] {TaskStepHarness.reason("FEATURE_OFF"), new Reply(404, "404 page not found\n")}) {
            harness.onStart = body -> off;
            Direct start = step(false);
            assertThat(start.failure().getMessage(), containsString("agentTasks.enabled"));
            assertFalse(start.hasEntry());

            harness.onStart = body -> TaskStepHarness.running();
            harness.onStatus = body -> off;
            Direct wait = step(false);
            assertThat(wait.failure().getMessage(), containsString("agentTasks.enabled"));
            assertFalse(wait.hasEntry());
            assertEquals("a turn-off cancels nothing", 0, harness.cancels().size());

            harness.onStatus = body -> TaskStepHarness.running();
            harness.onCancel = body -> off;
            WorkflowRun stopped = TaskStepHarness.build(j, "stopped-" + off.status, "varroa.agentTask(task: 'review')");
            TaskStepHarness.await("wait", () -> harness.statuses().size() > 2);
            stopped.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(stopped));
            j.assertLogContains("agentTasks.enabled", stopped);
            assertEquals(0, VarroaTaskWaitAction.entries(stopped).size());
            harness.stub.requests.clear();
        }
    }
}
