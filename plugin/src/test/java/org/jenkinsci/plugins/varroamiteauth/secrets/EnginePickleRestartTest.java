package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Result;
import hudson.util.Secret;

import java.nio.file.Files;
import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.pickles.Pickle;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

public class EnginePickleRestartTest {

    private static final String AFTER = "echo \"token length ${env.TOKEN.length()} <${env.TOKEN}>\"\n"
            + "  env.KEY.split('\\n').each { echo \"line <${it}>\" }";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private void startAndRestart() throws Throwable {
        sessions.then(j -> SecretsHarness.startAtInput(j, "", AFTER));
        SecretsHarness.newProcess();
        engine.stub.requests.clear();
    }

    private void assertValuesAfterResume(JenkinsRule j, WorkflowRun run, String token) throws Exception {
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("token length " + token.length() + " <****>", run);
        j.assertLogContains("line <****>", run);
        StoredValueSearch search = new StoredValueSearch(token, SecretsHarness.KEY);
        assertFalse("the log is masked after the resume", search.isIn(
                JenkinsRule.getLog(run).getBytes(java.nio.charset.StandardCharsets.UTF_8)));
    }

    @Test
    public void stepStateHoldsNoPlainValue() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.startAtInput(j, "", AFTER);
            StoredValueSearch search = new StoredValueSearch(SecretsHarness.TOKEN, SecretsHarness.KEY);
            assertTrue("the search finds the encrypted form of Jenkins", search.isIn(
                    ("x" + Secret.fromString(SecretsHarness.TOKEN).getEncryptedValue()).getBytes()));
            SecretsHarness.await("the program holds the references", () -> {
                try {
                    return new String(Files.readAllBytes(run.getRootDir().toPath().resolve("program.dat")),
                            java.nio.charset.StandardCharsets.ISO_8859_1).contains("app/deploy");
                } catch (java.io.IOException e) {
                    return false;
                }
            });
            assertEquals(List.of(), search.filesIn(run.getRootDir().toPath()));
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }

    @Test
    public void resumeUsesThePresentValue() throws Throwable {
        startAndRestart();
        String present = SecretsHarness.TOKEN + "-present";
        engine.stub.putSecret("app/deploy", "token", present);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            assertValuesAfterResume(j, run, present);
            List<String> reads = engine.stub.bodiesFor(StubLoopback.SECRETS_READ_PATH);
            assertEquals("the whole block is one read", 1, reads.size());
            assertTrue(reads.get(0).contains("\"resumed\":true"));
            assertTrue(reads.get(0).contains(SecretsHarness.RUN_ID));
        });
    }

    @Test
    public void resumeWaitsForTheEngine() throws Throwable {
        startAndRestart();
        engine.stub.refuseSecrets("EngineLocked", "", "The secrets engine is locked.", true);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForMessage("The secrets engine is locked. (EngineLocked)", run);
            assertTrue(run.isBuilding());
            engine.stub.setSecretsReply(null);
            assertValuesAfterResume(j, run, SecretsHarness.TOKEN);
        });
    }

    /** The mite answers this status until it has the first configuration. */
    @Test
    public void resumeWaitsForFirstState() throws Throwable {
        startAndRestart();
        engine.stub.refuseSecrets("IdentityUnavailable", "", "The identity service does not answer.", true);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForMessage("(IdentityUnavailable)", run);
            engine.stub.setSecretsReply(new StubLoopback.Reply(503, ""));
            SecretsHarness.await("more reads", () ->
                    engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size() > 3);
            assertTrue(run.isBuilding());
            engine.stub.setSecretsReply(null);
            assertValuesAfterResume(j, run, SecretsHarness.TOKEN);
        });
    }

    @Test
    public void aRefusalThatCannotPassEndsTheResume() throws Throwable {
        startAndRestart();
        engine.stub.refuseSecrets("LoginRefused", "ref", "The engine refuses the claim ref of this build.", false);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.FAILURE, run);
            j.assertLogContains("The engine refuses the claim ref of this build. (LoginRefused)", run);
        });
    }

    @Test
    public void abortEndsTheWait() throws Throwable {
        startAndRestart();
        engine.stub.refuseSecrets("EngineLocked", "", "The secrets engine is locked.", true);
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            j.waitForMessage("(EngineLocked)", run);
            run.doStop();
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.ABORTED, run);
            int reads = engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size();
            Thread.sleep(5_000L);
            assertTrue("the tries end with the build",
                    engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size() <= reads + 1);
        });
    }

    @Test
    public void alternativesSplitEachPattern() throws Throwable {
        sessions.then(j -> {
            for (String value : List.of("plain-stub", "stub\\E|\\Qstub", "\\Qstub\\E", "stub\\E", "a|b.*[c]", "stub'with\"quotes",
                    "stub $HOME `x`", "stub\nline two")) {
                List<String> parts = EnginePickleFactory.alternatives(value);
                assertFalse(value, parts.isEmpty());
                for (String part : parts) {
                    assertTrue(value + " " + part, part.startsWith("\\Q") && part.endsWith("\\E"));
                    java.util.regex.Pattern.compile(part);
                }
                assertTrue(value, parts.stream().anyMatch(part ->
                        java.util.regex.Pattern.compile(part).matcher(value).matches()));
            }
        });
    }

    /** The factory finds the run of a save. A change of Jenkins that breaks this lookup fails here. */
    @Test
    public void aSecretOfAnotherStepGetsAReference() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.startAtInput(j, "", AFTER);
            EnginePickleFactory factory = new EnginePickleFactory();
            Secret copy = Secret.fromString(SecretsHarness.TOKEN);
            // This is also the state after a change of the private field of Jenkins.
            assertNull("no save runs on this thread", EnginePickleFactory.savingRun());
            assertTrue("a value of a live run gets a reference with no known run",
                    factory.writeReplace(copy) instanceof EnginePickleFactory.EngineSecretPickle);
            assertTrue(factory.writeReplace(Patterns.of(SecretsHarness.TOKEN)) instanceof EnginePickleFactory.EngineSecretPickle);
            assertNull(factory.writeReplace(Secret.fromString("other-stub-value")));
            java.lang.reflect.Field field = org.jenkinsci.plugins.workflow.cps.CpsFlowExecution.class
                    .getDeclaredField("PROGRAM_STATE_SERIALIZATION");
            field.setAccessible(true);
            @SuppressWarnings("unchecked")
            ThreadLocal<Object> saving = (ThreadLocal<Object>) field.get(null);
            saving.set(run.getExecution());
            try {
                assertEquals(run, EnginePickleFactory.savingRun());
                assertTrue(factory.writeReplace(copy) instanceof EnginePickleFactory.EngineSecretPickle);
                Pickle mask = factory.writeReplace(Patterns.of("other-stub-value", SecretsHarness.TOKEN));
                assertTrue(mask instanceof EnginePickleFactory.EngineSecretPickle);
                assertNull("another value keeps the form of Jenkins", factory.writeReplace(Secret.fromString("other-stub-value")));
                assertNull(factory.writeReplace(Patterns.of("other-stub-value")));
                assertNull(factory.writeReplace("text"));
            } finally {
                saving.remove();
            }
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
        });
    }

    /** The pattern that the step {@code withCredentials} saves. */
    private static final class Patterns {
        static Secret of(String... values) {
            return Secret.fromString(org.jenkinsci.plugins.credentialsbinding.masking.SecretPatterns
                    .getAggregateSecretPattern(List.of(values)).pattern());
        }
    }
}
