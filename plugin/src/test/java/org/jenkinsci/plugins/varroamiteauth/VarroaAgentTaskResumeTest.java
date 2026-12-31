package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import hudson.model.Result;

import java.lang.reflect.Field;
import java.lang.reflect.Modifier;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

import jenkins.model.CauseOfInterruption;

import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Copy;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.FlowInterruptedException;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/** The resume of an agent task step from each saved phase, on a second start of Jenkins. */
public class VarroaAgentTaskResumeTest {

    private static final String STEP = "varroa.agentTask(task: 'review')";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    private static List<String> stepIds(List<JSONObject> requests) {
        return requests.stream().map(r -> r.getString("step_id")).distinct().toList();
    }

    /** A step that resumes keeps its task run. The wait needs no second start. */
    @Test
    public void resumedStepKeepsItsTaskRun() throws Throwable {
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "linked", STEP);
            TaskStepHarness.copyIn(run, Phase.LINKED);
        });
        then(j -> {
            harness.stub.requests.removeIf(r -> r.path.equals(MiteLoopbackClient.TASK_STATUS_PATH));
            harness.onStatus = body -> TaskStepHarness.completed(null);
            j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, "linked")));
        });
        assertEquals("one start", 1, harness.starts().size());
        assertEquals(stepIds(harness.starts()), stepIds(harness.statuses()));
        assertEquals(0, harness.cancels().size());
    }

    /** A restart during the start repeats the same request, and a move gives a new checkpoint. */
    @Test
    public void resumedStepTakesACheckpointOfItsProcess() throws Throwable {
        RunStatePusher.setEpochForTesting(200L);
        harness.onStart = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "moved", STEP);
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            TaskStepHarness.copyIn(run, Phase.STARTING);
        });
        String first = harness.stub.bodiesFor(MiteLoopbackClient.TASK_START_PATH).get(0);
        harness.stub.requests.clear();

        // The pusher of the present process has the epoch of the saved checkpoint.
        RunStatePusher.setEpochForTesting(200L);
        then(j -> TaskStepHarness.await("start", () -> !harness.starts().isEmpty()));
        assertEquals("the same request", first, harness.stub.bodiesFor(MiteLoopbackClient.TASK_START_PATH).get(0));
        harness.stub.requests.clear();

        // The epoch of another cell can be lower.
        RunStatePusher.setEpochForTesting(100L);
        harness.onStart = body -> harness.holdsCheckpoint(body)
                ? TaskStepHarness.completed(null) : TaskStepHarness.reason("NOT_READY");
        then(j -> j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, "moved"))));
        assertTrue(harness.starts().stream().allMatch(s -> s.getLong("state_epoch") == 100L));
        assertEquals(List.of(JSONObject.fromObject(first).getString("step_id")), stepIds(harness.starts()));
    }

    /** The save of the checkpoint numbers is not in the restored copy. */
    @Test
    public void resumedStepWithNoSavedCheckpointTakesOne() throws Throwable {
        CountDownLatch hold = new CountDownLatch(1);
        String[] stepId = new String[1];
        then(j -> {
            RunStatePusher held = mock(RunStatePusher.class);
            when(held.checkpoint(any())).thenAnswer(i -> {
                hold.await();
                return RunStatePusher.Checkpoint.refused("held");
            });
            RunStatePusher.putForTesting(TaskStepHarness.RUN_ID, held);
            WorkflowRun run = TaskStepHarness.build(j, "early", STEP);
            TaskStepHarness.copyIn(run, Phase.STARTING);
            stepId[0] = VarroaTaskWaitAction.entries(run).get(0).stepId;
        });
        assertEquals(0, harness.starts().size());
        harness.onStart = body -> TaskStepHarness.completed(null);
        then(j -> j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, "early"))));
        hold.countDown();
        assertEquals(List.of(stepId[0]), stepIds(harness.starts()));
        assertTrue(harness.starts().get(0).getLong("state_generation") >= 1);
    }

    /**
     * A resume begins the time limit of the start again. The saved limit is long gone, so a resume that keeps
     * it ends the step before its request. A resume with no limit never ends the step.
     */
    @Test
    public void resumedStartBeginsItsLimitAgain() throws Throwable {
        harness.onStart = body -> null;
        RunStatePusher.setEpochForTesting(200L);
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "late", STEP);
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            VarroaAgentTaskExecution step = TaskStepHarness.executionOf(run);
            field("deadlineMillis").setLong(step, 1L);
            step.getContext().saveState().get(30, TimeUnit.SECONDS);
        });
        RunStatePusher.setEpochForTesting(100L);
        harness.start(tmp.getRoot().toPath());
        // The build resumes while Jenkins starts, so the limit comes first.
        TaskStepHarness.limit(1500);
        try {
            sessions.then(j -> {
                WorkflowRun run = TaskStepHarness.loaded(j, "late");
                j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
                j.assertLogContains("the start did not end in", run);
            });
        } finally {
            harness.stop();
        }
        assertTrue("the resumed step sent its start",
                harness.starts().stream().anyMatch(start -> start.getLong("state_epoch") == 100L));
    }

    /**
     * A restart between a stop and the answer of its cancel keeps the result of the interruption and the person.
     * Jenkins writes the person to the log at the abort itself, so the test reads the failure of the program.
     */
    @Test
    public void resumedCancelKeepsTheResultAndTheUser() throws Throwable {
        harness.onCancel = body -> null;
        Map<String, Result> results = Map.of("user", Result.ABORTED, "superseded", Result.NOT_BUILT);
        then(j -> {
            for (Map.Entry<String, Result> stop : results.entrySet()) {
                WorkflowRun run = TaskStepHarness.build(TaskStepHarness.job(j, stop.getKey(), STEP), "run-of-" + stop.getKey());
                TaskStepHarness.copyIn(run, Phase.LINKED);
                run.getExecutor().interrupt(stop.getValue(), new CauseOfInterruption.UserInterruption("alice"));
                TaskStepHarness.copyIn(run, Phase.CANCELLING);
            }
        });
        harness.onCancel = body -> TaskStepHarness.running();
        then(j -> {
            for (Map.Entry<String, Result> stop : results.entrySet()) {
                WorkflowRun run = TaskStepHarness.loaded(j, stop.getKey());
                j.assertBuildStatus(stop.getValue(), j.waitForCompletion(run));
                assertEquals(stop.getKey(), List.of(new CauseOfInterruption.UserInterruption("alice")), causesOf(run));
            }
        });
    }

    /** A cause of another class stays out of the saved program. A restart keeps the result and loses the cause. */
    @Test
    public void resumedCancelLosesAnotherCause() throws Throwable {
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "live", STEP);
            TaskStepHarness.copyIn(run, Phase.LINKED);
            VarroaAgentTaskExecution step = TaskStepHarness.executionOf(run);
            step.stop(new FlowInterruptedException(Result.NOT_BUILT, true, new LiveCause()));
            assertEquals("NOT_BUILT", field("stopResult").get(step));
            assertNull(field("stopUser").get(step));
            for (Field saved : VarroaAgentTaskExecution.class.getDeclaredFields()) {
                saved.setAccessible(true);
                if (!Modifier.isTransient(saved.getModifiers()) && !Modifier.isStatic(saved.getModifiers())) {
                    assertFalse(saved.getName(), saved.get(step) instanceof Throwable);
                }
            }
            TaskStepHarness.copyIn(run, Phase.CANCELLING);
        });
        harness.onCancel = body -> TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "live");
            j.assertBuildStatus(Result.NOT_BUILT, j.waitForCompletion(run));
            assertEquals(List.of(), causesOf(run));
        });
    }

    private static List<CauseOfInterruption> causesOf(WorkflowRun run) {
        return ((FlowInterruptedException) run.getExecution().getCauseOfFailure()).getCauses();
    }

    private static Field field(String name) throws ReflectiveOperationException {
        Field field = VarroaAgentTaskExecution.class.getDeclaredField(name);
        field.setAccessible(true);
        return field;
    }

    private static final class LiveCause extends CauseOfInterruption {
        private static final long serialVersionUID = 1L;

        @SuppressWarnings("unused")
        private final Object live = new Object();

        @Override
        public String getShortDescription() {
            return "live";
        }
    }

    /**
     * The build record and the program of a copy can come from two pushes. A record that is too old or too
     * new for the program gets its entry again, and a record that names an ended execution loses it.
     */
    @Test
    public void resumedStepRepairsTwoFilesOfDifferentPushes() throws Throwable {
        Map<String, Boolean> ended = new ConcurrentHashMap<>();
        Map<String, Copy> before = new ConcurrentHashMap<>();
        Map<String, Copy> waiting = new ConcurrentHashMap<>();
        Map<String, Copy> after = new ConcurrentHashMap<>();
        List<String> jobs = List.of("old-record", "new-record", "ended-step");
        harness.onStatus = body -> ended.containsKey(body.getString("caller_job_path"))
                ? TaskStepHarness.completed(null) : TaskStepHarness.running();
        then(j -> {
            for (String job : jobs) {
                WorkflowRun run = TaskStepHarness.build(TaskStepHarness.job(j, job,
                        "sleep 3\n" + STEP + "\necho 'after the step'\nsleep 3600"), "run-of-" + job);
                j.waitForMessage("Sleeping for 3 sec", run);
                TaskStepHarness.await("program", () -> run.getRootDir().toPath().resolve("program.dat").toFile().exists());
                before.put(job, Copy.of(run));
                waiting.put(job, TaskStepHarness.copyIn(run, Phase.LINKED));
                ended.put(job, true);
                j.waitForMessage("Sleeping for 1 hr", run);
                TaskStepHarness.await("save of the build", () -> !Copy.holds(run, Phase.LINKED.name()));
                after.put(job, Copy.of(run));
            }
        });
        Copy.restore(sessions, "old-record", before.get("old-record"), waiting.get("old-record"));
        Copy.restore(sessions, "new-record", after.get("new-record"), waiting.get("new-record"));
        Copy.restore(sessions, "ended-step", waiting.get("ended-step"), after.get("ended-step"));
        harness.stub.requests.clear();
        ended.clear();
        harness.onCancel = body -> TaskStepHarness.completed(null);
        then(j -> {
            for (String job : List.of("old-record", "new-record")) {
                WorkflowRun run = TaskStepHarness.loaded(j, job);
                TaskStepHarness.await("poll of " + job, () -> harness.statuses().stream()
                        .anyMatch(s -> s.getString("caller_job_path").equals(job)));
                assertEquals(job + " has its entry again", 1, VarroaTaskWaitAction.entries(run).size());
                ended.put(job, true);
                TaskStepHarness.await("end of the wait of " + job, () -> VarroaTaskWaitAction.entries(run).isEmpty());
                run.doKill();
            }
            WorkflowRun run = TaskStepHarness.loaded(j, "ended-step");
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            run.doKill();
        });
        assertEquals("a resume repeats no call that had an effect", 0, harness.starts().size());
        assertEquals("one cancel of the ended step", List.of("ended-step"),
                harness.cancels().stream().map(c -> c.getString("caller_job_path")).toList());
    }

    /** The copy does not hold the abort: the step waits again, and a second abort stops it. */
    @Test
    public void resumedStepFromACopyBeforeTheAbort() throws Throwable {
        Copy[] copy = new Copy[1];
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "aborted", STEP);
            copy[0] = TaskStepHarness.copyIn(run, Phase.LINKED);
            run.getExecutor().interrupt();
            TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
        });
        Copy.restore(sessions, "aborted", copy[0], copy[0]);
        harness.stub.requests.removeIf(r -> !r.path.equals(MiteLoopbackClient.TASK_START_PATH));
        harness.onCancel = body -> TaskStepHarness.running();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "aborted");
            TaskStepHarness.await("wait", () -> harness.statuses().size() > 2);
            assertEquals("the resumed step sends no cancel of its own", 0, harness.cancels().size());
            TaskStepHarness.await("executor", () -> run.getExecutor() != null);
            run.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        });
        assertEquals(1, harness.starts().size());
        assertEquals(stepIds(harness.starts()), stepIds(harness.cancels()));
    }

    /** Only a start needs a checkpoint: a dropped state ends no wait and no cancel. */
    @Test
    public void stoppedPusherAtResume() throws Throwable {
        AtomicBoolean second = new AtomicBoolean();
        harness.onStart = body -> {
            String job = body.getString("caller_job_path");
            return "starting".equals(job) ? null
                    : "admitted".equals(job) ? TaskStepHarness.pending() : TaskStepHarness.running();
        };
        harness.onStatus = body -> second.get() ? TaskStepHarness.completed(null)
                : "admitted".equals(body.getString("caller_job_path"))
                ? TaskStepHarness.pending() : TaskStepHarness.running();
        harness.onCancel = body -> second.get() && "cancelling".equals(body.getString("caller_job_path"))
                ? TaskStepHarness.running() : null;
        Map<String, Phase> phases = Map.of("starting", Phase.STARTING, "admitted", Phase.ADMITTED,
                "linked", Phase.LINKED, "cancelling", Phase.CANCELLING);
        then(j -> {
            for (Map.Entry<String, Phase> phase : phases.entrySet()) {
                String job = phase.getKey();
                WorkflowRun run = TaskStepHarness.build(TaskStepHarness.job(j, job,
                        "try { " + STEP + "; echo 'it continues' } catch (e) { echo \"ended: ${e}\" }\nsleep 3600"),
                        "run-of-" + job);
                TaskStepHarness.await("start of " + job, () -> harness.starts().stream()
                        .anyMatch(s -> s.getString("caller_job_path").equals(job)));
                if ("cancelling".equals(job)) {
                    TaskStepHarness.copyIn(run, Phase.LINKED);
                    TaskStepHarness.executionOf(run).stop(new FlowInterruptedException(Result.ABORTED));
                }
                TaskStepHarness.copyIn(run, phase.getValue());
            }
        });
        for (String job : phases.keySet()) {
            TaskStepHarness.dropAtLoad(sessions, job);
        }
        RunStatePusher.setEpochForTesting(77L);
        harness.stub.requests.clear();
        second.set(true);
        then(j -> {
            j.waitForMessage("it continues", TaskStepHarness.loaded(j, "admitted"));
            j.waitForMessage("it continues", TaskStepHarness.loaded(j, "linked"));
            j.waitForMessage("ended: org.jenkinsci.plugins.workflow.steps.FlowInterruptedException",
                    TaskStepHarness.loaded(j, "cancelling"));
            WorkflowRun starting = TaskStepHarness.loaded(j, "starting");
            j.waitForMessage("state-dropped", starting);
            assertEquals("a restored start keeps its entry", 1, VarroaTaskWaitAction.entries(starting).size());
            for (String job : List.of("admitted", "linked", "cancelling")) {
                assertEquals(job, 0, VarroaTaskWaitAction.entries(TaskStepHarness.loaded(j, job)).size());
            }
            for (String job : phases.keySet()) {
                TaskStepHarness.loaded(j, job).doKill();
            }
        });
        assertEquals(0, harness.starts().size());
        assertFalse(harness.cancels().isEmpty());
    }
}
