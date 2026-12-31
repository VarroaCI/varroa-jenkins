package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import hudson.model.Result;

import java.io.InputStream;
import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

import net.sf.json.JSONObject;

/** The handle that {@code varroa.agentTask} returns. */
public class VarroaTaskHandleTest {

    private static final String DEEP = "{\"verdict\":\"changes\",\"score\":4,\"ratio\":0.25,\"big\":12345678901234567890,"
            + "\"ok\":true,\"none\":null,\"findings\":[{\"file\":\"a.go\",\"lines\":[1,2,[3]]}],"
            + "\"code\":\"${System.exit(1)} @Grab('x') new File('/')\"}";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private static final String OTHER_RUN_ID = "018f2a00-0000-7000-8000-00000000ffff";

    private final TaskStepHarness harness = new TaskStepHarness();

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), session);
    }

    private static final String SHOW = "def show(h) { echo(\"runId=${h.runId} task=${h.task} tenant=${h.tenant}"
            + " state=${h.state} exitCode=${h.exitCode} skipReason=${h.skipReason} errorCode=${h.errorCode}"
            + " omitted=${h.resultOmitted} pr=${h.pullRequestUrl} url=${h.url} started=${h.startedAt}"
            + " ended=${h.endedAt} file=${h.result.findings[0].file} line=${h.result.findings[0].lines[2][0]}"
            + " code=${h.result.code}\") }\n";

    /** A handle survives a restart, a script reads the result, and a result that looks like code stays data. */
    @Test
    public void handleValuesSurviveARestart() throws Throwable {
        String want = "runId=" + TaskStepHarness.TASK_RUN + " task=review tenant=alpha state=completed exitCode=0"
                + " skipReason=null errorCode=null omitted=null pr=null url=http://varroa.test/r"
                + " started=2026-01-01T00:00:00Z ended=2026-01-01T00:01:00Z file=a.go line=3"
                + " code=${System.exit(1)} @Grab('x') new File('/')";
        then(j -> {
            harness.onStatus = body -> TaskStepHarness.completed(DEEP);
            WorkflowRun run = TaskStepHarness.build(j, "handle", SHOW
                    + "def h = varroa.agentTask(task: 'review')\nshow(h)\nsleep 5\nshow(h)\n"
                    + "def again = h.refresh()\necho \"again=${again.state} ${again.result}\"");
            j.waitForMessage("Sleeping for", run);
            j.assertLogContains(want, run);
            j.assertLogNotContains("verdict", run);
        });
        String stepId = harness.starts().get(0).getString("step_id");
        int polls = harness.statuses().size();
        then(j -> {
            harness.onStatus = body -> TaskStepHarness.completed("[]");
            WorkflowRun run = TaskStepHarness.loaded(j, "handle");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("again=completed []", run);
            assertEquals("both lines are equal", 2, run.getLog(1000).stream().filter(want::equals).count());
        });
        assertEquals("the refresh reads the same key", stepId, harness.statuses().get(polls).getString("step_id"));
        assertEquals(1, harness.starts().size());
    }

    /** A forged handle reads nothing: the request names the running build as the caller. */
    @Test
    public void handleValuesGiveNoRight() throws Throwable {
        then(j -> {
            harness.onStatus = body -> TaskStepHarness.reason("NOT_FOUND");
            WorkflowRun run = TaskStepHarness.build(j, "forged", "def h = new varroa.VarroaTaskHandle([runId: 'other',"
                    + " stepId: 'stolen', attempt: 1, caller_job_path: 'beta/x', caller_run_id: 'other'], this)\nh.refresh()");
            j.assertBuildStatus(Result.FAILURE, j.waitForCompletion(run));
            j.assertLogContains("NOT_FOUND", run);
            assertEquals("forged", harness.statuses().get(0).getString("caller_job_path"));
            assertEquals(TaskStepHarness.RUN_ID, harness.statuses().get(0).getString("caller_run_id"));
        });
    }

    /** A join returns a new handle, takes no argument, and names the running build as the caller. */
    @Test
    public void joinReturnsANewHandle() throws Throwable {
        then(j -> {
            harness.onStatus = body -> TaskStepHarness.completed("{\"ok\":true}");
            WorkflowRun run = TaskStepHarness.build(j, "joined", TaskStepHarness.HANDLE
                    + "try { h.join(propagate: false) } catch (e) { echo 'no argument' }\n"
                    + "def r = h.join()\necho \"first=${h.state}. second=${r.state} ${r.result.ok} ${r.task}\"\n"
                    + "echo \"third=${r.join().state}\"");
            j.assertBuildStatusSuccess(j.waitForCompletion(run));
            j.assertLogContains("no argument", run);
            j.assertLogContains("first=. second=completed true review", run);
            j.assertLogContains("third=completed", run);
            assertEquals("each join has its own id", 2,
                    harness.joins().stream().map(s -> s.getString("join_id")).distinct().count());
            for (JSONObject join : harness.joins()) {
                assertEquals("the new handle keeps the key", TaskStepHarness.STARTED_STEP, join.getString("step_id"));
                assertEquals("joined", join.getString("caller_job_path"));
                assertEquals(TaskStepHarness.RUN_ID, join.getString("caller_run_id"));
            }
        });
    }

    /** A live handle for another build. The sandbox refuses this field, and trusted code of a pool library does not. */
    public static volatile Object shared;

    /**
     * The script of a handle decides the build that runs the join. So a handle of another build fails before a request
     * leaves the cell.
     */
    @Test
    public void joinOfAHandleInAnotherBuildFails() throws Throwable {
        String holder = getClass().getName() + ".shared";
        harness.onStatus = body -> TaskStepHarness.reason("NOT_FOUND");
        then(j -> {
            WorkflowJob first = j.jenkins.createProject(WorkflowJob.class, "alpha");
            first.setDefinition(new CpsFlowDefinition(holder + " = varroa.agentTask(task: 'review', wait: false)\n"
                    + "sleep 3600", false));
            WorkflowRun alpha = TaskStepHarness.build(first, TaskStepHarness.RUN_ID);
            j.waitForMessage("Sleeping for", alpha);

            WorkflowJob second = j.jenkins.createProject(WorkflowJob.class, "beta");
            second.setDefinition(new CpsFlowDefinition("def h = " + holder + "\n"
                    + "try { h.join() } catch (e) { echo 'join: ' + e.message }\n"
                    + "try { h.refresh() } catch (e) { echo 'refresh: ' + e.message }", false));
            WorkflowRun beta = TaskStepHarness.build(second, OTHER_RUN_ID);
            j.assertBuildStatusSuccess(j.waitForCompletion(beta));
            j.assertLogContains("join: varroaAgentTask: this build did not get this handle from", beta);
            j.assertLogContains("refresh: ", beta);
            assertEquals("no join left the cell", 0, harness.joins().size());
            assertEquals("a refresh names the build that calls it", List.of("beta " + OTHER_RUN_ID),
                    harness.statuses().stream().map(s -> s.getString("caller_job_path") + " "
                            + s.getString("caller_run_id")).toList());
            assertTrue(alpha.isBuilding());
            assertEquals(0, VarroaTaskWaitAction.entries(alpha).size());
            assertEquals(0, VarroaTaskWaitAction.entries(beta).size());
        });
    }

    /** Each Java object has a final method {@code wait()}, so a join with that name would never run. */
    @Test
    public void theHandleHasNoMethodWait() throws Exception {
        try (InputStream source = VarroaTaskOps.class.getResourceAsStream("/varroa/VarroaTaskHandle.groovy")) {
            String text = new String(source.readAllBytes(), StandardCharsets.UTF_8);
            assertTrue(text.contains("def join()"));
            assertFalse(text.contains("def wait("));
        }
    }

    @Test
    public void handleValuesHavePlainTypes() throws Exception {
        Map<?, ?> map = (Map<?, ?>) resultOf(DEEP);
        assertEquals(LinkedHashMap.class, map.getClass());
        assertEquals(4L, map.get("score"));
        assertEquals(new BigDecimal("0.25"), map.get("ratio"));
        assertEquals(new BigDecimal("12345678901234567890"), map.get("big"));
        assertEquals(Boolean.TRUE, map.get("ok"));
        assertNull(map.get("none"));
        List<?> findings = (List<?>) map.get("findings");
        assertEquals(ArrayList.class, findings.getClass());
        assertEquals(LinkedHashMap.class, findings.get(0).getClass());
        assertEquals(String.class, map.get("code").getClass());
        assertEquals("text", resultOf("\"text\""));
        assertEquals("null", resultOf("\"null\""));
    }

    /** The result of a handle that got the JSON text {@code result} from the recorder. */
    private Object resultOf(String result) throws Exception {
        harness.start(tmp.getRoot().toPath());
        try {
            harness.onStatus = body -> TaskStepHarness.completed(result);
            VarroaTaskOps.TaskKey key = new VarroaTaskOps.TaskKey("alpha", TaskStepHarness.RUN_ID, "s", 1);
            return VarroaTaskOps.handleMap(key, VarroaTaskOps.status(key)).get("result");
        } finally {
            harness.stop();
        }
    }
}
