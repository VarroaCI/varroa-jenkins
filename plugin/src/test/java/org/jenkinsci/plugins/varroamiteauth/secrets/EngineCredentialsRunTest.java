package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.Util;
import hudson.model.FreeStyleBuild;
import hudson.model.FreeStyleProject;
import hudson.model.Result;
import hudson.model.Saveable;
import hudson.model.listeners.SaveableListener;
import hudson.tasks.Shell;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.concurrent.atomic.AtomicReference;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.credentialsbinding.impl.SecretBuildWrapper;
import org.jenkinsci.plugins.credentialsbinding.impl.StringBinding;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

/** {@code withCredentials} with a declared id, in a build that lives over a restart of Jenkins. */
public class EngineCredentialsRunTest {

    private static final String PASSWORD = "stub-password-" + SecretsHarness.TOKEN;
    private static final String TEXT = "stub-text-" + SecretsHarness.TOKEN;
    private static final String FILE = "stub-file-" + SecretsHarness.TOKEN;
    private static final String STORE = "stub-store-" + SecretsHarness.TOKEN;

    private static final String EACH_KIND = "node {\n  withCredentials(["
            + "usernamePassword(credentialsId: 'a-user', usernameVariable: 'NAME', passwordVariable: 'PASSWORD'),\n"
            + "    usernameColonPassword(credentialsId: 'a-user', variable: 'BOTH'),\n"
            + "    string(credentialsId: 'a-text', variable: 'TEXT'),\n"
            + "    file(credentialsId: 'a-file', variable: 'FILE'),\n"
            + "    certificate(credentialsId: 'a-cert', keystoreVariable: 'STORE', passwordVariable: 'STORE_PASSWORD')]) {\n"
            + "    input 'go'\n"
            + "    echo \"lengths ${env.PASSWORD.length()} ${env.BOTH.length()} ${env.TEXT.length()} ${env.STORE_PASSWORD.length()}\"\n"
            + "    echo \"<${env.NAME}> <${env.PASSWORD}> <${env.BOTH}> <${env.TEXT}> <${env.STORE_PASSWORD}>\"\n"
            + "    echo \"file ${fileExists(env.FILE)} ${fileExists(env.STORE)}\"\n"
            + "  }\n}\n";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Before
    public void declare() throws Exception {
        engine.stub.declare("alpha", "a-user", "usernamePassword").literal("username", "deploy").field("password", PASSWORD);
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", TEXT);
        engine.stub.declare("alpha", "a-file", "secretFile").field("file", FILE);
        engine.stub.declare("alpha", "a-cert", "certificate")
                .field("keystore", EngineCredentialsTest.keystore(STORE)).field("password", STORE);
        engine.refresh();
    }

    private static String text(String body) {
        return "withCredentials([string(credentialsId: 'a-text', variable: 'TEXT')]) {\n" + body + "\n}\n";
    }

    private static String buildXml(WorkflowRun run) throws java.io.IOException {
        return Files.readString(run.getRootDir().toPath().resolve("build.xml"));
    }

    @Test
    public void credentialsIdStateHoldsNoValue() throws Throwable {
        StoredValueSearch search = new StoredValueSearch(PASSWORD, TEXT, FILE, STORE);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, EACH_KIND);
            SecretsHarness.awaitInput(run);
            engine.assertLastRead("run", SecretsHarness.RUN_ID, "", true);
            Path program = run.getRootDir().toPath().resolve("program.dat");
            SecretsHarness.await("the program holds each reference", () -> {
                try {
                    String saved = Files.readString(program, StandardCharsets.ISO_8859_1);
                    return List.of("a-user", "a-text", "a-cert").stream().allMatch(saved::contains);
                } catch (java.io.IOException e) {
                    return false;
                }
            });
            assertEquals(List.of(), search.filesIn(run.getRootDir().toPath()));
        });
        SecretsHarness.newProcess();
        engine.stub.requests.clear();
        // The list of the declarations is still empty here, as after a start with a slow mite.
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", TEXT + "-present");
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
            j.assertLogContains("lengths " + PASSWORD.length() + " " + ("deploy:" + PASSWORD).length() + " "
                    + (TEXT + "-present").length() + " " + STORE.length(), run);
            j.assertLogContains("<deploy> <****> <****> <****> <****>", run);
            j.assertLogContains("file true true", run);
            assertFalse(search.isIn(JenkinsRule.getLog(run).getBytes(StandardCharsets.UTF_8)));
            assertTrue(engine.declaredReads().toString(), engine.declaredReads().stream()
                    .allMatch(read -> read.getBoolean("resumed") && read.getBoolean("names_run")));
        });
    }

    @Test
    public void resumeSaysWhichCredentialWaits() throws Throwable {
        sessions.then(j -> SecretsHarness.awaitInput(SecretsHarness.start(j,
                text("input 'go'\necho \"length ${env.TEXT.length()}\""))));
        SecretsHarness.newProcess();
        engine.stub.refuseSecrets("EngineLocked", "", "The secrets engine is locked.", true);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForMessage("The block with the credential a-text waits, and Varroa tries again."
                    + " The credential a-text got no secret. The secrets engine is locked. (EngineLocked)", run);
            engine.stub.setSecretsReply(null);
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
            j.assertLogContains("length " + TEXT.length(), run);
        });
    }

    @Test
    public void aResumeWithNoFieldAnyMoreEnds() throws Throwable {
        sessions.then(j -> SecretsHarness.awaitInput(SecretsHarness.start(j, text("input 'go'"))));
        SecretsHarness.newProcess();
        engine.stub.declare("alpha", "a-text", "usernamePassword").field("password", PASSWORD);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.FAILURE, run);
            j.assertLogContains("The declaration gives no field secret any more. (InvalidReference)", run);
        });
    }

    @Test
    public void credentialsIdCopyStopsThePush() throws Throwable {
        sessions.then(j -> {
            engine.stub.takeRunState();
            WorkflowRun run = SecretsHarness.start(j,
                    text("def copy = [a: \"x${env.TEXT}\"]\ninput 'go'\necho \"kept ${copy.a.length()}\""));
            SecretsHarness.awaitInput(run);
            SecretsHarness.await("a drop", () -> !engine.drops().isEmpty());
            assertTrue(run.getAction(VarroaSecretsMark.class).isStopped());
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
            StoredValueSearch search = new StoredValueSearch(TEXT);
            for (StubLoopback.Recorded request : engine.stub.requestsFor(StubLoopback.RUN_STATE_PATH)) {
                assertFalse(search.isIn(request.bytes));
            }
        });
    }

    @Test
    public void credentialsIdMarksTheRun() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "input 'one'\n" + text("input 'two'"));
            SecretsHarness.awaitInput(run);
            assertNull(run.getAction(VarroaSecretsMark.class));
            // The first save with the mark comes before the block has any value in its environment.
            AtomicReference<Boolean> bound = new AtomicReference<>();
            SaveableListener.all().add(0, new SaveableListener() {
                @Override
                public void onChange(Saveable o, hudson.XmlFile file) {
                    VarroaSecretsMark mark = o == run ? run.getAction(VarroaSecretsMark.class) : null;
                    if (mark != null && mark.isRead()) {
                        bound.compareAndSet(null, !EngineValues.of(run).isEmpty());
                    }
                }
            });
            SecretsHarness.proceed(run);
            SecretsHarness.await("the block starts", () -> bound.get() != null && !EngineValues.of(run).isEmpty());
            assertFalse("the mark is on the disk before the value is in use", bound.get());
            assertTrue(buildXml(run).contains("<read>true</read>"));
            SecretsHarness.await("the second input", () -> run.getExecution() != null && inputIs(run, "two"));
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }

    private static boolean inputIs(WorkflowRun run, String message) {
        try {
            var action = run.getAction(org.jenkinsci.plugins.workflow.support.steps.input.InputAction.class);
            return action != null && action.getExecutions().stream().anyMatch(e -> message.equals(e.getInput().getMessage()));
        } catch (Exception e) {
            return false;
        }
    }

    /** A freestyle build has no program and no branch. It signs in as a job with an inline script does. */
    @Test
    public void aFreestyleBuildReadsAsItself() throws Throwable {
        sessions.then(j -> {
            Folder tenant = (Folder) SecretsHarness.job(j, "echo 'x'").getParent();
            FreeStyleProject job = tenant.createProject(FreeStyleProject.class, "plain");
            job.getBuildWrappersList().add(new SecretBuildWrapper(List.of(new StringBinding("TEXT", "a-text"))));
            job.getBuildersList().add(new Shell("echo \"length ${#TEXT}\"\necho \"<$TEXT>\""));
            FreeStyleBuild run = j.assertBuildStatusSuccess(
                    job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)));
            j.assertLogContains("length " + TEXT.length(), run);
            j.assertLogContains("<****>", run);
            engine.assertLastRead("run", SecretsHarness.RUN_ID, "", true);
            JSONObject read = engine.declaredReads().get(0);
            assertEquals("alpha/plain|plain|job|||", String.join("|", read.getString("item_path"), read.getString("job"),
                    read.getString("script"), read.getString("ref_type"), read.getString("ref"), read.getString("fork")));
            assertTrue(run.getAction(VarroaSecretsMark.class).isRead());
            assertEquals(List.of(), new StoredValueSearch(TEXT).filesIn(run.getRootDir().toPath()));
            SecretsHarness.await("the end of the build removes the values", () -> EngineValues.of(run).isEmpty());
        });
    }

    @Test
    public void failedMarkFailsTheRead() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "input 'go'\n" + text("echo 'in-body'"));
            SecretsHarness.awaitInput(run);
            Path xml = run.getRootDir().toPath().resolve("build.xml");
            Files.delete(xml);
            Files.createDirectory(xml);
            Files.writeString(xml.resolve("in-the-way"), "x");
            SecretsHarness.proceed(run);
            j.waitForCompletion(run);
            Util.deleteRecursive(xml.toFile());
            assertEquals(Result.FAILURE, run.getResult());
            j.assertLogContains("Varroa cannot save the mark of this build", run);
            j.assertLogNotContains("in-body", run);
            assertTrue(EngineValues.of(run).isEmpty());
        });
    }

    @Test
    public void aShortValueGivesAWarning() throws Throwable {
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", "yes");
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, text("echo 'one'") + text("echo 'two'"));
            SecretsHarness.assertSuccess(j, run);
            String warning = "The value of `a-text` is short. Varroa cannot protect it well.";
            String log = JenkinsRule.getLog(run);
            assertTrue(log.contains(warning));
            assertEquals("the line is in the log one time", log.indexOf(warning), log.lastIndexOf(warning));
        });
    }

    /** The two sides of the mark: a consumer that gives its run, and a poll that gives a run which ended. */
    @Test
    public void onlyALiveRunNamesItself() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "echo 'x'");
            SecretsHarness.assertSuccess(j, run);
            engine.stub.declare("alpha", "a-text", "secretText").field("secret", TEXT).hosts("git.example.org");
            var requirements = com.cloudbees.plugins.credentials.domains.URIRequirementBuilder
                    .fromUri("https://git.example.org/a").build();
            var polled = com.cloudbees.plugins.credentials.CredentialsProvider.findCredentialById("a-text",
                    org.jenkinsci.plugins.plaincredentials.StringCredentials.class, run, requirements);
            assertEquals(TEXT, polled.getSecret().getPlainText());
            engine.assertLastRead("item", SecretsHarness.RUN_ID, "git.example.org", false);
            assertTrue(engine.declaredReads().get(0).getBoolean("finished"));
            assertTrue("a read with no live run notes nothing", EngineValues.of(run).isEmpty());
            assertNull(run.getAction(VarroaSecretsMark.class));
        });
    }

    /** A credential of one job must not read as the run of another job. */
    @Test
    public void aRunOfAnotherJobIsNotTheReader() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.start(j, "input 'go'");
            SecretsHarness.awaitInput(run);
            WorkflowJob other = j.jenkins.getItemByFullName("alpha", Folder.class).createProject(WorkflowJob.class, "other");
            other.setDefinition(new CpsFlowDefinition("echo 'x'", true));
            var credential = new EngineSecretText(SecretsDeclarations.get().of("alpha").get(2), other, null, List.of());
            assertEquals("a-text", credential.getId());
            engine.stub.refuseSecrets("HostRefused", "", "x", false);
            org.junit.Assert.assertThrows(IllegalStateException.class,
                    () -> ((EngineSecretText) credential.forRun(run)).getSecret());
            engine.assertLastRead("item", "", "", false);
            assertEquals("alpha/other", engine.declaredReads().get(0).getString("item_path"));
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }
}
