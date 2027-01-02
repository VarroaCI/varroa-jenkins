package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.google.common.util.concurrent.SettableFuture;

import hudson.model.Result;

import java.util.List;
import java.util.stream.Collectors;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/**
 * The stop of a join. Each cancel holds the id of the join. A cancel with no id is the stop of the start,
 * and the task run then continues with no waiter. {@link TaskStepHarness} refuses such a cancel.
 */
public class VarroaAgentTaskJoinStopTest {

    private static final String KILL_GRACE = WorkflowRun.class.getName() + ".killGracePeriod";
    private static final String JOIN = TaskStepHarness.HANDLE + "h.join()";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() {
        System.setProperty(KILL_GRACE, "PT15S");
    }

    @After
    public void tearDown() {
        System.clearProperty(KILL_GRACE);
    }

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    /** Fails unless each cancel is the stop of the join {@code joinId}. */
    private void assertCancels(String joinId) {
        assertFalse(harness.cancels().isEmpty());
        for (JSONObject cancel : harness.cancels()) {
            assertEquals(joinId, cancel.getString("join_id"));
            assertEquals(TaskStepHarness.STARTED_STEP, cancel.getString("step_id"));
            assertFalse(cancel.has("join"));
        }
    }

    private String joinId() {
        List<String> ids = harness.joins().stream().map(s -> s.getString("join_id")).distinct()
                .collect(Collectors.toList());
        assertEquals(ids.toString(), 1, ids.size());
        return ids.get(0);
    }

    @Test
    public void joinStopBeforeTheFirstStatus() throws Throwable {
        harness.onCancel = body -> TaskStepHarness.reason("NOT_WAITED");
        then(j -> {
            SettableFuture<Void> save = SettableFuture.create();
            Direct join = TaskStepHarness.directJoin(TaskStepHarness.idleBuild(j, "alpha"), () -> save).started();
            join.execution.stop(new InterruptedException("stopped"));
            assertEquals("stopped", join.failure().getMessage());
            assertCancels(join.execution.taskStepId());
            assertFalse(join.hasEntry());
            save.set(null);
            Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
        });
        assertEquals("a stopped join sends no status", 0, harness.joins().size());
        assertEquals(1, harness.cancels().size());
    }

    /** A person aborts the build before the join takes effect. The log says that the stop cancels no task run. */
    @Test
    public void joinStopBeforeItTakesEffect() throws Throwable {
        harness.onStatus = body -> TaskStepHarness.reason("NOT_READY");
        harness.onCancel = body -> TaskStepHarness.reason("NOT_WAITED");
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", JOIN);
            TaskStepHarness.await("join", () -> !harness.joins().isEmpty());
            run.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            j.assertLogContains(TaskStepHarness.NOT_CANCELLED, run);
            j.assertLogNotContains("NOT_WAITED", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertCancels(joinId());
    }

    /** A person aborts the build after the join took effect. A lost reply repeats the same cancel. */
    @Test
    public void joinStopAfterItTookEffect() throws Throwable {
        harness.onCancel = body -> harness.cancels().size() < 3 ? null : TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", JOIN);
            TaskStepHarness.await("wait", () -> harness.joins().size() > 1);
            run.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            j.assertLogNotContains("Forcibly terminating", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals(3, harness.cancels().size());
        assertCancels(joinId());
    }

    /** A restart in the cancel sends the same cancel again, and the build then ends as aborted. */
    @Test
    public void joinStopContinuesAfterARestart() throws Throwable {
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", JOIN);
            TaskStepHarness.await("wait", () -> harness.joins().size() > 1);
            run.getExecutor().interrupt();
            TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
            TaskStepHarness.copyIn(run, Phase.CANCELLING);
        });
        int before = harness.cancels().size();
        int polls = harness.joins().size();
        harness.onCancel = body -> TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertTrue(harness.cancels().size() > before);
        assertEquals("a stopped join does not poll", polls, harness.joins().size());
        assertCancels(joinId());
    }

    /** Jenkins ends the join by force. The periodic work reads the id from the wait entry. */
    @Test
    public void joinStopAfterAForcedEnd() throws Throwable {
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", TaskStepHarness.HANDLE
                    + "try { timeout(time: 2, unit: 'SECONDS') { h.join() } } catch (e) { echo 'the script goes on' }\n"
                    + "sleep 3600");
            j.waitForMessage("the script goes on", run);
            assertEquals("a forced end leaves the entry", 1, VarroaTaskWaitAction.entries(run).size());
            int before = harness.cancels().size();
            harness.onCancel = body -> TaskStepHarness.running();
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            assertTrue("the work sent the last cancel", harness.cancels().size() > before);
            run.doKill();
            j.waitForCompletion(run);
        });
        assertCancels(joinId());
    }

    /** A failed admission, a task run that ended, and a join with no effect each end the stopped step. */
    @Test
    public void joinStopEndsOnEachAnswer() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            for (Reply answer : List.of(TaskStepHarness.row("refused", "\"admission_reason\":\"EXPIRED\""),
                    TaskStepHarness.completed(null), TaskStepHarness.reason("NOT_WAITED"),
                    TaskStepHarness.reason("NOT_FOUND"))) {
                harness.stub.requests.clear();
                harness.onCancel = body -> answer;
                Direct join = TaskStepHarness.directJoin(run).started();
                TaskStepHarness.await("wait", () -> !harness.joins().isEmpty());
                join.execution.stop(new InterruptedException("stopped"));
                assertEquals("stopped", join.failure().getMessage());
                assertFalse(join.hasEntry());
                assertEquals(1, harness.cancels().size());
                assertCancels(joinId());
            }
        });
    }
}
