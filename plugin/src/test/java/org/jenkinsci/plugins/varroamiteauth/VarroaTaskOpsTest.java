package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

import java.io.IOException;
import java.util.List;
import java.util.Set;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.Kind;
import org.jenkinsci.plugins.varroamiteauth.VarroaTaskOps.TaskReply;
import org.jenkinsci.plugins.workflow.actions.LabelAction;
import org.jenkinsci.plugins.workflow.graph.BlockStartNode;
import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.graphanalysis.DepthFirstScanner;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

import net.sf.json.JSONObject;

/** The requests of the three task routes and the class of each answer. */
public class VarroaTaskOpsTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() throws Exception {
        harness.start(tmp.getRoot().toPath());
        harness.onStatus = body -> TaskStepHarness.completed(null);
    }

    @After
    public void tearDown() {
        harness.stop();
    }

    private static final Set<String> KEY = Set.of("kind", "caller_job_path", "caller_run_id", "step_id", "attempt");

    /** Each request has only the fields of its kind. A step outside each stage has no stage. */
    @Test
    public void requestFields() throws Exception {
        String odd = "null\\u0001[1] function(){} \\u00e9\\n";
        WorkflowRun run = TaskStepHarness.build(j, "alpha",
                "node { varroa.agentTask(task: 'review', inputs: [pr: '7', odd: \"" + odd + "\", n: 5, b: true]) }");
        j.assertBuildStatusSuccess(j.waitForCompletion(run));

        JSONObject start = harness.starts().get(0);
        assertEquals(Set.of("kind", "caller_job_path", "caller_run_id", "step_id", "attempt", "state_epoch",
                "state_generation", "task", "inputs", "wait", "stage_id"), start.keySet());
        assertEquals("task_start", start.getString("kind"));
        assertEquals("alpha", start.getString("caller_job_path"));
        assertEquals(TaskStepHarness.RUN_ID, start.getString("caller_run_id"));
        assertEquals(1, start.getInt("attempt"));
        assertEquals(RunStatePusher.PUSHER_EPOCH, start.getLong("state_epoch"));
        assertTrue(start.getLong("state_generation") >= 1);
        assertEquals("review", start.getString("task"));
        assertTrue(start.getBoolean("wait"));
        assertEquals("", start.getString("stage_id"));
        String sent = harness.stub.bodiesFor(MiteLoopbackClient.TASK_START_PATH).get(0);
        assertTrue(sent, sent.contains(
                "\"inputs\":{\"pr\":\"7\",\"odd\":\"null\\u0001[1] function(){} \\u00e9\\n\",\"n\":\"5\",\"b\":\"true\"}"));

        JSONObject status = harness.statuses().get(0);
        assertEquals(KEY, status.keySet());
        assertEquals("task_status", status.getString("kind"));
        assertEquals(start.getString("step_id"), status.getString("step_id"));

        VarroaTaskOps.cancel(new VarroaTaskOps.TaskKey("alpha", TaskStepHarness.RUN_ID, start.getString("step_id"), 1), null);
        assertEquals(KEY, harness.cancels().get(0).keySet());
        assertEquals("task_cancel", harness.cancels().get(0).getString("kind"));
    }

    /** A step in a declarative parallel stage names the inner stage, not its branch. */
    @Test
    public void aDeclarativeParallelStageNamesTheInnerStage() throws Exception {
        WorkflowRun run = TaskStepHarness.build(j, "alpha", "pipeline {\n  agent none\n  stages {\n    stage('checks') {\n"
                + "      parallel {\n        stage('lint') { steps { varroaAgentTask(task: 'review') } }\n"
                + "        stage('unit') { steps { echo 'unit' } }\n      }\n    }\n  }\n}\n");
        j.assertBuildStatusSuccess(j.waitForCompletion(run));

        FlowNode step = new DepthFirstScanner().allNodes(run.getExecution()).stream()
                .filter(n -> "varroaAgentTask".equals(n.getDisplayFunctionName())).findFirst().orElseThrow();
        BlockStartNode inner = step.getEnclosingBlocks().stream()
                .filter(n -> n.getAction(LabelAction.class) != null).findFirst().orElseThrow();
        assertEquals("lint", inner.getAction(LabelAction.class).getDisplayName());
        assertEquals(inner.getId(), harness.starts().get(0).getString("stage_id"));
    }

    @Test
    public void eachAnswerHasOneClass() throws IOException {
        assertKind(Kind.ANSWER, TaskStepHarness.pending());
        assertKind(Kind.ANSWER, TaskStepHarness.running());
        assertKind(Kind.RETRY, TaskStepHarness.reason("NOT_READY"));
        assertKind(Kind.RETRY, TaskStepHarness.reason("THROTTLED"));
        assertKind(Kind.RETRY, TaskStepHarness.code("UNAVAILABLE"));
        assertKind(Kind.RETRY, new Reply(503, "{\"code\":\"UNAVAILABLE\"}"));
        assertKind(Kind.RETRY, new Reply(429, "{\"code\":\"UNAVAILABLE\"}"));
        assertKind(Kind.RETRY, new Reply(504, "{\"code\":\"UNAVAILABLE\"}"));
        assertKind(Kind.RETRY, new Reply(200, "{}"));
        assertKind(Kind.PERMANENT, TaskStepHarness.reason("FORK"));
        assertKind(Kind.PERMANENT, TaskStepHarness.code("INTERNAL"));
        assertKind(Kind.FEATURE_OFF, TaskStepHarness.reason("FEATURE_OFF"));
        assertKind(Kind.FEATURE_OFF, new Reply(404, "404 page not found\n"));
        assertKind(Kind.NO_ANSWER, null);
        assertFalse("a fault is no refusal", answer(TaskStepHarness.code("INTERNAL")).isRefusal());
        assertTrue(answer(TaskStepHarness.reason("CAPPED")).isRefusal());
        for (int status : new int[] {400, 413}) {
            Reply refused = new Reply(status, "{\"code\":\"UNAVAILABLE\"}");
            assertKind(Kind.PERMANENT, refused);
            assertFalse("the recorder did not see the request", answer(refused).isRefusal());
            assertTrue(answer(refused).describe().startsWith("HTTP " + status + ": "));
        }
    }

    /** A 401 makes one more request for each call, and it is no refusal: the next token can be right. */
    @Test
    public void aRefusedTokenIsReadAgainOneTimeForEachCall() throws IOException {
        for (int call = 1; call <= 2; call++) {
            assertKind(Kind.RETRY, new Reply(401, "{\"code\":\"UNAVAILABLE\"}"));
            assertEquals(2 * call, harness.statuses().size());
        }
    }

    private void assertKind(Kind want, Reply reply) {
        assertEquals(reply == null ? "no answer" : reply.body, want, answer(reply).kind);
    }

    private TaskReply answer(Reply reply) {
        harness.onStatus = body -> reply;
        return VarroaTaskOps.status(new VarroaTaskOps.TaskKey("alpha", TaskStepHarness.RUN_ID, "s", 1));
    }

    /** Each permanent answer has a text that names the reason. */
    @Test
    public void eachRefusalNamesItsReason() throws Exception {
        WorkflowRun run = TaskStepHarness.idleBuild(j, "alpha");
        for (String reason : List.of("NOT_CORE", "NOT_OWNER", "NOT_FOUND", "FORK", "CONFLICT", "INVALID_REQUEST",
                "RUN_ENDED", "FENCED", "CAPPED")) {
            assertNotNull(reason);
            assertTrue(VarroaTaskOps.refusalText(run, answer(TaskStepHarness.reason(reason)))
                    .startsWith(reason + ": the text of the recorder"));
        }
        assertEquals(VarroaTaskOps.FEATURE_OFF_TEXT,
                VarroaTaskOps.refusalText(run, answer(new Reply(404, ""))));
    }
}
