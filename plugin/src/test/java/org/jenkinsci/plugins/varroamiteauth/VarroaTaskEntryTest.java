package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

/** The wait entry goes only when no request can be on its way to the recorder. */
public class VarroaTaskEntryTest {

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    private static void stopPusher(WorkflowRun run, String cause) throws Exception {
        RunStatePusher.checkpoint(run, TaskStepHarness.RUN_ID, run.getExecution());
        if (RunStatePusher.CAUSE_STATE_DROPPED.equals(cause)) {
            RunStatePusher.drop(run, TaskStepHarness.RUN_ID);
            return;
        }
        TaskStepHarness.await("stop of the pusher",
                () -> cause.equals(RunStatePusher.stopCauseOf(run, TaskStepHarness.RUN_ID)));
    }

    /** A build with a stopped pusher starts nothing, and its step leaves no entry. */
    @Test
    public void refusedCheckpoint() throws Throwable {
        for (Map.Entry<String, String> stop : Map.of("state-cap", "the state is too large",
                "foreign-run", "another cell owns the run", "state-dropped", "a value of the secrets engine").entrySet()) {
            then(j -> {
                WorkflowRun run = TaskStepHarness.idleBuild(j, "refused-" + stop.getKey());
                if (!RunStatePusher.CAUSE_STATE_DROPPED.equals(stop.getKey())) {
                    harness.stub.refuseRunState(stop.getKey());
                }
                stopPusher(run, stop.getKey());
                Direct step = TaskStepHarness.direct(run).started();

                String message = step.failure().getMessage();
                assertThat(message, containsString(stop.getKey()));
                assertThat(message, containsString(stop.getValue()));
                assertEquals(0, harness.starts().size());
                assertFalse("no request left, so the entry goes", step.hasEntry());
                run.doKill();
            });
        }
    }

    /**
     * A later drop keeps an admitted start, and a report on its way still admits one: a pusher that stops
     * after the checkpoint does not end the step.
     */
    @Test
    public void refusedCheckpointEndsNoStartWithACheckpoint() throws Throwable {
        then(j -> {
            CountDownLatch dropped = new CountDownLatch(1);
            harness.onStart = body -> dropped.getCount() > 0
                    ? TaskStepHarness.reason("NOT_READY") : TaskStepHarness.completed(null);
            WorkflowRun run = TaskStepHarness.idleBuild(j, "late-drop");
            Direct step = TaskStepHarness.direct(run).started();
            TaskStepHarness.await("start", () -> harness.starts().size() > 1);

            stopPusher(run, RunStatePusher.CAUSE_STATE_DROPPED);
            int before = harness.starts().size();
            TaskStepHarness.await("start after the drop", () -> harness.starts().size() > before + 2);
            dropped.countDown();

            assertEquals("completed", ((Map<?, ?>) step.outcome.get(60, TimeUnit.SECONDS)).get("state"));
        });
    }

    /** The state is dropped after the checkpoint, no report satisfies it, and the failure names the drop. */
    @Test
    public void refusedCheckpointNamesALateDropAtTheLimit() throws Throwable {
        then(j -> {
            TaskStepHarness.limit(3000);
            harness.onStart = body -> TaskStepHarness.reason("NOT_READY");
            WorkflowRun run = TaskStepHarness.idleBuild(j, "late-drop-limit");
            Direct step = TaskStepHarness.direct(run).started();
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            stopPusher(run, RunStatePusher.CAUSE_STATE_DROPPED);

            String message = step.failure().getMessage();
            assertThat(message, containsString("NOT_READY"));
            assertThat(message, containsString("state-dropped"));
            assertTrue("a request left, so the entry stays", step.hasEntry());
        });
    }

    /** The recorder admits, the answer is lost, Jenkins restarts, and the limit ends the step. The entry stays. */
    @Test
    public void lostAnswerThenRestore() throws Throwable {
        then(j -> {
            harness.onStart = body -> null;
            WorkflowRun run = TaskStepHarness.build(j, "lost", "varroa.agentTask(task: 'review')");
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            assertEquals(1, VarroaTaskWaitAction.entries(run).size());
        });
        String stepId = harness.starts().get(0).getString("step_id");
        then(j -> {
            TaskStepHarness.limit(1500);
            harness.onCancel = body -> null;
            WorkflowRun run = TaskStepHarness.loaded(j, "lost");
            // The step fails, and the build stays alive after it for the work.
            j.waitForMessage("the start did not end in", run);
            assertEquals(stepId, VarroaTaskWaitAction.entries(run).get(0).executionId);
        });
        assertEquals("one key", 1, harness.starts().stream().map(s -> s.getString("step_id")).distinct().count());
    }

    /**
     * A request that can have left Jenkins keeps the entry: the state is dropped at the load, the restored
     * step gets no checkpoint and fails, and the periodic work cancels the key.
     */
    @Test
    public void aRestoredStartWithNoCheckpointIsCancelled() throws Throwable {
        then(j -> {
            harness.onStart = body -> null;
            TaskStepHarness.build(j, "dropped", "try { varroa.agentTask(task: 'review') } catch (e) { echo e.message }\n"
                    + "sleep 3600");
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
        });
        int sent = harness.starts().size();
        TaskStepHarness.dropAtLoad(sessions, "dropped");
        // A restart of Jenkins gives the pusher another epoch, so the saved checkpoint is of no use.
        RunStatePusher.setEpochForTesting(77L);
        then(j -> {
            harness.onCancel = body -> TaskStepHarness.running();
            WorkflowRun run = TaskStepHarness.loaded(j, "dropped");
            j.waitForMessage("state-dropped", run);
            TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            run.doKill();
        });
        assertEquals("the restored step sends no start", sent, harness.starts().size());
        assertEquals(harness.starts().get(0).getString("step_id"), harness.cancels().get(0).getString("step_id"));
    }
}
