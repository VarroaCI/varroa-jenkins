package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Result;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

public class VarroaWithSecretsStepTest {

    private static final String ENTRY = "[path: 'app/deploy', field: 'token', env: 'TOKEN']";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private WorkflowRun build(String script, Result result) throws Exception {
        WorkflowRun run = SecretsHarness.start(j, script);
        j.waitForCompletion(run);
        return j.assertBuildStatus(result, run);
    }

    private int reads() {
        return engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size();
    }

    @Test
    public void blockGetsItsValues() throws Exception {
        WorkflowRun run = build("def r = varroa.withSecrets(role: 'reader', secrets: [" + ENTRY
                + ", [path: 'app/deploy', field: 'key', env: 'KEY'], [path: 'app/deploy', field: 'token', env: 'AGAIN']]) {\n"
                + "  echo \"lengths ${env.TOKEN.length()} ${env.KEY.length()} ${env.AGAIN == env.TOKEN}\"\n"
                + "  echo \"token ${env.TOKEN} end\"\n"
                + "  env.TOKEN\n"
                + "}\n"
                + "echo \"after ${env.TOKEN} ${r}\"\n", Result.SUCCESS);
        j.assertLogContains("lengths " + SecretsHarness.TOKEN.length() + " " + SecretsHarness.KEY.length() + " true", run);
        j.assertLogContains("token **** end", run);
        j.assertLogContains("after null null", run);
        j.assertLogNotContains(SecretsHarness.TOKEN, run);
        assertEquals("all entries are one read", 1, reads());
        assertTrue(run.getAction(VarroaSecretsMark.class).isRead());
        assertTrue("the end of the run removes its values", EngineValues.of(run).isEmpty());
    }

    @Test
    public void oneRefusalStopsTheBlock() throws Exception {
        WorkflowRun run = build("varroa.withSecrets(role: 'reader', secrets: [" + ENTRY
                + ", [path: 'app/deploy', field: 'absent', env: 'OTHER']]) { echo 'in-body' }", Result.FAILURE);
        j.assertLogNotContains("in-body", run);
        j.assertLogContains("The role reader got no secret. The stub has no such value. (NotFound)", run);
        assertNull("a build with no value has no mark", run.getAction(VarroaSecretsMark.class));
    }

    @Test
    public void lockedEngineFailsAtOnce() throws Exception {
        engine.stub.refuseSecrets("EngineLocked", "", "The secrets engine is locked.", true);
        WorkflowRun run = build(String.format(SecretsHarness.BLOCK, ""), Result.FAILURE);
        j.assertLogContains("The secrets engine is locked. (EngineLocked)", run);
        j.assertLogNotContains("in-body", run);
        assertEquals("a new block does not wait for the engine", 1, reads());
    }

    @Test
    public void refusalTextIsInTheLog() throws Exception {
        engine.stub.refuseSecrets("LoginRefused", "ref_type",
                "The engine refuses the claim ref_type of this build.", false);
        WorkflowRun run = build(String.format(SecretsHarness.BLOCK, ""), Result.FAILURE);
        j.assertLogContains("The role reader got no secret. The engine refuses the claim ref_type of this build. (LoginRefused)",
                run);
    }

    @Test
    public void stepWithFeatureOff() throws Exception {
        engine.stub.setSecretsReply(new StubLoopback.Reply(404, "the secrets engine is off"));
        WorkflowRun run = build(String.format(SecretsHarness.BLOCK, ""), Result.FAILURE);
        j.assertLogContains("The engine or the path is not in the configuration."
                + " The secrets engine is off for this controller. (InvalidReference)", run);
    }

    /** The mite gives this answer when the cluster has no engine object. */
    @Test
    public void stepWithNoEngineObject() throws Exception {
        engine.stub.refuseSecrets("InvalidReference", "", "The engine or the path is not in the configuration.", false);
        WorkflowRun run = build(String.format(SecretsHarness.BLOCK, ""), Result.FAILURE);
        j.assertLogContains("The role reader got no secret. The engine or the path is not in the configuration."
                + " (InvalidReference)", run);
    }

    @Test
    public void aBuildWithNoIdentityGetsNoSecret() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, String.format(SecretsHarness.BLOCK, ""));
        WorkflowRun run = j.assertBuildStatus(Result.FAILURE, job.scheduleBuild2(0));
        j.assertLogContains("(IdentityRefused)", run);
        assertEquals(0, reads());
    }

    /** The role goes into the activity feed, so the plugin does not send a value there. */
    @Test
    public void aValueAsTheRoleIsNotSent() throws Exception {
        WorkflowRun run = build("def copy\nvarroa.withSecrets(role: 'reader', secrets: [" + ENTRY + "]) { copy = env.TOKEN }\n"
                + "varroa.withSecrets(role: 'reader', secrets: [" + ENTRY + "]) { echo 'second' }\n"
                + "varroa.withSecrets(role: copy, secrets: [" + ENTRY + "]) { echo 'third' }\n", Result.FAILURE);
        j.assertLogContains("second", run);
        j.assertLogNotContains("third", run);
        j.assertLogContains("The role is a value that this build got from the secrets engine.", run);
        j.assertLogNotContains(SecretsHarness.TOKEN, run);
        assertEquals(2, reads());
    }

    /** A user name can be equal to a role, and a loop reads it with that role again. */
    @Test
    public void aRoleThatIsAlsoAValueWorksInALoop() throws Exception {
        engine.stub.putSecret("app/deploy", "user", "payments-deploy");
        build("2.times { varroa.withSecrets(role: 'payments-deploy', secrets: ["
                + "[path: 'app/deploy', field: 'user', env: 'NAME']]) { echo 'in' } }\n", Result.SUCCESS);
        assertEquals(2, reads());
    }

    @Test
    public void eachLineIsMasked() throws Exception {
        String[] lines = SecretsHarness.KEY.split("\n");
        WorkflowRun run = build(String.format(SecretsHarness.BLOCK,
                "env.KEY.split('\\n').each { echo \"line <${it}>\" }\n  echo \"whole <${env.KEY.trim()}>\""), Result.SUCCESS);
        j.assertLogContains("line <****>", run);
        // The log filter gets one line at a time.
        j.assertLogContains("whole <****\n****>", run);
        for (String line : lines) {
            j.assertLogNotContains(line, run);
        }
    }

    @Test
    public void shortValueGivesAWarning() throws Exception {
        engine.stub.putSecret("app/deploy", "pin", "qzx7");
        engine.stub.putSecret("app/deploy", "digit", "7");
        String entries = "[path: 'app/deploy', field: 'pin', env: 'PIN'], [path: 'app/deploy', field: 'digit', env: 'DIGIT']";
        WorkflowRun run = build("2.times { varroa.withSecrets(role: 'reader', secrets: [" + entries + "]) {\n"
                + "  echo \"pin <${env.PIN}>\"\n} }\n", Result.SUCCESS);
        String log = JenkinsRule.getLog(run);
        String warning = "The value of `PIN` is short. Varroa cannot protect it well.";
        assertTrue(log, log.contains(warning));
        assertTrue(log, log.contains("The value of `DIGIT` is short. Varroa cannot protect it well."));
        assertEquals("one warning for each name", log.indexOf(warning), log.lastIndexOf(warning));
        j.assertLogContains("pin <****>", run);
        assertEquals(2, reads());
    }

    @Test
    public void openBlockNeedsNoRecorder() throws Exception {
        WorkflowRun run = SecretsHarness.startAtInput(j, "", "echo \"length ${env.TOKEN.length()}\"");
        engine.stub.stop();
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("length " + SecretsHarness.TOKEN.length(), run);
    }

    @Test
    public void eachArgumentErrorFailsBeforeACall() throws Exception {
        String[][] calls = {
            {"role: 'reader', secrets: [" + ENTRY + "], extra: 1", "does not know the key extra"},
            {"secrets: [" + ENTRY + "]", "The key role needs a text."},
            {"role: '', secrets: [" + ENTRY + "]", "The key role needs a text."},
            {"role: 'reader', engine: ' ', secrets: [" + ENTRY + "]", "The key engine needs a text."},
            {"role: 'reader'", "needs a list with one entry or more"},
            {"role: 'reader', secrets: []", "needs a list with one entry or more"},
            {"role: 'reader', secrets: ['x']", "Each entry of secrets is a map"},
            {"role: 'reader', secrets: [[path: 'a', field: 'b', env: 'C', d: 1]]", "does not know the key d"},
            {"role: 'reader', secrets: [[path: 'a', env: 'C']]", "The key field needs a text."},
            {"role: 'reader', secrets: [[path: 'a', field: 'b', env: '1C']]", "is not a name of an environment variable"},
            {"role: 'reader', secrets: [[path: 'a', field: 'b', env: 'C-D']]", "is not a name of an environment variable"},
            {"role: 'reader', secrets: [" + ENTRY + ", " + ENTRY + "]", "Two entries have the env TOKEN."},
            {"role: 'reader', secrets: (0..256).collect { [path: 'a', field: 'b', env: \"E${it}\"] }",
                "at most 256 fields"},
            {"role: 'reader', secrets: (0..32).collect { [path: \"a${it}\", field: 'b', env: \"E${it}\"] }",
                "at most 32 different paths"},
        };
        StringBuilder script = new StringBuilder();
        for (String[] call : calls) {
            script.append("try { varroa.withSecrets(").append(call[0])
                    .append(") { echo 'in-body' } } catch (e) { echo \"refused: ${e.message}\" }\n");
        }
        WorkflowRun run = build(script.toString(), Result.SUCCESS);
        for (String[] call : calls) {
            j.assertLogContains(call[1], run);
        }
        j.assertLogNotContains("in-body", run);
        assertEquals(0, reads());
    }
}
