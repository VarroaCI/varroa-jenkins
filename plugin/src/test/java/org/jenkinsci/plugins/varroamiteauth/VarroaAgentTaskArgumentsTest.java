package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;

import hudson.model.Result;

import java.util.List;

import org.jenkinsci.plugins.workflow.flow.FlowDurabilityHint;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.job.properties.DurabilityHintJobProperty;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/** The arguments of the agent task step at its two doors: the wrapper and the registered step. */
public class VarroaAgentTaskArgumentsTest {

    private static final List<String> DOORS = List.of("varroa.agentTask", "varroaAgentTask");

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    private int jobs;

    @Before
    public void setUp() throws Exception {
        harness.start(tmp.getRoot().toPath());
        harness.onStart = body -> TaskStepHarness.completed(null);
    }

    @After
    public void tearDown() {
        harness.stop();
    }

    private WorkflowRun run(Result want, String script) throws Exception {
        WorkflowRun run = TaskStepHarness.build(j, "job-" + ++jobs, script);
        j.assertBuildStatus(want, j.waitForCompletion(run));
        return run;
    }

    private void refused(String script, String... texts) throws Exception {
        WorkflowRun run = run(Result.FAILURE, script);
        for (String text : texts) {
            j.assertLogContains(text, run);
        }
        assertEquals("a refused call sends no request", 0, harness.starts().size());
        assertEquals("a refused call leaves no entry", 0, VarroaTaskWaitAction.entries(run).size());
    }

    /** A script cannot name a revision, a credential, or a caller, also with a null value. */
    @Test
    public void argumentsOfBothDoorsRefuseEachForbiddenName() throws Exception {
        StringBuilder script = new StringBuilder();
        List<String> names = List.of("repository", "ref", "commit", "credentialsId", "token", "tenant",
                "caller_job_path", "caller_run_id", "caller_instance", "cluster", "step_id", "attempt", "join");
        for (String door : DOORS) {
            for (String name : names) {
                for (String value : List.of("'x'", "null", "\"${1}\"")) {
                    script.append("try { ").append(door).append("(task: 'review', ").append(name).append(": ").append(value)
                            .append("); echo 'ACCEPTED' } catch (e) { echo '").append(door).append(' ').append(name)
                            .append(" -> ' + e.message }\n");
                }
            }
        }
        WorkflowRun run = run(Result.SUCCESS, script.toString());
        j.assertLogNotContains("ACCEPTED", run);
        for (String door : DOORS) {
            for (String name : names) {
                j.assertLogContains(door + " " + name + " -> varroaAgentTask: the argument `" + name
                        + "` is not allowed.", run);
            }
        }
        assertEquals(0, harness.starts().size());
    }

    @Test
    public void argumentsOfBothDoorsHaveDefaults() throws Exception {
        harness.onStart = body -> TaskStepHarness.running();
        harness.onStatus = body -> TaskStepHarness.state("failed", "\"exit_code\":2");
        for (String door : DOORS) {
            WorkflowRun run = run(Result.FAILURE, door + "(task: 'review')");
            j.assertLogContains("is failed (exit code 2)", run);
        }
    }

    @Test
    public void argumentsOfBothDoorsHaveLimits() throws Exception {
        for (String door : DOORS) {
            refused(door + "()", "the argument `task` is required");
            refused(door + "(task: 'security/scan')", "the argument `task` holds a `/`");
            refused(door + "(task: 'review', wait: false)", "the argument `wait: false` is not available yet");
            refused(door + "(task: 'review', inputs: 'x')", "`inputs` is not a map");
            refused(door + "(task: 'review', inputs: [a: null])", "the input `a` is null");
            refused(door + "(task: 'review', inputs: [a: [1]])", "the input `a` is of the type ArrayList");
            refused("def m = [:]; for (int i = 0; i < 17; i++) { m['k' + i] = 'v' }; " + door
                    + "(task: 'review', inputs: m)", "more than 16 keys");
            refused(door + "(task: 'a\\u0000b')", "the argument `task` holds a NUL character");
            refused(door + "(task: '\\u00e9' * 127)", "the argument `task` has more than 253 bytes");
            refused(door + "(task: 'review', inputs: [a: 'x\\u0000y'])", "the input `a` holds a NUL character");
            refused(door + "(task: 'review', inputs: ['x\\u0000y': 'a'])", "a name in the argument `inputs` holds a NUL");
            refused(door + "(task: 'review', inputs: [a: 'x\\ud83d'])", "the input `a` holds text that is not valid Unicode");
            // One character of two bytes and one name of one byte.
            refused(door + "(task: 'review', inputs: [a: '\\u00e9' * 2048])", "more than 4096 bytes");
        }
        for (String door : DOORS) {
            run(Result.SUCCESS, "def m = [:]; for (int i = 10; i < 26; i++) { m['k' + i] = 'v' * 253 }; " + door
                    + "(task: \"rev${'iew'}\", inputs: m)");
        }
        assertEquals(2, harness.starts().size());
        assertEquals(16, harness.starts().get(0).getJSONObject("inputs").size());
        assertEquals("review", harness.starts().get(0).getString("task"));
    }

    @Test
    public void aBuildWithNoRunIdStartsNothing() throws Exception {
        WorkflowJob job = TaskStepHarness.job(j, "plain", "varroa.agentTask(task: 'review')");
        WorkflowRun run = j.buildAndAssertStatus(Result.FAILURE, job);
        j.assertLogContains("this build has no run id", run);
        assertEquals(0, harness.starts().size());
    }

    @Test
    public void aBuildWithALowDurabilityStartsNothing() throws Exception {
        for (FlowDurabilityHint level : List.of(FlowDurabilityHint.PERFORMANCE_OPTIMIZED,
                FlowDurabilityHint.SURVIVABLE_NONATOMIC)) {
            WorkflowJob job = TaskStepHarness.job(j, level.name(), "varroa.agentTask(task: 'review')");
            job.addProperty(new DurabilityHintJobProperty(level));
            WorkflowRun run = TaskStepHarness.build(job, TaskStepHarness.RUN_ID);
            j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
            j.assertLogContains("the durability level of this build is " + level.name(), run);
        }
        assertEquals(0, harness.starts().size());
    }

    private static String declarative(String step) {
        return "pipeline {\n  agent none\n  stages { stage('one') { steps {\n    " + step + "\n  } } }\n}\n";
    }

    @Test
    public void declarativeDirectCall() throws Exception {
        run(Result.SUCCESS, declarative("varroaAgentTask(task: 'x', inputs: [a: 'b'], wait: true, propagate: false)"));
        assertEquals("x", harness.starts().get(0).getString("task"));

        WorkflowRun unknown = run(Result.FAILURE, declarative("varroaAgentTask(task: 'x', repository: 'y')"));
        j.assertLogContains("Invalid parameter \"repository\"", unknown);
        assertEquals("the unknown argument does not compile", 1, harness.starts().size());
    }

    @Test
    public void declarativeWrapper() throws Exception {
        WorkflowRun run = run(Result.SUCCESS,
                declarative("script { echo 'state ' + varroa.agentTask(task: 'x').state }"));
        j.assertLogContains("state completed", run);
    }
}
