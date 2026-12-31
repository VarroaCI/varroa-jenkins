package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.ListenableFuture;
import com.google.common.util.concurrent.SettableFuture;

import hudson.ExtensionList;
import hudson.XmlFile;
import hudson.model.Result;
import hudson.model.Saveable;
import hudson.model.listeners.SaveableListener;

import java.io.IOException;
import java.lang.reflect.Field;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.function.IntFunction;
import java.util.stream.IntStream;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Copy;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.HeldTimer;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/** The new attempts of a waited step whose task cannot run now. */
public class VarroaAgentTaskAttemptTest {

    private static final String STEP = "varroa.agentTask(task: 'review')";
    private static final long SHORT = 200L;
    /** Longer than each test, so the next attempt never comes in the session. */
    private static final long LONG = TimeUnit.HOURS.toMillis(1);

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    /** Answers a start and a status by the attempt of the request, as the recorder does with its rows. */
    private void rows(IntFunction<Reply> answer) {
        harness.onStart = body -> answer.apply(body.getInt("attempt"));
        harness.onStatus = harness.onStart;
        harness.onCancel = harness.onStart;
    }

    private static List<Integer> attempts(List<JSONObject> requests) {
        return requests.stream().map(r -> r.getInt("attempt")).distinct().toList();
    }

    private List<JSONObject> startsOf(String job) {
        return harness.starts().stream().filter(s -> s.getString("caller_job_path").equals(job)).toList();
    }

    private static int entryAttempt(WorkflowRun run) {
        List<VarroaTaskWaitAction.Entry> entries = VarroaTaskWaitAction.entries(run);
        assertEquals("one entry for one step", 1, entries.size());
        return entries.get(0).attempt;
    }

    private static Field field(String name) throws ReflectiveOperationException {
        Field field = VarroaAgentTaskExecution.class.getDeclaredField(name);
        field.setAccessible(true);
        return field;
    }

    /**
     * The task is free at the third attempt. Each start has the next attempt, the same step id, and a checkpoint that
     * holds the wait entry of that attempt. The handle names the attempt that ran.
     */
    @Test
    public void newAttemptsUntilTheTaskIsFree() throws Throwable {
        assertEquals("the time in production", 60_000L, harness.attemptMillis);
        assertEquals(10, VarroaPollPolicy.TASK_ATTEMPTS);
        harness.attemptMillis = SHORT;
        rows(attempt -> attempt < 3 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.running());
        List<Integer> stored = new CopyOnWriteArrayList<>();
        harness.onStart = body -> {
            if (!harness.holdsCheckpoint(body)) {
                return TaskStepHarness.reason("NOT_READY");
            }
            if (holdsEntry(body)) {
                stored.add(body.getInt("attempt"));
            }
            return harness.onCancel.apply(body);
        };
        harness.onStatus = body -> body.getInt("attempt") == 3 ? TaskStepHarness.completed(null)
                : TaskStepHarness.skipped("concurrency");
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha",
                    "def h = " + STEP + "\necho \"got ${h.state} ${h.refresh().state}\"");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("got completed completed", run);
            j.assertLogContains("attempt 1 of 10 of the task review did not start (skip reason concurrency)."
                    + " The next attempt is in 1 seconds", run);
            j.assertLogContains("attempt 2 of 10 of the task review did not start", run);
            j.assertLogContains("of the task review is running", run);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals(List.of(1, 2, 3), attempts(harness.starts()));
        assertEquals("one step id", 1, harness.starts().stream().map(s -> s.getString("step_id")).distinct().count());
        assertEquals("each attempt has its own checkpoint", 3,
                harness.starts().stream().map(s -> s.getLong("state_generation")).distinct().count());
        assertEquals("the build record at each checkpoint names the attempt", List.of(1, 2, 3), stored);
        assertEquals("the poll and the refresh name the attempt that ran", List.of(3), attempts(harness.statuses()));
        assertEquals(0, harness.cancels().size());
    }

    /** The step makes ten attempts, and then it follows {@code propagate}. */
    @Test
    public void newAttemptsEndAfterTheTenth() throws Throwable {
        harness.attemptMillis = 20L;
        rows(attempt -> TaskStepHarness.skipped("sandbox_unavailable"));
        List<Integer> ten = IntStream.rangeClosed(1, 10).boxed().toList();
        then(j -> {
            WorkflowRun strict = TaskStepHarness.build(j, "strict", STEP);
            j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(strict));
            j.assertLogContains("attempt 10 of 10 of the task review did not start (skip reason sandbox_unavailable)."
                    + " The step makes no new attempt", strict);
            j.assertLogContains("is skipped (skip reason sandbox_unavailable)", strict);
            assertEquals(0, VarroaTaskWaitAction.entries(strict).size());
            assertEquals(ten, startsOf("strict").stream().map(s -> s.getInt("attempt")).toList());

            WorkflowRun lenient = TaskStepHarness.build(j, "lenient",
                    "def h = varroa.agentTask(task: 'review', propagate: false); echo \"${h.state} by ${h.skipReason}\"");
            j.assertBuildStatusSuccess(j.waitForCompletion(lenient));
            j.assertLogContains("skipped by sandbox_unavailable", lenient);
            assertEquals(ten, startsOf("lenient").stream().map(s -> s.getInt("attempt")).toList());
        });
    }

    /** Only a waited start whose task can be free later makes a new attempt. */
    @Test
    public void noNewAttempt() throws Throwable {
        harness.attemptMillis = SHORT;
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            for (String reason : List.of("runs_day", "kill_switch", "follow_up_limit")) {
                rows(attempt -> TaskStepHarness.skipped(reason));
                assertThat(TaskStepHarness.direct(run).started().failure().getMessage(), containsString(reason));
            }
            assertEquals("one start for each step", 3, harness.starts().size());

            for (String reason : List.of("concurrency", "sandbox_unavailable")) {
                rows(attempt -> TaskStepHarness.skipped(reason));
                assertThat(TaskStepHarness.directNoWait(run, true).started().failure().getMessage(), containsString(reason));
                Map<?, ?> handle = (Map<?, ?>) TaskStepHarness.directNoWait(run, false).started()
                        .outcome.get(60, TimeUnit.SECONDS);
                assertEquals("skipped", handle.get("state"));
                assertEquals(reason, handle.get("skipReason"));
                assertThat(TaskStepHarness.directJoin(run).started().failure().getMessage(), containsString(reason));
            }
            assertEquals("one start for each start with no wait, and none for a join", 7, harness.starts().size());
            assertEquals(List.of(1), attempts(harness.starts()));
            assertEquals("a join names the attempt of its handle", List.of(1), attempts(harness.joins()));
        });
    }

    /** Gives a done future for each save but the one with the index {@code held}, which counts from 0. */
    private static final class Saves {
        private final AtomicInteger count = new AtomicInteger();
        private final SettableFuture<Void> held = SettableFuture.create();
        private final int index;

        Saves(int index) {
            this.index = index;
        }

        ListenableFuture<Void> next() {
            return count.getAndIncrement() == index ? held : Futures.immediateFuture(null);
        }
    }

    /**
     * The saves are: the start, its checkpoint, the wait, and then the new attempt. That last save stalls. The step
     * ends at the limit of the start, and until then it takes no checkpoint and sends no request.
     */
    @Test
    public void barrierOfTheNewAttempt() throws Throwable {
        harness.attemptMillis = SHORT;
        rows(attempt -> TaskStepHarness.skipped("concurrency"));
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            Saves stalled = new Saves(3);
            try (HeldTimer limits = HeldTimer.limits()) {
                Direct step = TaskStepHarness.direct(run, true, stalled::next).started();
                TaskStepHarness.await("save of the new attempt", () -> stalled.count.get() == 4);
                assertEquals("the build record names the attempt", 2, entryAttempt(run));
                assertThat(TaskStepHarness.buildRecord(run), containsString("<attempt>2</attempt>"));
                assertNull("no checkpoint of the earlier attempt", field("checkpoint").get(step.execution));
                assertFalse(step.outcome.isDone());

                assertEquals("one limit for each attempt", 2, limits.held.size());
                limits.run(1);
                assertThat(step.failure().getMessage(), containsString("The step waited for the save of the program"));
                assertEquals("no save of a new checkpoint", 4, stalled.count.get());
                assertEquals("no request of the new attempt", 1, harness.starts().size());
                assertFalse("no request for the key left, so the entry goes", step.hasEntry());
            }

            Saves failed = new Saves(3);
            failed.held.setException(new IOException("the disk is full"));
            Direct second = TaskStepHarness.direct(run, true, failed::next).started();
            assertThat(second.failure().getMessage(), containsString("the disk is full"));
            assertEquals("one start of each step", 2, harness.starts().size());
            assertFalse(second.hasEntry());
        });
    }

    /** Holds each save of the build record of {@code run} that names the attempt 2. */
    private static final class StalledRecord extends SaveableListener implements AutoCloseable {
        private final WorkflowRun run;
        private final CountDownLatch saving = new CountDownLatch(1);
        private final CountDownLatch release = new CountDownLatch(1);

        StalledRecord(WorkflowRun run) {
            this.run = run;
            ExtensionList.lookup(SaveableListener.class).add(0, this);
        }

        /** Jenkins calls this method in the save, with the locks of the save. */
        @Override
        public void onChange(Saveable saved, XmlFile file) {
            if (saved == run && VarroaTaskWaitAction.entries(run).stream().anyMatch(e -> e.attempt == 2)) {
                saving.countDown();
                try {
                    release.await();
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            }
        }

        @Override
        public void close() {
            release.countDown();
            ExtensionList.lookup(SaveableListener.class).remove(this);
        }
    }

    /** The save of the build record stalls. The limit of the start and a stop end the step, and the entry goes later. */
    @Test
    public void stalledRecordOfTheNewAttempt() throws Throwable {
        harness.attemptMillis = SHORT;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.row("cancelled", ""));
        then(j -> {
            for (boolean stop : new boolean[] {false, true}) {
                WorkflowRun run = TaskStepHarness.idleBuild(j, stop ? "stop" : "limit");
                Direct step;
                try (HeldTimer limits = HeldTimer.limits(); StalledRecord stalled = new StalledRecord(run)) {
                    step = TaskStepHarness.direct(run).started();
                    assertTrue(stalled.saving.await(60, TimeUnit.SECONDS));
                    assertEquals("the limit begins before the save", 2, limits.held.size());
                    // Another thread, so a stop that waits for the save fails this test and does not hang it.
                    CompletableFuture<Void> end = CompletableFuture.runAsync(() -> {
                        if (stop) {
                            step.stop();
                        } else {
                            limits.run(1);
                        }
                    });
                    end.get(30, TimeUnit.SECONDS);
                    assertThat(step.failure().getMessage(), containsString(
                            stop ? "stopped" : "The step waited for the save of the build record"));
                    assertEquals("the save still stalls", 1, stalled.release.getCount());
                }
                TaskStepHarness.await("removal of the entry", () -> !recordHolds(run, "<attempt>"));
                assertFalse(step.hasEntry());
            }
        });
        assertEquals("no start of the attempt 2", List.of(1), attempts(harness.starts()));
        assertEquals("the stop cancels the attempt 2", List.of(2), attempts(harness.cancels()));
    }

    /** No task run lives between two attempts. An abort ends the step at the answer for the skipped attempt. */
    @Test
    public void abortBetweenTwoAttempts() throws Throwable {
        harness.attemptMillis = LONG;
        rows(attempt -> TaskStepHarness.skipped("concurrency"));
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", STEP);
            j.waitForMessage("The next attempt is in 3600 seconds", run);
            run.getExecutor().interrupt();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals(1, harness.starts().size());
        assertEquals("one cancel, for the attempt of the build", List.of(1), attempts(harness.cancels()));
        assertEquals(1, harness.cancels().size());
    }

    /** A stop after the build record names the new attempt cancels that attempt, and its start never goes out. */
    @Test
    public void stopDuringTheSaveOfTheNewAttempt() throws Throwable {
        harness.attemptMillis = SHORT;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.row("cancelled", ""));
        then(j -> {
            WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
            Saves saves = new Saves(3);
            Direct step = TaskStepHarness.direct(run, true, saves::next).started();
            TaskStepHarness.await("save of the new attempt", () -> saves.count.get() == 4);
            step.stop();
            // The program save ends while the step cancels.
            saves.held.set(null);
            assertEquals("stopped", step.failure().getMessage());
            assertFalse(step.hasEntry());
        });
        assertEquals(List.of(1), attempts(harness.starts()));
        assertEquals(List.of(2), attempts(harness.cancels()));
    }

    /**
     * A restart in the wait keeps the saved time and the attempt number, also on another cell. The second session has
     * a long interval, so a step that counts the time again makes no attempt there.
     */
    @Test
    public void restartBetweenTwoAttempts() throws Throwable {
        RunStatePusher.setEpochForTesting(200L);
        harness.attemptMillis = LONG;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.completed(null));
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", STEP);
            TaskStepHarness.copyIn(run, Phase.LINKED);
            VarroaAgentTaskExecution step = TaskStepHarness.executionOf(run);
            assertTrue(field("nextAttemptMillis").getLong(step) > System.currentTimeMillis() + LONG / 2);
            field("nextAttemptMillis").setLong(step, System.currentTimeMillis());
            step.getContext().saveState().get(30, TimeUnit.SECONDS);
        });
        assertEquals(List.of(1), attempts(harness.starts()));

        RunStatePusher.setEpochForTesting(100L);
        harness.onStart = body -> !harness.holdsCheckpoint(body) ? TaskStepHarness.reason("NOT_READY")
                : TaskStepHarness.completed(null);
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
        });
        assertEquals("no attempt is lost and none is extra", List.of(1, 2), attempts(harness.starts()));
        assertEquals(1, harness.starts().stream().map(s -> s.getString("step_id")).distinct().count());
        assertEquals("the resume reads the skipped attempt one time", List.of(1),
                harness.statuses().stream().map(s -> s.getInt("attempt")).toList());
        assertTrue(harness.starts().stream().filter(s -> s.getInt("attempt") == 2)
                .allMatch(s -> s.getLong("state_epoch") == 100L));
    }

    /** The clock of the new cell is behind the saved time. The delay after the resume is then one interval. */
    @Test
    public void aSavedTimeFarAheadWaitsOneInterval() throws Throwable {
        harness.attemptMillis = 10 * LONG;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.completed(null));
        then(j -> TaskStepHarness.copyIn(TaskStepHarness.build(j, "alpha", STEP), Phase.LINKED));
        harness.attemptMillis = LONG;
        try (HeldTimer interval = new HeldTimer(LONG, 10 * LONG)) {
            then(j -> {
                WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
                TaskStepHarness.await("timer of the next attempt", () -> interval.held.size() == 1);
                assertEquals("one interval and not the saved time", List.of(LONG), interval.delays);
                assertEquals("no attempt before the end of the interval", List.of(1), attempts(harness.starts()));
                interval.run(0);
                j.assertBuildStatusSuccess(j.waitForCompletion(run));
            });
        }
        assertEquals(List.of(1, 2), attempts(harness.starts()));
    }

    /**
     * The restored program is from before a stop, as after a crash in the save of the stop. With a build record from
     * before the stop, Jenkins has no stop either: another step of the build goes on, and this step makes the next
     * attempt. With a build record from after the stop, Jenkins ends the build, so the step cancels its skipped
     * attempt and makes no new one. The test holds the forced end of Jenkins until the step did so.
     */
    @Test
    public void aStopThatTheProgramDoesNotHold() throws Throwable {
        List<String> jobs = List.of("old-record", "new-record");
        Map<String, Copy> before = new ConcurrentHashMap<>();
        Map<String, Copy> after = new ConcurrentHashMap<>();
        harness.attemptMillis = LONG;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.completed(null));
        harness.onCancel = body -> null;
        then(j -> {
            for (String job : jobs) {
                WorkflowRun run = TaskStepHarness.build(TaskStepHarness.job(j, job,
                        "parallel task: { " + STEP + " }, other: { sleep 5; echo 'the other step went on' }"), "run-of-" + job);
                j.waitForMessage("Sleeping for", run);
                before.put(job, TaskStepHarness.copyIn(run, Phase.LINKED));
                after.put(job, interrupted(run));
            }
        });
        assertEquals(List.of(1), attempts(harness.starts()));
        Copy.restore(sessions, "old-record", before.get("old-record"), before.get("old-record"));
        Copy.restore(sessions, "new-record", after.get("new-record"), before.get("new-record"));
        harness.stub.requests.clear();

        harness.onCancel = harness.onStatus;
        try (HeldTimer waits = HeldTimer.attempts(); HeldTimer forcedEnd = HeldTimer.forcedEnd()) {
            then(j -> {
                TaskStepHarness.await("both waits", () -> waits.held.size() == 2);
                TaskStepHarness.await("forced end", () -> forcedEnd.held.size() == 1);
                waits.run(0);
                waits.run(1);
                TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
                WorkflowRun goesOn = TaskStepHarness.loaded(j, "old-record");
                j.assertBuildStatusSuccess(j.waitForCompletion(goesOn));
                j.assertLogContains("the other step went on", goesOn);

                assertEquals("only the build with no stop starts", List.of("old-record"), jobs(harness.starts()));
                assertEquals(List.of(2), attempts(harness.starts()));
                assertEquals("only the build with a stop cancels", List.of("new-record"), jobs(harness.cancels()));
                assertEquals("the key of the skipped attempt", List.of(1), attempts(harness.cancels()));

                forcedEnd.run(0);
                WorkflowRun aborted = TaskStepHarness.loaded(j, "new-record");
                j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(aborted));
                assertEquals(0, VarroaTaskWaitAction.entries(aborted).size());
            });
        }
    }

    /**
     * The restored program is in the start of the attempt 2, and only the build record holds the stop. The step cancels
     * the attempt 2 and sends no start of it.
     */
    @Test
    public void aRestoredStartOfAStoppedBuild() throws Throwable {
        harness.attemptMillis = SHORT;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : null);
        harness.onCancel = body -> null;
        Copy[] copies = new Copy[2];
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", STEP);
            TaskStepHarness.await("start of the attempt 2", () -> attempts(harness.starts()).contains(2));
            copies[0] = TaskStepHarness.copyIn(run, Phase.STARTING);
            copies[1] = interrupted(run);
        });
        Copy.restore(sessions, "alpha", copies[1], copies[0]);
        harness.stub.requests.clear();

        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.row("cancelled", ""));
        try (HeldTimer forcedEnd = HeldTimer.forcedEnd()) {
            then(j -> {
                WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
                TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
                j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
                assertEquals("the step ended the build before the forced end", 1, forcedEnd.held.size());
                assertEquals(0, VarroaTaskWaitAction.entries(run).size());
            });
        }
        assertEquals(List.of(2), attempts(harness.cancels()));
        assertEquals("no start", 0, harness.starts().size());
    }

    /** A result that the script sets is no stop of the build. The step makes its attempts, and the build keeps the result. */
    @Test
    public void aResultOfTheScriptStopsNoAttempt() throws Throwable {
        Map<String, String> scripts = Map.of(
                "unstable", "unstable 'a warning'\n" + STEP,
                "branch", "parallel(bad: { catchError { error 'a failure' } }, task: { " + STEP + " })",
                "result", "currentBuild.result = 'FAILURE'\n" + STEP);
        harness.attemptMillis = LONG;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.completed(null));
        then(j -> {
            for (Map.Entry<String, String> script : scripts.entrySet()) {
                String job = script.getKey();
                Result result = job.equals("unstable") ? Result.UNSTABLE : Result.FAILURE;
                try (HeldTimer waits = HeldTimer.attempts()) {
                    WorkflowRun run = TaskStepHarness.build(j, job, script.getValue());
                    TaskStepHarness.await("wait and result", () -> waits.held.size() == 1 && run.getResult() == result);
                    waits.run(0);
                    j.assertBuildStatus(result, j.waitForCompletion(run));
                }
                assertEquals(job, List.of(1, 2), attempts(startsOf(job)));
            }
        });
        assertEquals(0, harness.cancels().size());
    }

    private static List<String> jobs(List<JSONObject> requests) {
        return requests.stream().map(r -> r.getString("caller_job_path")).distinct().toList();
    }

    /** Aborts {@code run} and copies its files when the build record holds the interruption. */
    private static Copy interrupted(WorkflowRun run) throws Exception {
        run.getExecutor().interrupt();
        TaskStepHarness.await("stop in the build record", () -> recordHolds(run, "<interrupted>true</interrupted>"));
        return Copy.of(run);
    }

    private static boolean recordHolds(WorkflowRun run, String text) {
        try {
            return TaskStepHarness.buildRecord(run).contains(text);
        } catch (IOException e) {
            return false;
        }
    }

    /**
     * Jenkins stops after the save of the attempt 2 and before its checkpoint. The two sessions have one epoch, so a
     * checkpoint of the attempt 1 in the saved program would be used again.
     */
    @Test
    public void noAttemptUsesTheCheckpointOfAnEarlierOne() throws Throwable {
        long earlier = 7777L;
        RunStatePusher.setEpochForTesting(200L);
        harness.attemptMillis = SHORT;
        rows(attempt -> attempt == 1 ? TaskStepHarness.skipped("concurrency") : TaskStepHarness.completed(null));
        CountDownLatch hold = new CountDownLatch(1);
        CountDownLatch second = new CountDownLatch(1);
        then(j -> {
            AtomicInteger calls = new AtomicInteger();
            RunStatePusher held = mock(RunStatePusher.class);
            when(held.checkpoint(any())).thenAnswer(i -> {
                if (calls.incrementAndGet() == 1) {
                    return RunStatePusher.Checkpoint.at(200L, earlier);
                }
                second.countDown();
                hold.await();
                return RunStatePusher.Checkpoint.refused("held");
            });
            RunStatePusher.putForTesting(TaskStepHarness.RUN_ID, held);
            WorkflowRun run = TaskStepHarness.build(j, "alpha", STEP);
            assertTrue(second.await(60, TimeUnit.SECONDS));
            TaskStepHarness.copyIn(run, Phase.STARTING);
            assertEquals(2, entryAttempt(run));
        });
        assertEquals(List.of(earlier), harness.starts().stream().map(s -> s.getLong("state_generation")).toList());

        RunStatePusher.setEpochForTesting(200L);
        then(j -> j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, "alpha"))));
        hold.countDown();
        assertEquals(List.of(1, 2), attempts(harness.starts()));
        assertTrue("the attempt 2 takes a new checkpoint", harness.starts().stream()
                .filter(s -> s.getInt("attempt") == 2).allMatch(s -> s.getLong("state_generation") < earlier));
    }

    /** The two files of a copy name two attempts. The saved program decides, and no attempt is lost or made two times. */
    @Test
    public void attemptRepair() throws Throwable {
        List<String> jobs = List.of("old-record", "new-record");
        Map<String, Copy> first = new ConcurrentHashMap<>();
        Map<String, Copy> second = new ConcurrentHashMap<>();
        harness.twoAttempts(sessions, tmp.getRoot().toPath(), jobs, STEP, first, second);
        Copy.restore(sessions, "old-record", first.get("old-record"), second.get("old-record"));
        Copy.restore(sessions, "new-record", second.get("new-record"), first.get("new-record"));
        harness.stub.requests.clear();
        RunStatePusher.setEpochForTesting(100L);

        // Each line is a request with its attempt and the attempt in the build record on the disk at that time.
        Map<String, List<String>> seen = new ConcurrentHashMap<>();
        harness.onStatus = body -> {
            see(seen, "status", body);
            return TaskStepHarness.skipped("concurrency");
        };
        harness.onStart = body -> {
            if (!harness.holdsCheckpoint(body)) {
                return TaskStepHarness.reason("NOT_READY");
            }
            see(seen, "start", body);
            return TaskStepHarness.completed(null);
        };
        then(j -> {
            for (String job : jobs) {
                j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, job)));
                assertEquals(0, VarroaTaskWaitAction.entries(TaskStepHarness.loaded(j, job)).size());
            }
        });
        assertEquals(List.of("start 2, entry 2"), seen.get("old-record"));
        assertEquals(List.of("status 1, entry 1", "start 2, entry 2"), seen.get("new-record"));
    }

    /** Whether the stored build record of the checkpoint of {@code start} holds the wait entry of its attempt. */
    private boolean holdsEntry(JSONObject start) {
        try {
            return harness.pushed(RunStatePusher.BUILD_XML, start.getLong("state_epoch"), start.getLong("state_generation"))
                    .contains("<attempt>" + start.getInt("attempt") + "</attempt>");
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    private void see(Map<String, List<String>> seen, String kind, JSONObject body) {
        String job = body.getString("caller_job_path");
        Path record = sessions.getHome().toPath().resolve("jobs/" + job + "/builds/1/build.xml");
        try {
            String text = Files.readString(record);
            int entry = text.contains("<attempt>1</attempt>") ? 1 : text.contains("<attempt>2</attempt>") ? 2 : 0;
            seen.computeIfAbsent(job, k -> new CopyOnWriteArrayList<>())
                    .add(kind + " " + body.getInt("attempt") + ", entry " + entry);
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }
}
