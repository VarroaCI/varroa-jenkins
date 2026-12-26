package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Result;
import hudson.security.ACL;
import hudson.security.ACLContext;
import hudson.util.Secret;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.PrintWriter;
import java.io.StringReader;
import java.io.StringWriter;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.varroamiteauth.VarroaRunTriggerAction;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.kohsuke.stapler.StaplerRequest2;
import org.kohsuke.stapler.StaplerResponse2;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.authority.SimpleGrantedAuthority;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

public class VarroaSecretsMarkTest {

    private static final String NOT_STORED =
            "Varroa does not store the state of this build. The build ends with its cell.";

    private static final EngineReference REFERENCE = new EngineReference.Read(
            "main", "reader", java.util.Map.of("app/deploy", List.of("token"))).reference("app/deploy", "token");

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private static String buildXml(WorkflowRun run) throws IOException {
        return Files.readString(run.getRootDir().toPath().resolve("build.xml"));
    }

    @Test
    public void markIsSavedBeforeTheValue() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "input 'go'");
            SecretsHarness.awaitInput(run);
            assertFalse(buildXml(run).contains("VarroaSecretsMark"));
            Secret value = Secret.fromString(SecretsHarness.TOKEN);
            EngineValues.add(run, REFERENCE, value);
            assertTrue("the mark is on the disk when the caller gets the value", buildXml(run).contains("<read>true</read>"));
            assertEquals(List.of(value), List.copyOf(EngineValues.of(run)));
            assertEquals(REFERENCE, EngineValues.referenceOf(value).orElseThrow());
            assertFalse(run.getAction(VarroaSecretsMark.class).isStopped());
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }

    @Test
    public void failedSaveFailsTheRead() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "input 'go'");
            SecretsHarness.awaitInput(run);
            Path xml = run.getRootDir().toPath().resolve("build.xml");
            byte[] saved = Files.readAllBytes(xml);
            Files.delete(xml);
            Files.createDirectory(xml);
            Files.writeString(xml.resolve("in-the-way"), "x");
            Secret value = Secret.fromString(SecretsHarness.TOKEN);
            assertThrows(IOException.class, () -> EngineValues.add(run, REFERENCE, value));
            assertTrue("no value is noted", EngineValues.of(run).isEmpty());
            assertTrue(EngineValues.referenceOf(value).isEmpty());
            hudson.AbortException refused = assertThrows(hudson.AbortException.class,
                    () -> VarroaWithSecretsStep.note(run, java.util.Map.of(REFERENCE, value)));
            assertFalse("the text holds no path", refused.getMessage().contains(xml.toString()));

            Files.delete(xml.resolve("in-the-way"));
            Files.delete(xml);
            Files.write(xml, saved);
            EngineValues.add(run, REFERENCE, value);
            assertTrue("the next read saves again", buildXml(run).contains("<read>true</read>"));
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }

    private void startWithAValue() throws Throwable {
        sessions.then(j -> {
            engine.stub.takeRunState();
            SecretsHarness.startAtInput(j, "", "echo \"length ${env.TOKEN.length()}\"");
            SecretsHarness.await("the state is stored before the restart", () -> !engine.stateChunks().isEmpty());
            assertTrue(engine.drops().isEmpty());
        });
        engine.stub.release();
        SecretsHarness.newProcess();
        engine.stub.requests.clear();
    }

    private void assertStopped(JenkinsRule j, WorkflowRun run) throws Exception {
        assertTrue(run.getAction(VarroaSecretsMark.class).isStopped());
        SecretsHarness.await("a drop", () -> !engine.drops().isEmpty());
        j.waitForMessage(NOT_STORED, run);
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("length " + SecretsHarness.TOKEN.length(), run);
        String log = JenkinsRule.getLog(run);
        assertEquals("the line is in the log one time", log.indexOf(NOT_STORED), log.lastIndexOf(NOT_STORED));
        // More than one window of the pusher, and the restart copy.
        Thread.sleep(5_000L);
        assertTrue("no chunk with content leaves the cell", engine.stateChunks().isEmpty());
        assertEquals(1, engine.drops().size());
        assertEquals(SecretsHarness.RUN_ID, engine.drops().get(0).headers.get("X-Varroa-Run-Id"));
        assertEquals("1", engine.drops().get(0).headers.get("X-Varroa-Build-Number"));
        assertEquals(0, engine.drops().get(0).bytes.length);
    }

    @Test
    public void marksStoppedAfterRestart() throws Throwable {
        startWithAValue();
        engine.stub.takeRunState();
        sessions.then(j -> assertStopped(j, SecretsHarness.run(j)));
    }

    /** A move writes the files of the build into a cell that runs, and then asks Jenkins to load the build. */
    @Test
    public void marksStoppedAfterAdoption() throws Throwable {
        startWithAValue();
        engine.stub.takeRunState();
        Path build = sessions.getHome().toPath().resolve("jobs/alpha/jobs/deploy/builds/1");
        Path away = sessions.getHome().toPath().resolve("moved-build");
        Files.move(build, away);
        sessions.then(j -> {
            assertNull(SecretsHarness.run(j));
            Files.move(away, build);
            // A mite writes the files before the job looks for its builds again.
            j.jenkins.getItemByFullName(SecretsHarness.JOB, WorkflowJob.class).doReload();
            JSONObject answer = loadBuild();
            assertTrue(answer.toString(), answer.getBoolean("building"));
            assertStopped(j, SecretsHarness.run(j));
        });
    }

    private static JSONObject loadBuild() throws Exception {
        StaplerRequest2 req = mock(StaplerRequest2.class);
        when(req.getMethod()).thenReturn("POST");
        when(req.getReader()).thenReturn(new BufferedReader(new StringReader(
                "{\"jobPath\":\"" + SecretsHarness.JOB + "\",\"buildNumber\":1}")));
        StringWriter body = new StringWriter();
        StaplerResponse2 rsp = mock(StaplerResponse2.class);
        when(rsp.getWriter()).thenReturn(new PrintWriter(body, true));
        try (ACLContext ctx = ACL.as2(new UsernamePasswordAuthenticationToken(
                "mite", "", List.of(new SimpleGrantedAuthority("ROLE:varroa:system-mite"))))) {
            new VarroaRunTriggerAction().doLoadBuild(req, rsp);
        }
        return JSONObject.fromObject(body.toString());
    }

    @Test
    public void aFinishedBuildDropsNothing() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, String.format(SecretsHarness.BLOCK, ""));
            SecretsHarness.assertSuccess(j, run);
        });
        SecretsHarness.newProcess();
        engine.stub.takeRunState();
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            assertEquals(Result.SUCCESS, run.getResult());
            assertTrue(run.getAction(VarroaSecretsMark.class).isRead());
            assertFalse(run.getAction(VarroaSecretsMark.class).isStopped());
            Thread.sleep(1_000L);
            assertTrue(engine.drops().isEmpty());
        });
    }
}
