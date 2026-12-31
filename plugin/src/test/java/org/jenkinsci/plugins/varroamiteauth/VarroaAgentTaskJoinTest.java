package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.hamcrest.Matchers.instanceOf;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertTrue;

import com.google.common.util.concurrent.SettableFuture;

import hudson.AbortException;
import hudson.model.Result;

import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.stream.Collectors;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.FlowInterruptedException;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/** The join of a started task run. */
public class VarroaAgentTaskJoinTest {

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    private Set<String> joinIds() {
        return harness.joins().stream().map(s -> s.getString("join_id")).collect(Collectors.toSet());
    }

    /** The handle survives a restart, and the join sends one id. Its checkpoint holds its wait entry. */
    @Test
    public void joinAfterARestart() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha",
                    "def h = varroa.agentTask(task: 'review', wait: false)\nsleep 10\n"
                            + "def r = h.join()\necho \"joined ${r.state} ${r.result.ok} ${r.runId}\"");
            j.waitForMessage("Sleeping for", run);
        });
        assertEquals(0, harness.statuses().size());
        List<Boolean> checkpoints = new CopyOnWriteArrayList<>();
        harness.onStatus = body -> {
            // The recorder compares the two files of the checkpoint before a join takes effect.
            checkpoints.add(harness.holdsCheckpoint(body));
            return checkpoints.contains(true) && checkpoints.size() > 3
                    ? TaskStepHarness.completed("{\"ok\":true}") : TaskStepHarness.running();
        };
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("joined completed true " + TaskStepHarness.TASK_RUN, run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        JSONObject join = harness.joins().get(0);
        String stepId = harness.starts().get(0).getString("step_id");
        assertEquals("the join has the key of the handle", stepId, join.getString("step_id"));
        assertNotEquals("the join has an id of its own", stepId, join.getString("join_id"));
        assertEquals("each poll holds the same id", 1, joinIds().size());
        assertEquals("each poll is a poll of the join", harness.statuses().size(), harness.joins().size());
        assertThat("the checkpoint holds the entry of the join",
                harness.pushed(RunStatePusher.BUILD_XML, join.getLong("state_epoch"), join.getLong("state_generation")),
                containsString("<executionId>" + join.getString("join_id")));
        assertEquals(0, harness.cancels().size());
    }

    /** A task run that ended as failed fails the build, and the text names the task. */
    @Test
    public void joinWaitsForTheTaskRun() throws Throwable {
        harness.onStatus = body -> harness.joins().size() < 3
                ? TaskStepHarness.running() : TaskStepHarness.state("failed", "\"exit_code\":2");
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha",
                    "def h = varroa.agentTask(task: 'review', wait: false)\nh.join()");
            j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
            j.assertLogContains("of the task review is failed (exit code 2)", run);
        });
        assertEquals(3, harness.joins().size());
    }

    /** `start()` of a join waits for no save and no network call. The entry comes first, then the save, then the request. */
    @Test
    public void joinBlocksNoThread() throws Throwable {
        CountDownLatch answers = new CountDownLatch(1);
        harness.onStatus = body -> {
            try {
                answers.await(60, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
            return TaskStepHarness.completed(null);
        };
        then(j -> {
            List<SettableFuture<Void>> saves = new CopyOnWriteArrayList<>();
            Direct join = TaskStepHarness.directJoin(TaskStepHarness.idleBuild(j, "alpha"), () -> {
                SettableFuture<Void> save = SettableFuture.create();
                saves.add(save);
                return save;
            }).started();
            assertThat(TaskStepHarness.buildRecord(join.run), containsString(join.execution.taskStepId()));
            Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
            assertEquals("a request left before the save of the program", 0, harness.joins().size());
            saves.get(0).set(null);
            TaskStepHarness.await("save of the checkpoint", () -> saves.size() == 2);
            Thread.sleep(10 * TaskStepHarness.DELAY_MILLIS);
            assertEquals("a request left before the save of the checkpoint", 0, harness.joins().size());
            saves.get(1).set(null);
            TaskStepHarness.await("join", () -> harness.joins().size() == 1);
            assertFalse(join.outcome.isDone());
            answers.countDown();
            join.outcome.get(60, TimeUnit.SECONDS);
        });
    }

    /** A restart before the answer repeats the same join, and a restart in the wait continues it. */
    @Test
    public void joinKeepsItsIdOverARestart() throws Throwable {
        harness.onStatus = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", TaskStepHarness.HANDLE + "echo 'joined ' + h.join().state");
            TaskStepHarness.await("join", () -> !harness.joins().isEmpty());
            TaskStepHarness.copyIn(run, Phase.STARTING);
        });
        harness.onStatus = body -> TaskStepHarness.running();
        then(j -> TaskStepHarness.copyIn(TaskStepHarness.loaded(j, "alpha"), Phase.LINKED));
        int before = harness.joins().size();
        // A cell that takes the build has another epoch. An effective join needs no new checkpoint.
        RunStatePusher.setEpochForTesting(77L);
        harness.onStatus = body -> TaskStepHarness.completed(null);
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("joined completed", run);
        });
        assertTrue(harness.joins().size() > before);
        assertEquals("one id over three processes", 1, joinIds().size());
        assertEquals(0, harness.cancels().size());
    }

    /** The recorder keeps the end of a task run after it deleted the session, so a late join still fails. */
    @Test
    public void joinOfAFailedTaskRunFails() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            for (Map.Entry<String, String> end : Map.of("failed", "\"exit_code\":3,\"error_code\":\"exit_nonzero\"",
                    "expired", "\"error_code\":\"approval_expired\"").entrySet()) {
                harness.onStatus = body -> TaskStepHarness.state(end.getKey(), end.getValue());
                Direct join = TaskStepHarness.directJoin(run).started();
                assertThat(join.failure(), instanceOf(AbortException.class));
                assertThat(join.failure().getMessage(), containsString("of the task review is " + end.getKey() + " ("));
                assertFalse(join.hasEntry());
            }
            harness.onStatus = body -> TaskStepHarness.state("cancelled", "");
            Throwable cancelled = TaskStepHarness.directJoin(run).started().failure();
            assertThat(cancelled, instanceOf(FlowInterruptedException.class));
            assertEquals(Result.ABORTED, ((FlowInterruptedException) cancelled).getResult());
        });
    }

    /** A failed admission and each refusal fail the join, and the text is the one of a join. */
    @Test
    public void joinFailsOnARefusal() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            for (Map.Entry<Reply, String> end : Map.of(
                    TaskStepHarness.row("refused", "\"admission_reason\":\"EXPIRED\""), "the start is refused (EXPIRED)",
                    TaskStepHarness.row("cancelled", ""), "the start is cancelled",
                    TaskStepHarness.reason("CAPPED"), "One task run takes at most 16 joins",
                    TaskStepHarness.reason("NOT_FOUND"), "NOT_FOUND",
                    TaskStepHarness.reason("INVALID_REQUEST"), "refuses `join()`").entrySet()) {
                harness.stub.requests.clear();
                harness.onStatus = body -> end.getKey();
                Direct join = TaskStepHarness.directJoin(run).started();
                assertThat(join.failure().getMessage(), containsString(end.getValue()));
                assertFalse(join.hasEntry());
                assertEquals("no repeat changes the answer", 1, harness.joins().size());
            }
            harness.stub.requests.clear();
            TaskStepHarness.limit(1000);
            harness.onStatus = body -> TaskStepHarness.reason("NOT_READY");
            Direct late = TaskStepHarness.directJoin(run).started();
            assertThat(late.failure().getMessage(), containsString("the join did not end in 1 seconds."
                    + " The step waited for the answer of the join, and the last answer is NOT_READY"));
            assertTrue("a request left, so the entry stays", late.hasEntry());
            assertTrue(harness.joins().size() > 1);
        });
    }

    /** A pusher that stopped before the join gives no checkpoint, so no request leaves and no entry stays. */
    @Test
    public void joinWithAStoppedPusherLeavesNoEntry() throws Throwable {
        for (Map.Entry<String, String> stop : Map.of("state-cap", "the state is too large",
                "foreign-run", "another cell owns the run", "state-dropped", "a value of the secrets engine").entrySet()) {
            then(j -> {
                WorkflowRun run = TaskStepHarness.idleBuild(j, "stopped-" + stop.getKey());
                if (!RunStatePusher.CAUSE_STATE_DROPPED.equals(stop.getKey())) {
                    harness.stub.refuseRunState(stop.getKey());
                }
                VarroaTaskEntryTest.stopPusher(run, stop.getKey());
                Direct join = TaskStepHarness.directJoin(run).started();
                assertThat(join.failure().getMessage(), containsString(stop.getValue()));
                assertFalse("no request left, so the entry goes", join.hasEntry());
                assertEquals(0, harness.joins().size());
                assertEquals(0, harness.cancels().size());
                run.doKill();
            });
        }
    }

    /** The build read an engine value after the start, so its state is dropped and a join has no checkpoint. */
    @Test
    public void joinAfterADropHasNoEffect() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha",
                    "def h = varroa.agentTask(task: 'review', wait: false)\nsleep 10\n"
                            + "try { h.join() } catch (e) { echo 'refused ' + e.message }\nsleep 7");
            j.waitForMessage("Sleeping for", run);
            RunStatePusher.drop(run, TaskStepHarness.RUN_ID);
            j.waitForMessage("refused varroaAgentTask", run);
            j.assertLogContains("state-dropped", run);
            // The build lives longer than one period of the work, which finds no entry.
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
        });
        assertEquals(0, harness.joins().size());
        assertEquals(0, harness.cancels().size());
    }

    /**
     * The timeout of one branch stops its own join. The other join took effect, and its answer was lost. The stub
     * keeps the entries as the recorder does: a stop of an effective join would cancel the task run.
     */
    @Test
    public void joinsOfOneHandleInTwoBranches() throws Throwable {
        Map<String, String> entries = new ConcurrentHashMap<>();
        AtomicBoolean cancelRequested = new AtomicBoolean();
        harness.onStatus = body -> {
            String id = body.getString("join_id");
            if (entries.isEmpty()) {
                entries.put(id, "effective");
                return null;
            }
            if ("stopped".equals(entries.get(id))) {
                return TaskStepHarness.row("cancelled", "");
            }
            // The request of the branch b is lost before the recorder, so it makes no entry.
            return "effective".equals(entries.get(id)) && entries.containsValue("stopped")
                    ? TaskStepHarness.completed(null) : null;
        };
        harness.onCancel = body -> {
            if ("effective".equals(entries.putIfAbsent(body.getString("join_id"), "stopped"))) {
                cancelRequested.set(true);
                return TaskStepHarness.running();
            }
            return TaskStepHarness.reason("NOT_WAITED");
        };
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", TaskStepHarness.HANDLE
                    + "parallel a: { echo 'a joined ' + h.join().state }, b: {\n"
                    + "  while (currentBuild.description != 'effective') { sleep 1 }\n"
                    + "  try { timeout(time: 5, unit: 'SECONDS') { h.join() } } catch (e) { echo 'b stopped' }\n}");
            TaskStepHarness.await("effective join of a", () -> !entries.isEmpty());
            String joinOfA = entries.keySet().iterator().next();
            run.setDescription("effective");
            TaskStepHarness.await("two joins", () -> joinIds().size() == 2);
            assertEquals("each join has its own entry", joinIds(), VarroaTaskWaitAction.entries(run).stream()
                    .map(e -> e.executionId).collect(Collectors.toSet()));
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("a joined completed", run);
            j.assertLogContains("b stopped", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
            assertEquals("the stop of b leaves the join of a", "effective", entries.get(joinOfA));
            assertEquals("each entry is the one of a join", joinIds(), entries.keySet());
            assertFalse("the stop of b cancels no task run", cancelRequested.get());
        });
        assertEquals("one join was stopped", 1, harness.cancels().size());
    }
}
