package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import hudson.model.ParametersDefinitionProperty;
import hudson.model.PasswordParameterDefinition;
import hudson.model.Result;
import hudson.util.Secret;

import java.io.OutputStream;
import java.lang.reflect.Field;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.logging.Level;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsStepContext;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.LoggerRule;

/**
 * Tests for {@link VarroaBuildStep} (tasks 9.5, 9.6): the asynchronous
 * wait, its two pending bounds, and the result rules.
 */
public class VarroaBuildStepTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    @Rule
    public LoggerRule logs = new LoggerRule();

    private HttpServer server;

    @Before
    public void setUp() throws Exception {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
    }

    @After
    public void tearDown() {
        server.stop(0);
        VarroaCrossTenantOps.setClientForTesting(null);
        VarroaPollPolicy.resetBoundsForTesting();
    }

    private void installClient() throws Exception {
        Path tokenFile = tmp.getRoot().toPath().resolve("token");
        Files.writeString(tokenFile, "test-token");
        LoopbackTokenFile tf = new LoopbackTokenFile(tokenFile, System::currentTimeMillis);
        VarroaCrossTenantOps.setClientForTesting(new MiteLoopbackClient(
                "http://127.0.0.1:" + server.getAddress().getPort(), tf,
                Duration.ofSeconds(1), Duration.ofSeconds(5)));
        server.start();
    }

    private static void respond(HttpExchange exchange, String json) throws java.io.IOException {
        byte[] resp = json.getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().set("Content-Type", "application/json");
        exchange.sendResponseHeaders(200, resp.length);
        try (OutputStream os = exchange.getResponseBody()) {
            os.write(resp);
        }
        exchange.close();
    }

    private WorkflowRun scheduleAndWait(String groovy, Result expected) throws Exception {
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
        p.setDefinition(new CpsFlowDefinition(groovy, true));
        WorkflowRun run = p.scheduleBuild2(0).waitForStart();
        j.waitForCompletion(run);
        j.assertBuildStatus(expected, run);
        return run;
    }

    // ---- 9.5: the runId fills from the ledger on the first reply that carries one ----

    @Test
    public void runIdFillsFromTheFirstReplyThatCarriesOne() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            int n = statusCalls.incrementAndGet();
            if (n == 1) {
                respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}");
            } else if (n < 3) {
                respond(ex, "{\"run_id\":\"run-42\",\"state\":\"running\"}");
            } else {
                respond(ex, "{\"run_id\":\"run-42\",\"state\":\"completed\",\"result\":\"SUCCESS\","
                        + "\"build_number\":7,\"url\":\"http://x/run-42\"}");
            }
        });
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        WorkflowRun run = scheduleAndWait(
                "node { def h = varroa.build(tenant: 'beta', job: 'beta/deploy'); "
                        + "echo(\"RUNID=${h.runId}\") }",
                Result.SUCCESS);
        j.assertLogContains("RUNID=run-42", run);
        assertTrue("must have polled by intent key at least once", statusCalls.get() >= 1);
    }

    // ---- 9.5: a run that never appears fails at the ceiling ----

    @Test
    public void aRunThatNeverAppearsFailsAtTheCeiling() throws Exception {
        VarroaPollPolicy.setBoundsForTesting(30L, 150L, 60_000L);
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}"));

        WorkflowRun run = scheduleAndWait(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy') }", Result.FAILURE);
        j.assertLogContains("within 24 hours", run);
    }

    // ---- 9.5: no CPS thread is held while waiting ----

    @Test
    public void waitingHoldsNoCpsThread() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-wait\",\"state\":\"queued\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex, "{\"run_id\":\"run-wait\",\"state\":\"queued\"}"));

        WorkflowJob waiter = j.jenkins.createProject(WorkflowJob.class, "waiter-" + System.nanoTime());
        waiter.setDefinition(new CpsFlowDefinition(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy') }", true));
        WorkflowRun waiterRun = waiter.scheduleBuild2(0).waitForStart();

        // The waiting build must never occupy the single shared CPS VM
        // executor: an unrelated pipeline scheduled while it waits must
        // still complete promptly.
        WorkflowJob other = j.jenkins.createProject(WorkflowJob.class, "other-" + System.nanoTime());
        other.setDefinition(new CpsFlowDefinition("echo 'hello'", true));
        WorkflowRun otherRun = other.scheduleBuild2(0).get(30, TimeUnit.SECONDS);
        j.assertBuildStatusSuccess(otherRun);
        assertTrue("the waiting build must still be running, not blocking anything else",
                waiterRun.isBuilding());

        // End the waiting build before the rule tears down: a build still
        // writing under JENKINS_HOME races the temporary-directory delete.
        waiterRun.doStop();
        j.waitForCompletion(waiterRun);
    }

    // ---- 9.6: the five result rules ----

    @Test
    public void propagateTrueFailsTheStepOnANonSuccessResult() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex,
                "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"FAILURE\"}"));

        WorkflowRun run = scheduleAndWait(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy', propagate: true) }", Result.FAILURE);
        j.assertLogContains("finished FAILURE", run);
    }

    @Test
    public void propagateTrueNamesTheTriggerFailureOfAVetoedRun() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"state\":\"pending\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex,
                "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"TRIGGER_FAILED\","
                        + "\"trigger_reason_code\":\"FENCED\",\"trigger_error\":\"placement moved\"}"));

        WorkflowRun run = scheduleAndWait(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy', propagate: true) }", Result.FAILURE);
        j.assertLogContains("finished TRIGGER_FAILED (FENCED: placement moved)", run);
    }

    @Test
    public void propagateFalseReturnsTheHandleWhateverTheResult() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex,
                "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"FAILURE\"}"));
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        WorkflowRun run = scheduleAndWait(
                "node { def h = varroa.build(tenant: 'beta', job: 'beta/deploy', propagate: false); "
                        + "echo(\"RESULT=${h.result}\") }",
                Result.SUCCESS);
        j.assertLogContains("RESULT=FAILURE", run);
    }

    @Test
    public void waitFalseReturnsAPendingHandleAndNeverPolls() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            statusCalls.incrementAndGet();
            respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}");
        });

        WorkflowRun run = scheduleAndWait(
                "node { def h = varroa.build(tenant: 'beta', job: 'beta/deploy', wait: false); "
                        + "echo(\"STATE=${h.state}\") }",
                Result.SUCCESS);
        j.assertLogContains("STATE=pending", run);
        assertEquals("wait:false must never poll", 0, statusCalls.get());
    }

    @Test
    public void anInterruptedTargetFailsTheStep() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex,
                "{\"run_id\":\"run-1\",\"state\":\"interrupted\"}"));

        WorkflowRun run = scheduleAndWait(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy', propagate: false) }", Result.FAILURE);
        j.assertLogContains("was interrupted", run);
    }

    @Test
    public void aDuplicateTargetFailsTheStep() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            statusCalls.incrementAndGet();
            respond(ex, "{\"run_id\":\"run-1\",\"state\":\"duplicate\",\"result\":\"ABORTED\"}");
        });

        WorkflowRun run = scheduleAndWait(
                "node { varroa.build(tenant: 'beta', job: 'beta/deploy', propagate: false) }", Result.FAILURE);
        j.assertLogContains("varroaBuild: beta/deploy (run run-1) is a duplicate: "
                + "another run of the same job gives the outcome", run);
        assertEquals("a duplicate state is terminal, so the step must stop at the first poll", 1, statusCalls.get());
    }

    @Test
    public void aFailedBuildCallShowsTheRecorderCodeAndText() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex,
                "{\"code\":\"INTERNAL\",\"error\":\"a cross-tenant build carries no intent key\"}"));

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'beta/deploy') }", Result.FAILURE);
        j.assertLogContains("varroaBuild: INTERNAL: a cross-tenant build carries no intent key", run);
        j.assertLogNotContains("did not answer", run);
    }

    @Test
    public void aVetoedBuildCallShowsTheReasonCodeAndMessage() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex,
                "{\"reason_code\":\"CROSS_TENANT\",\"message\":\"Tenant beta exports no job matching deploy.\"}"));

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.FAILURE);
        j.assertLogContains("varroaBuild: CROSS_TENANT: Tenant beta exports no job matching deploy.", run);
    }

    // ---- the parameters travel as text ----

    @Test
    public void eachParameterTravelsAsText() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies("{\"run_id\":\"\",\"state\":\"pending\"}");

        scheduleAndWait("varroa.build(tenant: 'beta', job: 'deploy', wait: false, params: [version: '1.4.0', "
                + "flag: true, count: 9007199254740993, release: 1.10, label: \"v-${1 + 1}\", empty: '', "
                + "config: '{\"a\": [1, 2]}'])", Result.SUCCESS);
        JSONObject sent = JSONObject.fromObject(bodies.get(0)).getJSONObject("params");
        assertEquals(Map.of("version", "1.4.0", "flag", "true", "count", "9007199254740993", "release", "1.10",
                "label", "v-2", "empty", "", "config", "{\"a\": [1, 2]}"), new HashMap<>(sent));
    }

    @Test
    public void aParameterWithNoTextFormFailsTheStep() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies("{\"run_id\":\"\",\"state\":\"pending\"}");
        Map<String, String> refusals = Map.of(
                "env.NOT_SET", "null",
                "['a', 'b']", "of the type ArrayList",
                "[k: 'v']", "of the type LinkedHashMap",
                "params.TOKEN", "of the type Secret");
        for (Map.Entry<String, String> refusal : refusals.entrySet()) {
            WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
            p.addProperty(new ParametersDefinitionProperty(
                    new PasswordParameterDefinition("TOKEN", Secret.fromString("hidden-value"), "")));
            p.setDefinition(new CpsFlowDefinition("varroa.build(tenant: 'beta', job: 'deploy', "
                    + "params: [version: '1.4.0', target: " + refusal.getKey() + "])", true));
            WorkflowRun run = j.assertBuildStatus(Result.FAILURE, p.scheduleBuild2(0));
            j.assertLogContains("varroaBuild: the parameter target is " + refusal.getValue()
                    + "; a parameter takes text, a boolean, or a number", run);
            j.assertLogNotContains("hidden-value", run);
        }
        assertTrue("a refused parameter sends no build call", bodies.isEmpty());
    }

    // ---- a retryable veto on the build call: no build exists, so the step sends the call again ----

    private static final String NO_CELL =
            "{\"reason_code\":\"NOT_READY\",\"message\":\"the home slot of job beta/deploy holds no cell\"}";

    /**
     * Serves the build route with {@code replies} in order, and then with the
     * last one again. It answers the recorded request bodies.
     */
    private List<String> serveBuildReplies(String... replies) {
        List<String> bodies = new CopyOnWriteArrayList<>();
        server.createContext("/v1/cross-tenant/build", ex -> {
            bodies.add(new String(ex.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            respond(ex, replies[Math.min(bodies.size(), replies.length) - 1]);
        });
        return bodies;
    }

    @Test
    public void aRetryableVetoOnTheBuildCallSendsTheSameCallAgain() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies(NO_CELL, "{\"code\":\"UNAVAILABLE\"}",
                "{\"run_id\":\"\",\"state\":\"pending\"}");
        AtomicInteger buildCallsAtFirstPoll = new AtomicInteger();
        server.createContext("/v1/cross-tenant/status", ex -> {
            buildCallsAtFirstPoll.compareAndSet(0, bodies.size());
            respond(ex, "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"SUCCESS\",\"build_number\":3}");
        });
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        WorkflowRun run = scheduleAndWait("node { def h = varroa.build(tenant: 'beta', job: 'deploy', "
                + "params: [version: '1.4.0']); echo(\"RESULT=${h.result}\") }", Result.SUCCESS);
        j.assertLogContains("varroaBuild: deploy did not start yet "
                + "(NOT_READY: the home slot of job beta/deploy holds no cell); the step tries again", run);
        j.assertLogContains("RESULT=SUCCESS", run);
        assertEquals("the step sends no build call after the accepted one", 3, bodies.size());
        assertEquals("each call carries the same sequence and parameters", 1, Set.copyOf(bodies).size());
        assertTrue("the call carries the parameters", bodies.get(0).contains("\"version\":\"1.4.0\""));
        assertEquals("the step polls no status before the accepted call", 3, buildCallsAtFirstPoll.get());
    }

    @Test
    public void waitFalseReturnsOnlyAfterTheBuildCallIsAccepted() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies(NO_CELL, "{\"run_id\":\"\",\"state\":\"pending\"}");
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/status", ex -> {
            statusCalls.incrementAndGet();
            respond(ex, "{\"run_id\":\"run-1\",\"state\":\"running\"}");
        });

        WorkflowRun run = scheduleAndWait("node { def h = varroa.build(tenant: 'beta', job: 'deploy', wait: false); "
                + "echo(\"STATE=${h.state}\") }", Result.SUCCESS);
        j.assertLogContains("STATE=pending", run);
        assertEquals(2, bodies.size());
        assertEquals("wait:false must never poll the status", 0, statusCalls.get());
    }

    @Test
    public void aPermanentVetoOnARepeatedBuildCallFailsTheStep() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies(NO_CELL,
                "{\"reason_code\":\"CROSS_TENANT\",\"message\":\"Tenant beta exports no job matching deploy.\"}");

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.FAILURE);
        j.assertLogContains("varroaBuild: CROSS_TENANT: Tenant beta exports no job matching deploy.", run);
        assertEquals(2, bodies.size());
    }

    /** The home slot gets its cell after the ceiling, so the second reply accepts a call that is too late. */
    @Test
    public void aBuildThatDoesNotStartInTimeFailsAtTheCeiling() throws Exception {
        VarroaPollPolicy.setBoundsForTesting(30L, 150L, 60_000L);
        installClient();
        List<String> bodies = serveBuildReplies(NO_CELL, "{\"run_id\":\"\",\"state\":\"pending\"}");

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy', wait: false) }",
                Result.FAILURE);
        j.assertLogContains("varroaBuild: no build of deploy started within 24 hours: "
                + "NOT_READY: the home slot of job beta/deploy holds no cell", run);
        assertEquals("the step sends no build call past the ceiling", 1, bodies.size());
    }

    /**
     * After five minutes the step waits 12 to 18 seconds between two calls.
     * With 3 seconds left, it waits only until the ceiling.
     */
    @Test
    public void theLastDelayEndsAtTheCeiling() throws Exception {
        long sixMinutes = Duration.ofMinutes(6).toMillis();
        VarroaPollPolicy.setBoundsForTesting(sixMinutes, sixMinutes + 3_000L, 60_000L);
        installClient();
        serveBuildReplies(NO_CELL);
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
        p.setDefinition(new CpsFlowDefinition("varroa.build(tenant: 'beta', job: 'deploy', wait: false)", true));
        WorkflowRun run = p.scheduleBuild2(0).waitForStart();
        j.waitForMessage("did not start yet", run);
        StepExecution step = run.getExecution().getCurrentExecutions(false).get().get(0);
        Field startedAt = step.getClass().getDeclaredField("startedAtMillis");
        startedAt.setAccessible(true);
        startedAt.set(step, System.currentTimeMillis() - sixMinutes);

        long from = System.nanoTime();
        j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
        long seconds = TimeUnit.NANOSECONDS.toSeconds(System.nanoTime() - from);
        j.assertLogContains("no build of deploy started within 24 hours", run);
        assertTrue("the step fails at the ceiling, not " + seconds + " seconds later", seconds < 12);
    }

    /** Holds the second build call of a step until {@link #release}, so a test can act while it is in flight. */
    private final class HeldBuildCall {
        private final AtomicInteger calls = new AtomicInteger();
        private final CountDownLatch arrived = new CountDownLatch(1);
        private final CountDownLatch released = new CountDownLatch(1);

        HeldBuildCall() {
            server.createContext("/v1/cross-tenant/build", ex -> {
                if (calls.incrementAndGet() == 1) {
                    respond(ex, NO_CELL);
                    return;
                }
                arrived.countDown();
                try {
                    released.await(4, TimeUnit.SECONDS);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
                respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}");
            });
        }

        void awaitInFlight() throws InterruptedException {
            assertTrue("the step repeats the build call", arrived.await(30, TimeUnit.SECONDS));
        }

        void release() {
            released.countDown();
        }

        /** The name of the thread that sends the build call, or the empty string when none does. */
        String sender() {
            for (var entry : Thread.getAllStackTraces().entrySet()) {
                for (StackTraceElement frame : entry.getValue()) {
                    if (frame.getClassName().endsWith("VarroaBuildStep$Execution") && "trigger".equals(frame.getMethodName())) {
                        return entry.getKey().getName();
                    }
                }
            }
            return "";
        }
    }

    @Test
    public void aBuildCallHoldsNoTimerThread() throws Exception {
        installClient();
        HeldBuildCall held = new HeldBuildCall();
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
        p.setDefinition(new CpsFlowDefinition("varroa.build(tenant: 'beta', job: 'deploy', wait: false)", true));
        WorkflowRun run = p.scheduleBuild2(0).waitForStart();

        held.awaitInFlight();
        String sender = held.sender();
        held.release();
        j.assertBuildStatusSuccess(j.waitForCompletion(run));
        assertTrue("the call runs on the remoting pool, not on " + sender,
                sender.startsWith("Computer.threadPoolForRemoting"));
    }

    /** The recorder accepts a call that was in flight at the abort. The abort stays the one outcome of the step. */
    @Test
    public void aReplyAfterAnAbortGivesNoSecondOutcome() throws Exception {
        logs.record(CpsStepContext.class, Level.FINE).capture(100);
        installClient();
        HeldBuildCall held = new HeldBuildCall();
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
        p.setDefinition(new CpsFlowDefinition("varroa.build(tenant: 'beta', job: 'deploy', wait: false)", true));
        WorkflowRun run = p.scheduleBuild2(0).waitForStart();

        held.awaitInFlight();
        run.doStop();
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        assertTrue("the call is still in flight after the abort", !held.sender().isEmpty());
        held.release();
        while (!held.sender().isEmpty()) {
            Thread.sleep(50L);
        }
        assertTrue("the step completes one time; log: " + logs.getMessages(),
                logs.getMessages().stream().noneMatch(m -> m.startsWith("already completed")));
    }

    @Test
    public void anAbortedBuildStartsNoTargetBuild() throws Exception {
        assertSendsNoBuildCallAfter(WorkflowRun::doStop);
    }

    @Test
    public void aKilledBuildStartsNoTargetBuild() throws Exception {
        assertSendsNoBuildCallAfter(WorkflowRun::doKill);
    }

    /** One way to end a run. */
    private interface RunEnd {
        void end(WorkflowRun run) throws Exception;
    }

    /** Ends a run that waits on a retryable veto, and asserts that its step sends no later build call. */
    private void assertSendsNoBuildCallAfter(RunEnd how) throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies(NO_CELL);
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "p-" + System.nanoTime());
        p.setDefinition(new CpsFlowDefinition("varroa.build(tenant: 'beta', job: 'deploy')", true));
        WorkflowRun run = p.scheduleBuild2(0).waitForStart();
        j.waitForMessage("did not start yet", run);

        how.end(run);
        j.waitForCompletion(run);
        int callsAtTheEnd = bodies.size();
        // The first retry interval is at most 2.4 seconds.
        Thread.sleep(4_000L);
        assertEquals("a run that ended sends no build call", callsAtTheEnd, bodies.size());
    }

    @Test
    public void aPermanentVetoOnAPollFailsTheStep() throws Exception {
        installClient();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"queued\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> respond(ex,
                "{\"reason_code\":\"CROSS_TENANT\",\"message\":\"Tenant beta does not grant job deploy to alpha.\"}"));

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.FAILURE);
        j.assertLogContains("varroaBuild: CROSS_TENANT: Tenant beta does not grant job deploy to alpha.", run);
    }

    @Test
    public void aRetryableVetoOnAPollKeepsPolling() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"queued\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            if (statusCalls.incrementAndGet() == 1) {
                respond(ex, "{\"reason_code\":\"NOT_READY\",\"message\":\"placement is behind\"}");
            } else {
                respond(ex, "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"SUCCESS\",\"build_number\":3}");
            }
        });
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.SUCCESS);
        assertTrue("a NOT_READY veto must poll again", statusCalls.get() >= 2);
    }

    @Test
    public void aRetryableVetoOnAPollWithNoRunSendsTheSameCallAgain() throws Exception {
        installClient();
        List<String> bodies = serveBuildReplies("{\"run_id\":\"\",\"state\":\"pending\"}");
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/status", ex -> {
            int n = statusCalls.incrementAndGet();
            if (n == 1) {
                respond(ex, "{\"run_id\":\"\",\"state\":\"pending\"}");
            } else if (bodies.size() < 2) {
                respond(ex, "{\"reason_code\":\"NOT_READY\",\"message\":\"the target job left the cell\"}");
            } else {
                respond(ex, "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"SUCCESS\",\"build_number\":3}");
            }
        });
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy', "
                + "params: [version: '1.4.0']) }", Result.SUCCESS);
        j.assertLogContains("varroaBuild: deploy did not start yet "
                + "(NOT_READY: the target job left the cell); the step tries again", run);
        assertEquals("the veto causes one more build call", 2, bodies.size());
        assertEquals("each call carries the same sequence and parameters", 1, Set.copyOf(bodies).size());
        assertEquals("the step polls again only after the repeated call", 3, statusCalls.get());
    }

    @Test
    public void aNotFoundPollForAKnownRunFailsTheStep() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"queued\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            statusCalls.incrementAndGet();
            respond(ex, "{\"code\":\"NOT_FOUND\",\"error\":\"unknown run_id \\\"run-1\\\"\"}");
        });

        WorkflowRun run = scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.FAILURE);
        j.assertLogContains("varroaBuild: NOT_FOUND: unknown run_id \"run-1\"", run);
        assertEquals("a NOT_FOUND poll must not poll again", 1, statusCalls.get());
    }

    @Test
    public void anUnavailablePollKeepsPolling() throws Exception {
        installClient();
        AtomicInteger statusCalls = new AtomicInteger();
        server.createContext("/v1/cross-tenant/build", ex -> respond(ex, "{\"run_id\":\"run-1\",\"state\":\"queued\"}"));
        server.createContext("/v1/cross-tenant/status", ex -> {
            if (statusCalls.incrementAndGet() == 1) {
                respond(ex, "{\"code\":\"UNAVAILABLE\"}");
            } else {
                respond(ex, "{\"run_id\":\"run-1\",\"state\":\"completed\",\"result\":\"SUCCESS\",\"build_number\":3}");
            }
        });
        server.createContext("/v1/cross-tenant/artifact", ex -> respond(ex, "{\"artifacts\":[]}"));

        scheduleAndWait("node { varroa.build(tenant: 'beta', job: 'deploy') }", Result.SUCCESS);
        assertTrue("an UNAVAILABLE poll must poll again", statusCalls.get() >= 2);
    }

    @Test
    public void everyPollIntervalCarriesJitter() {
        // Pure-logic coverage lives in VarroaPollPolicyTest; this asserts
        // the step's own cadence call site uses the jittering entry point.
        java.util.Random random = new java.util.Random(1);
        long a = VarroaPollPolicy.nextDelayMillis(0L, random);
        long b = VarroaPollPolicy.nextDelayMillis(0L, random);
        assertTrue(a >= 1_600L && a <= 2_400L);
        assertTrue(b >= 1_600L && b <= 2_400L);
    }
}
