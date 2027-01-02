package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import com.google.common.util.concurrent.Futures;
import com.google.common.util.concurrent.ListenableFuture;

import hudson.model.Run;
import hudson.model.TaskListener;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.lang.reflect.Field;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Proxy;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.function.BooleanSupplier;
import java.util.function.Function;
import java.util.function.Supplier;
import java.util.zip.GZIPInputStream;

import jenkins.util.Timer;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Recorded;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.secrets.VarroaSecretsMark;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionList;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/**
 * Drives the agent task step against a stub of the mite. The stub answers each kind from its own
 * function, and the harness counts the requests.
 *
 * <p>{@link #direct} runs one execution with a mock of its step context, so a test can hold or fail the
 * save of the program. The other tests run a real pipeline.
 */
public final class TaskStepHarness {

    static final String RUN_ID = "018f2a00-0000-7000-8000-00000000aaaa";
    static final String TASK_RUN = "018f2a00-0000-7000-8000-00000000bbbb";
    /** The step id of a started task run, for a join with no start. */
    static final String STARTED_STEP = "018f2a00-0000-4000-8000-00000000eeee";
    /** Gives a script the handle {@code h} of {@link #STARTED_STEP}. */
    static final String HANDLE = "def h = new varroa.VarroaTaskHandle([stepId: '" + STARTED_STEP + "', attempt: 1], this)\n";

    /** The log line of a stop that cancels no task run. */
    static final String NOT_CANCELLED = "this stop does not cancel the task run, because the step does not wait for it.";

    private static final String STEP_ID = "018f2a00-0000-4000-8000-00000000cccc";
    private static final String JOIN_ID = "018f2a00-0000-4000-8000-00000000dddd";
    private static final Path CONTRACT = Path.of("..", "internal", "recordstore", "testdata", "agenttask_step");

    /** The delay between two calls of a step under test. */
    static final long DELAY_MILLIS = 50L;
    static final long TWO_MINUTES = 120_000L;

    final StubLoopback stub = new StubLoopback();

    volatile Function<JSONObject, Reply> onStart = body -> running();
    volatile Function<JSONObject, Reply> onStatus = body -> running();
    volatile Function<JSONObject, Reply> onCancel = body -> running();

    /** The time between two attempts of a step in the next session. A test that does not set it has the production value. */
    volatile long attemptMillis = VarroaPollPolicy.taskAttemptMillis();

    /** The step ids whose step returned its handle. A cancel of such a step is always the stop of a join. */
    private final Set<String> returned = ConcurrentHashMap.newKeySet();
    private final List<String> joinsWithNoId = new CopyOnWriteArrayList<>();

    /** Starts the stub. It refuses the cancel of a join with no {@code join_id}, and {@link #stop} then fails. */
    void start(Path tokenDir) throws IOException {
        returned.add(STARTED_STEP);
        stub.setTaskResponder(body -> {
            switch (body.getString("kind")) {
                case "task_start":
                    return onStart.apply(body);
                case "task_status":
                    if (body.has("join")) {
                        returned.add(body.getString("step_id"));
                    }
                    return onStatus.apply(body);
                default:
                    if (!body.has("join_id") && returned.contains(body.getString("step_id"))) {
                        joinsWithNoId.add(body.toString());
                        return reason("NOT_WAITED");
                    }
                    return onCancel.apply(body);
            }
        });
        stub.start();
        VarroaCrossTenantOps.setClientForTesting(stub.client(tokenDir.resolve("token")));
        RunStatePusher.setActivationUrlForTesting(stub.baseUrl());
        limit(TWO_MINUTES);
        VarroaPollPolicy.setTaskAttemptMillisForTesting(attemptMillis);
    }

    /** Sets the limit of a start and of the {@code NOT_READY} answers in a row. */
    static void limit(long millis) {
        VarroaPollPolicy.setTaskBoundsForTesting(millis, DELAY_MILLIS);
    }

    void stop() {
        VarroaCrossTenantOps.setClientForTesting(null);
        VarroaPollPolicy.resetBoundsForTesting();
        RunStatePusher.setEpochForTesting(0L);
        stub.release();
        stub.stop();
        assertEquals("the cancel of a join has no join_id", List.of(), joinsWithNoId);
    }

    /**
     * Runs one Jenkins session with the stub. The stub starts first, because a build resumes while Jenkins
     * starts. The recorded requests of an earlier session stay. The sessions share one JVM, so an execution of
     * an ended session would still send its requests to the stub of the next one. This method ends each of them.
     */
    void session(JenkinsSessionRule sessions, Path tokenDir, JenkinsSessionRule.Step step) throws Throwable {
        start(tokenDir);
        try {
            List<StepExecution> old = new ArrayList<>();
            sessions.then(j -> {
                step.run(j);
                for (FlowExecution program : FlowExecutionList.get()) {
                    old.addAll(program.getCurrentExecutions(false).get(30, TimeUnit.SECONDS));
                }
            });
            // A test device: it proves nothing about the callbacks of an execution when Jenkins stops.
            Field finished = VarroaAgentTaskExecution.class.getDeclaredField("finished");
            finished.setAccessible(true);
            for (StepExecution execution : old) {
                if (execution instanceof VarroaAgentTaskExecution) {
                    synchronized (execution) {
                        finished.setBoolean(execution, true);
                    }
                }
            }
        } finally {
            stop();
        }
    }

    /**
     * Compares a request with its file in the test data of the recorder, which sends the same bytes. A step
     * makes a random step id, so the file holds {@link #STEP_ID}, and {@link #JOIN_ID} for the id of a join.
     * On a slow machine a push can come before the checkpoint, so the file always holds the generation 1.
     * With {@code -Dvarroa.record=true} it writes the file.
     */
    static void assertContract(String file, String body) throws IOException {
        JSONObject request = JSONObject.fromObject(body);
        String want = body.replace(request.getString("step_id"), STEP_ID)
                .replace(request.optString("join_id", JOIN_ID), JOIN_ID)
                .replaceFirst("\"state_generation\":[1-9][0-9]*", "\"state_generation\":1") + "\n";
        Path path = CONTRACT.resolve(file);
        if (Boolean.getBoolean("varroa.record")) {
            Files.createDirectories(CONTRACT);
            Files.writeString(path, want);
        }
        assertEquals(path.toString(), Files.readString(path), want);
    }

    // ---- The answers of the recorder ----

    static Reply row(String admission, String fields) {
        return new Reply(200, "{\"kind\":\"task_status\",\"task\":{\"admission\":\"" + admission + "\""
                + (fields.isEmpty() ? "" : "," + fields) + "}}");
    }

    static Reply pending() {
        return row("pending", "");
    }

    static Reply state(String state, String fields) {
        return row("accepted", "\"state\":\"" + state + "\",\"task_run\":\"" + TASK_RUN
                + "\",\"task\":\"review\",\"tenant\":\"alpha\",\"url\":\"http://varroa.test/r\""
                + (fields.isEmpty() ? "" : "," + fields));
    }

    static Reply running() {
        return state("running", "");
    }

    static Reply skipped(String reason) {
        return state("skipped", "\"skip_reason\":\"" + reason + "\"");
    }

    static Reply completed(String result) {
        return state("completed", "\"exit_code\":0,\"started_at\":\"2026-01-01T00:00:00Z\","
                + "\"ended_at\":\"2026-01-01T00:01:00Z\"" + (result == null ? "" : ",\"result\":" + result));
    }

    static Reply reason(String reason) {
        return new Reply(200, "{\"kind\":\"task_start\",\"reason_code\":\"" + reason
                + "\",\"message\":\"the text of the recorder\"}");
    }

    static Reply code(String code) {
        return new Reply(200, "{\"kind\":\"task_start\",\"code\":\"" + code + "\",\"error\":\"the text of the fault\"}");
    }

    // ---- The requests ----

    List<JSONObject> starts() {
        return bodies(MiteLoopbackClient.TASK_START_PATH);
    }

    List<JSONObject> statuses() {
        return bodies(MiteLoopbackClient.TASK_STATUS_PATH);
    }

    /** The status requests of a join. */
    List<JSONObject> joins() {
        return statuses().stream().filter(status -> status.has("join")).toList();
    }

    List<JSONObject> cancels() {
        return bodies(MiteLoopbackClient.TASK_CANCEL_PATH);
    }

    private List<JSONObject> bodies(String path) {
        return stub.bodiesFor(path).stream().map(JSONObject::fromObject).toList();
    }

    /** The text of the newest push of the file {@code name} of the build at {@code generation} or later, or null. */
    String pushed(String name, long epoch, long generation) throws IOException {
        String found = null;
        for (Recorded push : stub.requestsFor(StubLoopback.RUN_STATE_PATH)) {
            String path = push.headers.get("X-Varroa-Relpath");
            if (path != null && path.endsWith(name.replace("/", "%2F"))
                    && Long.parseLong(push.headers.get("X-Varroa-Pusher-Epoch")) == epoch
                    && Long.parseLong(push.headers.get("X-Varroa-State-Gen")) >= generation) {
                try (GZIPInputStream in = new GZIPInputStream(new ByteArrayInputStream(push.bytes))) {
                    found = new String(in.readAllBytes(), StandardCharsets.ISO_8859_1);
                }
            }
        }
        return found;
    }

    /** Whether both files of the checkpoint of {@code start} arrived, as the recorder checks it. */
    boolean holdsCheckpoint(JSONObject start) {
        try {
            long epoch = start.getLong("state_epoch");
            long generation = start.getLong("state_generation");
            return pushed(RunStatePusher.BUILD_XML, epoch, generation) != null
                    && pushed(RunStatePusher.PROGRAM_DAT, epoch, generation) != null;
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    // ---- The builds ----

    static WorkflowJob job(JenkinsRule j, String name, String script) throws Exception {
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, name);
        job.setDefinition(new CpsFlowDefinition(script, true));
        return job;
    }

    /** Starts a build that has a run id of the ledger. */
    static WorkflowRun build(WorkflowJob job, String runId) throws Exception {
        return job.scheduleBuild2(0, StubLoopback.runId(runId)).waitForStart();
    }

    static WorkflowRun build(JenkinsRule j, String name, String script) throws Exception {
        return build(job(j, name, script), RUN_ID);
    }

    /** A build that runs and calls no step of this plugin. It is the build of a {@link #direct} execution. */
    static WorkflowRun idleBuild(JenkinsRule j, String name) throws Exception {
        WorkflowRun run = build(j, name, "sleep 3600");
        j.waitForMessage("Sleeping for", run);
        return run;
    }

    static String buildRecord(Run<?, ?> run) throws IOException {
        return Files.readString(run.getRootDir().toPath().resolve("build.xml"));
    }

    /** The first build of the job {@code name}, which this session loaded. */
    static WorkflowRun loaded(JenkinsRule j, String name) {
        return j.jenkins.getItemByFullName(name, WorkflowJob.class).getBuildByNumber(1);
    }

    /** A copy of the build record and of the flow program, as one push of the mesh holds them. */
    static final class Copy {
        private final byte[] record;
        private final byte[] program;

        private Copy(byte[] record, byte[] program) {
            this.record = record;
            this.program = program;
        }

        static Copy of(Run<?, ?> run) throws IOException {
            Path dir = run.getRootDir().toPath();
            return new Copy(Files.readAllBytes(dir.resolve("build.xml")), Files.readAllBytes(dir.resolve("program.dat")));
        }

        /** Gives the first build of {@code job} the record of {@code record} and the program of {@code program}. */
        static void restore(JenkinsSessionRule sessions, String job, Copy record, Copy program) throws IOException {
            Path dir = sessions.getHome().toPath().resolve("jobs/" + job + "/builds/1");
            Files.write(dir.resolve("build.xml"), record.record);
            Files.write(dir.resolve("program.dat"), program.program);
        }

        /** Whether the saved program of {@code run} holds {@code text}. */
        static boolean holds(Run<?, ?> run, String text) {
            try {
                return of(run).programHolds(text);
            } catch (IOException e) {
                return true;
            }
        }

        boolean programHolds(String text) {
            return new String(program, StandardCharsets.ISO_8859_1).contains(text);
        }
    }

    /** Copies the files of {@code run} when its saved program is in {@code phase}. */
    static Copy copyIn(Run<?, ?> run, VarroaAgentTaskExecution.Phase phase) throws Exception {
        Copy[] copy = new Copy[1];
        await("program in " + phase, () -> {
            try {
                copy[0] = Copy.of(run);
                return copy[0].programHolds(phase.name());
            } catch (IOException e) {
                return false;
            }
        });
        return copy[0];
    }

    /**
     * Runs one build of each job and fills two copies of it: one from the wait after the skipped attempt 1, and one
     * from the attempt 2 whose start gets no answer.
     */
    void twoAttempts(JenkinsSessionRule sessions, Path tokenDir, List<String> jobs, String script,
            Map<String, Copy> first, Map<String, Copy> second) throws Throwable {
        onStart = body -> body.getInt("attempt") == 1 ? skipped("concurrency") : null;
        onStatus = body -> skipped("concurrency");
        attemptMillis = TimeUnit.HOURS.toMillis(1);
        session(sessions, tokenDir, j -> {
            for (String job : jobs) {
                first.put(job, copyIn(build(job(j, job, script), "run-of-" + job), VarroaAgentTaskExecution.Phase.LINKED));
            }
        });
        attemptMillis = 200L;
        session(sessions, tokenDir, j -> {
            for (String job : jobs) {
                await("second attempt of " + job, () -> starts().stream()
                        .anyMatch(s -> s.getString("caller_job_path").equals(job) && s.getInt("attempt") == 2));
                second.put(job, copyIn(loaded(j, job), VarroaAgentTaskExecution.Phase.STARTING));
            }
        });
    }

    /** Marks the build record as one that read an engine value, so Jenkins drops the state at the load. */
    static void dropAtLoad(JenkinsSessionRule sessions, String job) throws IOException {
        Path record = sessions.getHome().toPath().resolve("jobs/" + job + "/builds/1/build.xml");
        String mark = "<" + VarroaSecretsMark.class.getName() + "><read>true</read><stopped>false</stopped></"
                + VarroaSecretsMark.class.getName() + ">";
        Files.writeString(record, Files.readString(record).replaceFirst("<actions>", "<actions>" + mark));
    }

    /** The live execution of the step of {@code run}. */
    static VarroaAgentTaskExecution executionOf(WorkflowRun run) throws Exception {
        for (StepExecution step : run.getExecution().getCurrentExecutions(false).get(30, TimeUnit.SECONDS)) {
            if (step instanceof VarroaAgentTaskExecution) {
                return (VarroaAgentTaskExecution) step;
            }
        }
        throw new AssertionError("the build has no live step");
    }

    static void await(String what, BooleanSupplier condition) throws InterruptedException {
        long end = System.nanoTime() + TimeUnit.SECONDS.toNanos(60);
        while (!condition.getAsBoolean()) {
            assertTrue("no " + what + " in 60 seconds", System.nanoTime() < end);
            Thread.sleep(20);
        }
    }

    /** One execution of the step with a mock of its context. */
    static final class Direct {
        final VarroaAgentTaskExecution execution;
        final CompletableFuture<Object> outcome = new CompletableFuture<>();
        final Run<?, ?> run;
        /** While {@code true}, the context finds no build, as before Jenkins loaded it. */
        volatile boolean buildIsMissing;

        private Direct(WorkflowRun run, Supplier<ListenableFuture<Void>> saves,
                Function<StepContext, VarroaAgentTaskExecution> make) throws Exception {
            this.run = run;
            StepContext context = mock(StepContext.class);
            when(context.get(Run.class)).thenAnswer(i -> {
                if (buildIsMissing) {
                    throw new IOException("no build");
                }
                return run;
            });
            when(context.get(FlowExecution.class)).thenReturn(run.getExecution());
            when(context.get(TaskListener.class)).thenReturn(TaskListener.NULL);
            when(context.saveState()).thenAnswer(i -> saves.get());
            doAnswer(i -> outcome.complete(i.getArgument(0))).when(context).onSuccess(any());
            doAnswer(i -> outcome.completeExceptionally(i.getArgument(0))).when(context).onFailure(any());
            execution = make.apply(context);
        }

        /** The failure of the step. */
        Throwable failure() throws Exception {
            return outcome.handle((value, failure) -> {
                assertTrue("the step answered " + value, failure != null);
                return failure;
            }).get(60, TimeUnit.SECONDS);
        }

        boolean hasEntry() {
            return VarroaTaskWaitAction.entries(run).stream()
                    .anyMatch(e -> e.executionId.equals(execution.taskStepId()));
        }

        /** Stops the execution as Jenkins does. */
        void stop() {
            try {
                execution.stop(new InterruptedException("stopped"));
            } catch (Exception e) {
                throw new IllegalStateException(e);
            }
        }

        /** Starts the execution, which must not end the step. */
        Direct started() throws Exception {
            assertEquals(false, execution.start());
            return this;
        }
    }

    /**
     * Replaces the timer of Jenkins and holds each task with a delay in a range, until the test runs it. Each other
     * task goes to the real timer. An instance from before a session stays for the start of Jenkins in it.
     */
    static final class HeldTimer implements AutoCloseable {
        final List<Runnable> held = new CopyOnWriteArrayList<>();
        final List<Long> delays = new CopyOnWriteArrayList<>();
        private final ScheduledExecutorService real = Timer.get();
        private final ScheduledExecutorService proxy;

        HeldTimer(long fromMillis, long toMillis) throws ReflectiveOperationException {
            this(VarroaAgentTaskExecution.class, fromMillis, toMillis);
        }

        private HeldTimer(Class<?> owner, long fromMillis, long toMillis) throws ReflectiveOperationException {
            proxy = (ScheduledExecutorService) Proxy.newProxyInstance(getClass().getClassLoader(),
                    new Class<?>[] {ScheduledExecutorService.class}, (self, method, args) -> {
                        if (method.getName().equals("schedule") && args[0] instanceof Runnable
                                && args[0].getClass().getName().startsWith(owner.getName())) {
                            long delay = ((TimeUnit) args[2]).toMillis((Long) args[1]);
                            if (delay >= fromMillis && delay <= toMillis) {
                                delays.add(delay);
                                held.add((Runnable) args[0]);
                                return mock(ScheduledFuture.class);
                            }
                        }
                        try {
                            return method.invoke(real, args);
                        } catch (InvocationTargetException e) {
                            throw e.getCause();
                        }
                    });
            timer().set(null, proxy);
        }

        /** Holds the limits of the starts. */
        static HeldTimer limits() throws ReflectiveOperationException {
            return new HeldTimer(TWO_MINUTES - 10_000L, TWO_MINUTES);
        }

        /** Holds the waits between two attempts of an hour. */
        static HeldTimer attempts() throws ReflectiveOperationException {
            return new HeldTimer(TimeUnit.MINUTES.toMillis(30), TimeUnit.HOURS.toMillis(1));
        }

        /** Holds the task with which Jenkins ends the steps of an interrupted build by force. */
        static HeldTimer forcedEnd() throws ReflectiveOperationException {
            long grace = WorkflowRun.termGracePeriod().toMillis();
            return new HeldTimer(WorkflowRun.class, grace, grace);
        }

        private static Field timer() throws ReflectiveOperationException {
            Field field = Timer.class.getDeclaredField("executorService");
            field.setAccessible(true);
            return field;
        }

        void run(int index) {
            held.get(index).run();
        }

        @Override
        public void close() throws ReflectiveOperationException {
            // The stop of Jenkins removes the timer, and the next session makes its own one.
            if (timer().get(null) == proxy) {
                timer().set(null, real);
            }
        }
    }

    static Direct direct(WorkflowRun run, boolean propagate, Supplier<ListenableFuture<Void>> saves) throws Exception {
        return direct(run, saves, context ->
                VarroaAgentTaskExecution.start(context, "review", Map.of("pr", "7"), true, propagate));
    }

    /** A start with {@code wait: false}. */
    static Direct directNoWait(WorkflowRun run, boolean propagate) throws Exception {
        return direct(run, () -> Futures.immediateFuture(null), context ->
                VarroaAgentTaskExecution.start(context, "review", Map.of("pr", "7"), false, propagate));
    }

    /** A join of {@link #STARTED_STEP}. */
    static Direct directJoin(WorkflowRun run, Supplier<ListenableFuture<Void>> saves) throws Exception {
        return direct(run, saves, context -> VarroaAgentTaskExecution.join(context, STARTED_STEP, 1));
    }

    static Direct directJoin(WorkflowRun run) throws Exception {
        return directJoin(run, () -> Futures.immediateFuture(null));
    }

    static Direct direct(WorkflowRun run, Supplier<ListenableFuture<Void>> saves,
            Function<StepContext, VarroaAgentTaskExecution> make) throws Exception {
        // Jenkins does not know such an execution, so the periodic work would cancel it as a lost one.
        new VarroaTaskWaitWork.Stopping().onBeforeShutdown();
        return new Direct(run, saves, make);
    }

    static Direct direct(WorkflowRun run) throws Exception {
        return direct(run, true, () -> Futures.immediateFuture(null));
    }
}
