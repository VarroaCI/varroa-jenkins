package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import hudson.model.Result;

import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

/** A start with {@code wait: false}: the step returns its handle when the task run started. */
public class VarroaAgentTaskNoWaitTest {

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    private static String stateOf(Direct step) throws Exception {
        return String.valueOf(((Map<?, ?>) step.outcome.get(60, TimeUnit.SECONDS)).get("state"));
    }

    /** The step polls until the task run started, returns the handle, and sends nothing after that. */
    @Test
    public void noWaitLetsTheBuildContinue() throws Throwable {
        harness.onStart = body -> TaskStepHarness.pending();
        harness.onStatus = body -> harness.statuses().size() < 3 ? TaskStepHarness.pending() : TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", "stage('ask') {\n"
                    + "  def h = varroa.agentTask(task: 'review', wait: false)\n"
                    + "  echo \"got ${h.state} ${h.runId} ${h.url} ${h.exitCode} ${h.endedAt}\"\n}");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("got running " + TaskStepHarness.TASK_RUN + " http://varroa.test/r null null", run);
            j.assertLogContains("the task run " + TaskStepHarness.TASK_RUN + " of the task review is running", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals(1, harness.starts().size());
        assertFalse(harness.starts().get(0).getBoolean("wait"));
        assertEquals("the step does not wait for the end", 3, harness.statuses().size());
        assertEquals("the end of the build cancels nothing", 0, harness.cancels().size());
    }

    /** Each state of a task run that started gives the handle. A skipped start and a failed admission give none. */
    @Test
    public void noWaitReturnsEachStateOfAStartedRun() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            for (String state : List.of("running", "waiting_approval", "completed", "failed", "expired", "cancelled")) {
                harness.onStart = body -> TaskStepHarness.state(state, "");
                Direct step = TaskStepHarness.directNoWait(run, true).started();
                assertEquals(state, stateOf(step));
                assertFalse(step.hasEntry());
            }
            harness.onStart = body -> TaskStepHarness.state("skipped", "\"skip_reason\":\"daily_limit\"");
            assertThat(TaskStepHarness.directNoWait(run, true).started().failure().getMessage(),
                    containsString("skip reason daily_limit"));
            assertEquals("skipped", stateOf(TaskStepHarness.directNoWait(run, false).started()));
            for (String admission : List.of("refused", "start_lost")) {
                harness.onStart = body -> TaskStepHarness.row(admission, "");
                assertThat(TaskStepHarness.directNoWait(run, false).started().failure().getMessage(),
                        containsString("the start is " + admission));
            }
        });
    }

    /** An outage of the polls is longer than each limit of the step, and the step then returns the handle. */
    @Test
    public void noWaitLastsThroughAnOutage() throws Throwable {
        harness.onStart = body -> TaskStepHarness.pending();
        AtomicInteger polls = new AtomicInteger();
        // The delay before each poll is DELAY_MILLIS, so these polls take two times the limit.
        CountDownLatch outageEnds = new CountDownLatch(21);
        then(j -> {
            TaskStepHarness.limit(10 * TaskStepHarness.DELAY_MILLIS);
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            Reply[] outage = {TaskStepHarness.code("UNAVAILABLE"), TaskStepHarness.reason("THROTTLED"), null};
            harness.onStatus = body -> {
                outageEnds.countDown();
                return outage[polls.getAndIncrement() % outage.length];
            };
            Direct step = TaskStepHarness.directNoWait(run, true).started();
            assertTrue(outageEnds.await(60, TimeUnit.SECONDS));
            assertFalse("an outage does not end an admitted start", step.outcome.isDone());
            harness.onStatus = body -> TaskStepHarness.running();
            assertEquals("running", stateOf(step));
        });
    }

    /** An abort before the handle sends the cancel of the start, and `NOT_WAITED` ends the step. */
    @Test
    public void noWaitIsAbortedBeforeTheHandle() throws Throwable {
        harness.onStart = body -> TaskStepHarness.pending();
        harness.onStatus = body -> TaskStepHarness.pending();
        harness.onCancel = body -> TaskStepHarness.reason("NOT_WAITED");
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review', wait: false)");
            TaskStepHarness.await("poll", () -> !harness.statuses().isEmpty());
            run.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            j.assertLogContains(TaskStepHarness.NOT_CANCELLED, run);
            j.assertLogNotContains("NOT_WAITED", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals(1, harness.cancels().size());
        assertFalse(harness.cancels().get(0).has("join_id"));
    }

    /** A restart before the handle keeps the argument, so the step still returns at the start of the task run. */
    @Test
    public void noWaitSurvivesARestart() throws Throwable {
        harness.onStart = body -> TaskStepHarness.pending();
        harness.onStatus = body -> TaskStepHarness.pending();
        then(j -> TaskStepHarness.copyIn(TaskStepHarness.build(j, "alpha",
                "echo 'got ' + varroa.agentTask(task: 'review', wait: false).state"), Phase.ADMITTED));
        harness.onStatus = body -> TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("got running", run);
        });
        assertEquals(1, harness.starts().size());
    }

    /** A recorder of an earlier version refuses the argument. The text names the argument and the recorder. */
    @Test
    public void oldRecorder() throws Throwable {
        harness.onStart = body -> TaskStepHarness.reason("INVALID_REQUEST");
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review', wait: false)");
            j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
            j.assertLogContains("A recorder of an earlier version refuses `wait: false`.", run);
            j.assertLogContains("INVALID_REQUEST", run);
            assertEquals("a refusal removes the entry", 0, VarroaTaskWaitAction.entries(run).size());

            Direct waited = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "beta")).started();
            assertFalse(waited.failure().getMessage().contains("earlier version"));
        });
        assertEquals(2, harness.starts().size());
        assertEquals(0, harness.cancels().size());
    }
}
