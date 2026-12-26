package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.Result;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.UUID;
import java.util.function.BooleanSupplier;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.support.steps.input.InputAction;
import org.junit.rules.ExternalResource;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertTrue;

/** A stub mite with a secrets engine, and the build that the tests of this package run. */
final class SecretsHarness extends ExternalResource {

    static final String RUN_ID = "01990000-0000-7000-8000-00000000000a";
    static final String JOB = "alpha/deploy";

    /** Generated stubs. They are not a credential of anything. */
    static final String TOKEN = "stub<&>" + UUID.randomUUID() + "\"'";
    static final String KEY = "stub first line " + UUID.randomUUID() + "\nstub second line " + UUID.randomUUID() + "\n";

    static final String BLOCK = "varroa.withSecrets(role: 'reader', secrets: ["
            + "[path: 'app/deploy', field: 'token', env: 'TOKEN'], [path: 'app/deploy', field: 'key', env: 'KEY']]) {\n"
            + "  echo 'in-body'\n"
            + "  %s\n"
            + "}\n"
            + "echo 'after-body'\n";

    final StubLoopback stub = new StubLoopback();
    private Path tokenFile;

    @Override
    protected void before() throws Throwable {
        stub.start();
        stub.putSecret("app/deploy", "token", TOKEN);
        stub.putSecret("app/deploy", "key", KEY);
        tokenFile = Files.createTempDirectory("varroa-secrets").resolve("token");
        SecretsReader.setClientForTesting(stub.client(tokenFile));
    }

    @Override
    protected void after() {
        stub.release();
        stub.stop();
        SecretsReader.setClientForTesting(null);
        EngineValues.resetForTesting();
    }

    Path tokenFile() {
        return tokenFile;
    }

    /** Ends what this process holds, because both sessions of a restart test run in one process. */
    static void newProcess() {
        EngineValues.resetForTesting();
        StubLoopback.forgetProcess();
    }

    /** Makes a job of a hosted tenant. Its builds run as the service identity of the tenant, as on a cell. */
    static WorkflowJob job(JenkinsRule j, String script) throws Exception {
        StubLoopback.hostTenants(j, "alpha");
        Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
        WorkflowJob job = tenant.createProject(WorkflowJob.class, "deploy");
        job.setDefinition(new CpsFlowDefinition(script, true));
        return job;
    }

    static WorkflowRun start(JenkinsRule j, String script) throws Exception {
        return (WorkflowRun) job(j, script).scheduleBuild2(0, StubLoopback.runId(RUN_ID)).waitForStart();
    }

    /** Starts a build that waits at {@code input} in its block. */
    static WorkflowRun startAtInput(JenkinsRule j, String before, String after) throws Exception {
        WorkflowRun run = start(j, String.format(BLOCK, before + "\n  input 'go'\n  " + after));
        awaitInput(run);
        return run;
    }

    static WorkflowRun run(JenkinsRule j) {
        return j.jenkins.getItemByFullName(JOB, WorkflowJob.class).getBuildByNumber(1);
    }

    static void awaitInput(WorkflowRun run) throws Exception {
        await("the build waits at input", () -> {
            assertTrue("the build ended: " + logOf(run), run.isBuilding());
            InputAction action = run.getAction(InputAction.class);
            try {
                return action != null && !action.getExecutions().isEmpty();
            } catch (Exception e) {
                return false;
            }
        });
    }

    private static String logOf(WorkflowRun run) {
        try {
            return JenkinsRule.getLog(run);
        } catch (java.io.IOException e) {
            return e.toString();
        }
    }

    static void proceed(WorkflowRun run) throws Exception {
        awaitInput(run);
        run.getAction(InputAction.class).getExecutions().get(0).proceed(null);
    }

    static void assertSuccess(JenkinsRule j, WorkflowRun run) throws Exception {
        j.waitForCompletion(run);
        j.assertBuildStatus(Result.SUCCESS, run);
    }

    /** The chunks with content that went to the stored state. */
    List<StubLoopback.Recorded> stateChunks() {
        return stub.requestsFor(StubLoopback.RUN_STATE_PATH).stream()
                .filter(r -> !r.headers.containsKey("X-Varroa-Drop")).toList();
    }

    List<StubLoopback.Recorded> drops() {
        return stub.requestsFor(StubLoopback.RUN_STATE_PATH).stream()
                .filter(r -> r.headers.containsKey("X-Varroa-Drop")).toList();
    }

    static void await(String what, BooleanSupplier done) throws InterruptedException {
        long end = System.nanoTime() + 60_000_000_000L;
        while (!done.getAsBoolean() && System.nanoTime() - end < 0) {
            Thread.sleep(50L);
        }
        assertTrue(what, done.getAsBoolean());
    }
}
