package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import hudson.model.Result;

import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.List;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicBoolean;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsSessionRule;

/**
 * Proves that a build call that waits for a retry keeps its typed
 * parameters across a Jenkins restart. The first session refuses every
 * call with a retryable veto. The second session accepts the call, after
 * the step has loaded from the saved program. Each call must carry the
 * same text parameters.
 */
public class VarroaBuildStepResumeRestartTest {

    private static final String JOB = "resume-typed-params";

    private static final String BODY = "varroa.build(tenant: 'beta', job: 'deploy', wait: false, "
            + "params: [version: '1.4.0', flag: true, size: 'b'])";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    private HttpServer server;

    private final List<String> bodies = new CopyOnWriteArrayList<>();

    private final AtomicBoolean accept = new AtomicBoolean();

    @Before
    public void setUp() throws Exception {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/v1/cross-tenant/build", exchange -> {
            bodies.add(new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            respond(exchange, accept.get()
                    ? "{\"run_id\":\"run-1\",\"state\":\"queued\"}"
                    : "{\"reason_code\":\"NOT_READY\",\"message\":\"the home slot holds no cell\"}");
        });
        server.start();
    }

    @After
    public void tearDown() {
        server.stop(0);
        VarroaCrossTenantOps.setClientForTesting(null);
        VarroaPollPolicy.resetBoundsForTesting();
    }

    @Test
    public void aRestartKeepsTheTypedParametersOfTheWaitingBuildCall() throws Throwable {
        sessions.then(j -> {
            installClient();
            WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, JOB);
            job.setDefinition(new CpsFlowDefinition(BODY, true));
            WorkflowRun run = job.scheduleBuild2(0).waitForStart();
            j.waitForMessage("did not start yet", run);
        });
        int callsBeforeRestart = bodies.size();
        assertTrue("the first session sends a refused call", callsBeforeRestart >= 1);

        accept.set(true);
        sessions.then(j -> {
            WorkflowRun run = j.jenkins.getItemByFullName(JOB, WorkflowJob.class).getBuildByNumber(1);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.SUCCESS, run);
        });

        assertTrue("the restarted step sends a later call", bodies.size() > callsBeforeRestart);
        assertEquals("every call carries the same parameters", 1, Set.copyOf(bodies).size());
        String sent = bodies.get(bodies.size() - 1);
        assertTrue("the version stays text", sent.contains("\"version\":\"1.4.0\""));
        assertTrue("the boolean travels as text", sent.contains("\"flag\":\"true\""));
        assertFalse("the boolean does not travel as a JSON boolean", sent.contains("\"flag\":true"));
        assertTrue("the choice stays text", sent.contains("\"size\":\"b\""));
    }

    private void installClient() {
        try {
            Path tokenFile = sessions.getHome().toPath().resolve("token");
            Files.writeString(tokenFile, "test-token");
            LoopbackTokenFile tf = new LoopbackTokenFile(tokenFile, System::currentTimeMillis);
            VarroaCrossTenantOps.setClientForTesting(new MiteLoopbackClient(
                    "http://127.0.0.1:" + server.getAddress().getPort(), tf,
                    Duration.ofSeconds(1), Duration.ofSeconds(5)));
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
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
}
