package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.SettableFuture;

import hudson.model.Computer;
import hudson.model.Result;

import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicInteger;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

import net.sf.json.JSONObject;

/** The durable order of a start: the save of the program, the checkpoint, and then the first request. */
public class VarroaAgentTaskStartTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() throws Exception {
        harness.start(tmp.getRoot().toPath());
    }

    @After
    public void tearDown() {
        harness.stop();
    }

    /** `start()` waits for no program save and no network call. No request goes out before the save. */
    @Test
    public void durableStartWaitsForTheSave() throws Exception {
        CountDownLatch answers = new CountDownLatch(1);
        harness.onStart = body -> {
            awaitQuietly(answers);
            return TaskStepHarness.completed(null);
        };
        List<SettableFuture<Void>> saves = new ArrayList<>();
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        Direct step = TaskStepHarness.direct(run, true, () -> {
            SettableFuture<Void> save = SettableFuture.create();
            synchronized (saves) {
                saves.add(save);
            }
            return save;
        });

        step.started();

        String stepId = step.execution.taskStepId();
        assertThat("the build record on disk holds the entry", TaskStepHarness.buildRecord(run), containsString(stepId));
        Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
        assertEquals("a request left before the save of the program", 0, harness.starts().size());
        assertEquals("the checkpoint waits for the first save", 1, count(saves));

        first(saves, 0).set(null);
        TaskStepHarness.await("save of the checkpoint", () -> count(saves) == 2);
        Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
        assertEquals("a request left before the save of the checkpoint", 0, harness.starts().size());

        first(saves, 1).set(null);
        TaskStepHarness.await("start", () -> harness.starts().size() == 1);
        answers.countDown();
        step.outcome.get();
    }

    /** A failed save starts nothing. */
    @Test
    public void durableStartFailsWithTheErrorOfTheSave() throws Exception {
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha"), true,
                () -> Futures.immediateFailedFuture(new IOException("the disk is full"))).started();

        assertThat(step.failure().getMessage(), containsString("the disk is full"));
        assertEquals(0, harness.starts().size());
        assertFalse("no request left, so the entry goes", step.hasEntry());
    }

    /** The save never ends, and the step fails at its limit with no request. */
    @Test
    public void stalledSave() throws Exception {
        assertEquals("the limit in production", TaskStepHarness.TWO_MINUTES, VarroaPollPolicy.TASK_LIMIT_MILLIS);
        TaskStepHarness.limit(1500);
        SettableFuture<Void> save = SettableFuture.create();
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha"), true, () -> save).started();

        assertThat(step.failure().getMessage(), containsString("the save of the program"));
        save.set(null);
        Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
        assertEquals("a late save sends nothing", 0, harness.starts().size());
        assertFalse(step.hasEntry());
    }

    /** The save of the program throws and gives no future. No request left, so no entry stays. */
    @Test
    public void startFailsWhenTheSaveThrows() throws Exception {
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha"), true, () -> {
            throw new IllegalStateException("no save");
        }).started();
        assertThat(step.failure().getMessage(), containsString("the save of the program failed"));
        assertFalse(step.hasEntry());
        assertEquals(0, harness.starts().size());
    }

    /** A push that never completes starts nothing. An outage of the recorder ends a start. Each repeat is the same request. */
    @Test
    public void durableStartRepeatsOneRequestToTheLimit() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (Reply answer : new Reply[] {TaskStepHarness.reason("NOT_READY"), TaskStepHarness.reason("THROTTLED"),
            TaskStepHarness.code("UNAVAILABLE"), null}) {
            TaskStepHarness.limit(1500);
            harness.stub.requests.clear();
            harness.onStart = body -> answer;
            AtomicInteger saves = new AtomicInteger();
            Direct step = TaskStepHarness.direct(run, false, () -> {
                saves.incrementAndGet();
                return Futures.immediateFuture(null);
            }).started();

            String message = step.failure().getMessage();
            assertThat(message, containsString(answer == null ? "no answer"
                    : answer.body.contains("NOT_READY") ? "NOT_READY"
                    : answer.body.contains("THROTTLED") ? "THROTTLED" : "UNAVAILABLE"));
            List<String> sent = harness.stub.bodiesFor(MiteLoopbackClient.TASK_START_PATH);
            assertTrue("the step repeats the start, sent " + sent.size(), sent.size() > 2);
            assertEquals("each repeat is the same request", 1, sent.stream().distinct().count());
            assertEquals("a repeat takes no new save", 2, saves.get());
            assertTrue("the recorder can have the request, so the entry stays", step.hasEntry());
        }
    }

    /** A callback that arrives after a stop sends no start. */
    @Test
    public void aStopDuringTheSaveSendsNoStart() throws Exception {
        SettableFuture<Void> save = SettableFuture.create();
        Direct step = TaskStepHarness.direct(TaskStepHarness.idleBuild(j, "alpha"), true, () -> save).started();
        harness.onCancel = body -> TaskStepHarness.row("cancelled", "");

        step.execution.stop(new InterruptedException("stopped"));
        save.set(null);

        assertEquals("stopped", step.failure().getMessage());
        Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
        assertEquals(0, harness.starts().size());
        assertEquals(1, harness.cancels().size());
    }

    @Test
    public void failedAdmissions() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (String admission : List.of("refused", "start_lost", "cancelled")) {
            harness.onStart = body -> TaskStepHarness.row(admission, "\"admission_reason\":\"TASK_NOT_AVAILABLE\"");
            Direct step = TaskStepHarness.direct(run, false, () -> Futures.immediateFuture(null)).started();

            String message = step.failure().getMessage();
            assertThat(message, containsString(admission));
            assertThat(message, containsString("Check the name of the task"));
            assertFalse(admission + " removes the entry", step.hasEntry());
        }
        assertEquals("a failed admission has no second start", 3, harness.starts().size());
    }

    /** The entry is in the checkpoint: the recorder admits a start only when its two files arrived. */
    @Test
    public void durableStartHasItsEntryInTheCheckpoint() throws Exception {
        harness.onStart = body -> harness.holdsCheckpoint(body)
                ? TaskStepHarness.running() : TaskStepHarness.reason("NOT_READY");
        harness.onStatus = body -> TaskStepHarness.completed(null);

        WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review')");
        j.assertBuildStatusSuccess(j.waitForCompletion(run));

        JSONObject start = harness.starts().get(0);
        String stepId = start.getString("step_id");
        assertEquals(UUID.fromString(stepId).toString(), stepId);
        for (String file : List.of(RunStatePusher.BUILD_XML, RunStatePusher.PROGRAM_DAT)) {
            assertThat(file, harness.pushed(file, start.getLong("state_epoch"), start.getLong("state_generation")),
                    containsString(stepId));
        }
        assertEquals("one key", 1, harness.starts().stream().map(s -> s.getString("step_id")).distinct().count());
    }

    /** A retry is a new start. Two parallel calls keep their own task runs. */
    @Test
    public void eachCallHasItsOwnStepId() throws Exception {
        AtomicInteger calls = new AtomicInteger();
        harness.onStart = body -> calls.incrementAndGet() == 1
                ? TaskStepHarness.state("failed", "\"exit_code\":2") : TaskStepHarness.completed(null);
        WorkflowRun retried = TaskStepHarness.build(j, "retried", "retry(2) { varroa.agentTask(task: 'review') }");
        j.assertBuildStatusSuccess(j.waitForCompletion(retried));
        assertEquals(2, harness.starts().size());
        assertNotEquals(harness.starts().get(0).getString("step_id"), harness.starts().get(1).getString("step_id"));

        harness.stub.requests.clear();
        harness.onStart = body -> TaskStepHarness.completed("\"" + body.getJSONObject("inputs").getString("part") + "\"");
        WorkflowRun parallel = TaskStepHarness.build(j, "parallel", "parallel(\n"
                + "  a: { echo 'a got ' + varroa.agentTask(task: 'review', inputs: [part: 'one']).result },\n"
                + "  b: { echo 'b got ' + varroa.agentTask(task: 'review', inputs: [part: 'two']).result })");
        j.assertBuildStatusSuccess(j.waitForCompletion(parallel));
        j.assertLogContains("a got one", parallel);
        j.assertLogContains("b got two", parallel);
        assertEquals(2, harness.starts().stream().map(s -> s.getString("step_id")).distinct().count());
    }

    /** Many builds wait on one cell. */
    @Test
    public void fiftyWaitingStepsUseNoExecutor() throws Exception {
        WorkflowJob job = TaskStepHarness.job(j, "waiting", "varroa.agentTask(task: 'review')");
        List<WorkflowRun> runs = new ArrayList<>();
        for (int i = 0; i < 50; i++) {
            // Two items of one job with equal actions join in the queue, and each run id differs.
            runs.add(TaskStepHarness.build(job, UUID.randomUUID().toString()));
        }
        TaskStepHarness.await("fifty waits",
                () -> harness.statuses().stream().map(s -> s.getString("step_id")).distinct().count() == 50);

        for (Computer computer : j.jenkins.getComputers()) {
            assertTrue("an executor is busy", computer.getExecutors().stream().allMatch(e -> e.isIdle()));
        }
        WorkflowRun other = TaskStepHarness.build(j, "other", "node { echo 'it runs' }");
        j.assertBuildStatus(Result.SUCCESS, j.waitForCompletion(other));

        harness.onStatus = body -> TaskStepHarness.completed(null);
        for (WorkflowRun run : runs) {
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
        }
        assertEquals(50, harness.starts().size());
        assertNull("no step was stopped", harness.cancels().stream().findAny().orElse(null));
    }

    private static int count(List<?> list) {
        synchronized (list) {
            return list.size();
        }
    }

    private static <T> T first(List<T> list, int index) {
        synchronized (list) {
            return list.get(index);
        }
    }

    private static void awaitQuietly(CountDownLatch latch) {
        try {
            latch.await();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }
}
