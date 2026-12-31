package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;

import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

/**
 * Compares the bytes of each request with the files that {@code TestStepContract} of the recorder sends.
 * A change of a field in the plugin alone therefore fails here, and a change in the recorder alone
 * fails there. {@code -Dvarroa.record=true} writes the files again.
 */
public class VarroaAgentTaskContractTest {

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private String newest(String path) {
        return harness.stub.bodiesFor(path).get(harness.stub.bodiesFor(path).size() - 1);
    }

    @Test
    public void eachRequestHasTheBytesOfItsFile() throws Throwable {
        RunStatePusher.setEpochForTesting(200L);
        harness.onStart = body -> null;
        harness.session(sessions, tmp.getRoot().toPath(), j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", "stage('review') {\n"
                    + "  varroa.agentTask(task: 'review', inputs: [pr: '7', title: 'A \"quoted\" title'])\n}");
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            TaskStepHarness.copyIn(run, Phase.STARTING);
        });
        TaskStepHarness.assertContract("start.json", newest(MiteLoopbackClient.TASK_START_PATH));

        RunStatePusher.setEpochForTesting(100L);
        harness.onStart = body -> body.getLong("state_epoch") == 100L ? TaskStepHarness.running() : null;
        harness.onCancel = body -> TaskStepHarness.running();
        harness.session(sessions, tmp.getRoot().toPath(), j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            TaskStepHarness.await("poll", () -> !harness.statuses().isEmpty());
            TaskStepHarness.await("executor", () -> run.getExecutor() != null);
            run.getExecutor().interrupt();
            j.waitForCompletion(run);
        });
        TaskStepHarness.assertContract("start_after_move.json", newest(MiteLoopbackClient.TASK_START_PATH));
        TaskStepHarness.assertContract("status.json", newest(MiteLoopbackClient.TASK_STATUS_PATH));
        TaskStepHarness.assertContract("cancel.json", newest(MiteLoopbackClient.TASK_CANCEL_PATH));
    }

    /** The start of a task that another tenant exports. */
    @Test
    public void theQualifiedStartHasTheBytesOfItsFile() throws Throwable {
        RunStatePusher.setEpochForTesting(200L);
        harness.session(sessions, tmp.getRoot().toPath(), j -> {
            harness.onStart = body -> TaskStepHarness.completed(null);
            j.assertBuildStatusSuccess(j.waitForCompletion(
                    TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'beta/review')")));
        });
        TaskStepHarness.assertContract("start_qualified.json", newest(MiteLoopbackClient.TASK_START_PATH));
    }

    /** The start with no wait, the join of its handle, and the stop of that join. */
    @Test
    public void eachRequestOfAJoinHasTheBytesOfItsFile() throws Throwable {
        RunStatePusher.setEpochForTesting(200L);
        harness.session(sessions, tmp.getRoot().toPath(), j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha",
                    "varroa.agentTask(task: 'review', wait: false).join()");
            TaskStepHarness.await("join", () -> !harness.joins().isEmpty());
            TaskStepHarness.await("executor", () -> run.getExecutor() != null);
            run.getExecutor().interrupt();
            j.waitForCompletion(run);
        });
        TaskStepHarness.assertContract("start_no_wait.json", newest(MiteLoopbackClient.TASK_START_PATH));
        TaskStepHarness.assertContract("join.json", newest(MiteLoopbackClient.TASK_STATUS_PATH));
        TaskStepHarness.assertContract("cancel_join.json", newest(MiteLoopbackClient.TASK_CANCEL_PATH));
        assertEquals("the join has the key of the start",
                harness.starts().get(0).getString("step_id"), harness.joins().get(0).getString("step_id"));
    }
}
