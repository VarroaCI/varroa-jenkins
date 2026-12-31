package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;

import com.google.common.util.concurrent.Futures;

import hudson.model.Result;

import java.util.List;
import java.util.Map;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Direct;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/** A start of {@code <tenant>/<task>}, a task that another tenant exports. */
public class VarroaAgentTaskQualifiedTest {

    private static final String OTHER_RUN_ID = "018f2a00-0000-7000-8000-00000000ffff";
    /** The text of the step for each task of another tenant that the build cannot start. */
    private static final String NOT_AVAILABLE = "varroaAgentTask: TASK_NOT_AVAILABLE: the task is not available to this"
            + " build. Check the name of the task. The owner of the task must add the tenant of this build to the export"
            + " of the task in spec.pipelines.exports. The task must be enabled and must have a trigger of the type"
            + " pipeline.";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() throws Exception {
        harness.start(tmp.getRoot().toPath());
    }

    @After
    public void tearDown() {
        harness.stop();
    }

    /** The answer for a task run of the tenant {@code security}. */
    private static Reply scan(String state, String fields) {
        return TaskStepHarness.row("accepted", "\"state\":\"" + state + "\",\"task_run\":\"" + TaskStepHarness.TASK_RUN
                + "\",\"task\":\"scan\",\"tenant\":\"security\"" + fields);
    }

    private Direct step(WorkflowRun run, String task, boolean wait) throws Exception {
        return TaskStepHarness.direct(run, () -> Futures.immediateFuture(null), context ->
                VarroaAgentTaskExecution.start(context, task, Map.of(), wait, true)).started();
    }

    /** The request has the name as the script wrote it, and the handle names the tenant of the task. */
    @Test
    public void qualifiedName() throws Exception {
        harness.onStart = body -> scan("running", "");
        harness.onStatus = body -> scan("completed", ",\"exit_code\":0,\"result\":{\"verdict\":\"pass\"}");
        WorkflowRun run = TaskStepHarness.build(j, "payments", "def h = varroa.agentTask(task: 'security/scan')\n"
                + "echo \"got ${h.tenant} ${h.task} ${h.state} ${h.result.verdict}\"");
        j.assertBuildStatusSuccess(j.waitForCompletion(run));

        j.assertLogContains("got security scan completed pass", run);
        j.assertLogContains("of the task security/scan is running", run);
        assertEquals("security/scan", harness.starts().get(0).getString("task"));
        assertEquals("the caller is the build", "payments", harness.starts().get(0).getString("caller_job_path"));
    }

    /**
     * The recorder has one answer for a task with no export and for a task that does not exist. The text of the step
     * names the export and does not tell the two apart. The text for a task of the own tenant names no export.
     */
    @Test
    public void aTaskWithNoExportGivesNoHint() throws Exception {
        harness.onStart = body -> TaskStepHarness.reason("TASK_NOT_AVAILABLE");
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        List<String> tasks = List.of("security/scan", "security/absent", "review");
        String[] texts = new String[tasks.size()];
        for (int i = 0; i < texts.length; i++) {
            Direct step = step(run, tasks.get(i), true);
            texts[i] = step.failure().getMessage();
            assertFalse("a refusal removes the entry", step.hasEntry());
        }
        assertEquals(NOT_AVAILABLE, texts[0]);
        assertEquals("the same text", texts[0], texts[1]);
        assertFalse(texts[2], texts[2].contains("export"));
        assertThat(texts[2], containsString("the jobs that its trigger"));
        assertEquals("a refusal gives no new attempt", 3, harness.starts().size());
    }

    /** The export ended between the reservation and the start: the runner refuses it, and the text is the same. */
    @Test
    public void aRefusedAdmissionHasTheSameText() throws Exception {
        harness.onStart = body -> TaskStepHarness.pending();
        harness.onStatus = body -> TaskStepHarness.row("refused", "\"admission_reason\":\"TASK_NOT_AVAILABLE\"");
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (boolean wait : new boolean[] {true, false}) {
            Direct step = step(run, "security/scan", wait);
            assertEquals(NOT_AVAILABLE, step.failure().getMessage());
            assertFalse(step.hasEntry());
        }
    }

    /** A recorder of an earlier version refuses the name and writes no row. The text names the form and the recorder. */
    @Test
    public void oldRecorder() throws Exception {
        harness.onStart = body -> new Reply(200, "{\"kind\":\"task_start\",\"reason_code\":\"INVALID_REQUEST\","
                + "\"message\":\"task must name a task of the own tenant, with no /\"}");
        WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'security/scan')");
        j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
        j.assertLogContains("INVALID_REQUEST: task must name a task of the own tenant, with no /.", run);
        j.assertLogContains("A recorder of an earlier version refuses `<tenant>/<task>`."
                + " An administrator then upgrades the recorder to the version of this cell.", run);
        assertEquals("a refusal removes the entry", 0, VarroaTaskWaitAction.entries(run).size());
        assertEquals("a refusal is final", 1, harness.starts().size());
        assertEquals("no row exists, so no cancel is owed", 0, harness.cancels().size());

        Direct noWait = step(TaskStepHarness.idleBuild(j, "beta"), "security/scan", false);
        assertThat(noWait.failure().getMessage(), containsString("refuses `<tenant>/<task>`"));
    }

    /** Each other refusal of the arguments has another cause, so its text names no earlier recorder. */
    @Test
    public void anotherInvalidRequestNamesNoOldRecorder() throws Exception {
        harness.onStart = body -> TaskStepHarness.reason("INVALID_REQUEST");
        Direct step = step(TaskStepHarness.idleBuild(j, "alpha"), "security/scan", true);
        assertEquals("varroaAgentTask: INVALID_REQUEST: the text of the recorder. Correct the arguments of the step.",
                step.failure().getMessage());
    }

    /** Trusted code can give a live handle to another build. The sandbox refuses this field. */
    public static volatile Object shared;

    /** The name of the task changes nothing for a join: only the build that started the task run can join it. */
    @Test
    public void joinInAnotherBuildFails() throws Exception {
        String holder = getClass().getName() + ".shared";
        harness.onStart = body -> scan("running", "");
        WorkflowJob first = j.jenkins.createProject(WorkflowJob.class, "alpha");
        first.setDefinition(new CpsFlowDefinition(
                holder + " = varroa.agentTask(task: 'security/scan', wait: false)\nsleep 3600", false));
        WorkflowRun alpha = TaskStepHarness.build(first, TaskStepHarness.RUN_ID);
        j.waitForMessage("Sleeping for", alpha);

        WorkflowJob second = j.jenkins.createProject(WorkflowJob.class, "beta");
        second.setDefinition(new CpsFlowDefinition(holder + ".join()", false));
        WorkflowRun beta = TaskStepHarness.build(second, OTHER_RUN_ID);
        j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(beta));
        j.assertLogContains("this build did not get this handle from", beta);
        assertEquals("no request left the cell", 0, harness.joins().size());
    }
}
