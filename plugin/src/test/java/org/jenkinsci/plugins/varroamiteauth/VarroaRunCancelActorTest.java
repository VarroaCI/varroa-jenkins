package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import hudson.Launcher;
import hudson.model.AbstractBuild;
import hudson.model.BuildListener;
import hudson.model.FreeStyleBuild;
import hudson.model.FreeStyleProject;
import hudson.model.Item;
import hudson.model.Result;
import hudson.model.Run;
import hudson.security.ACL;
import hudson.security.ACLContext;

import java.io.BufferedReader;
import java.io.StringReader;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import jenkins.model.CauseOfInterruption;
import jenkins.model.InterruptedBuildAction;
import jenkins.model.Jenkins;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.MockAuthorizationStrategy;
import org.jvnet.hudson.test.TestBuilder;
import org.kohsuke.stapler.StaplerRequest2;
import org.kohsuke.stapler.StaplerResponse2;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.authority.SimpleGrantedAuthority;

/**
 * The cancel route stops a running build with a cause that names the Varroa
 * actor, and the {@code COMPLETED} event names that actor in {@code
 * cancelled_by}. A cancel that names no actor, and a stop that Varroa did not
 * send, name no one.
 */
public class VarroaRunCancelActorTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    private static final String MITE_AUTHORITY = "ROLE:varroa:system-mite";

    @Before
    public void setUp() {
        VarroaRunRecorder.resetStateForTesting();
        BuildEventSink.get().resetForTesting();
        VarroaRunRecorder.setGateOverrideForTesting("1");
    }

    @After
    public void tearDown() {
        VarroaRunRecorder.setGateOverrideForTesting(null);
        VarroaRunRecorder.resetStateForTesting();
        BuildEventSink.get().resetForTesting();
    }

    private static StaplerRequest2 requestWithBody(String json) throws Exception {
        StaplerRequest2 req = mock(StaplerRequest2.class);
        when(req.getMethod()).thenReturn("POST");
        when(req.getReader()).thenReturn(new BufferedReader(new StringReader(json)));
        return req;
    }

    private static ACLContext asMite() {
        return ACL.as2(new UsernamePasswordAuthenticationToken(
                "mite", "", List.of(new SimpleGrantedAuthority(MITE_AUTHORITY))));
    }

    private static String cancelBody(String runId, Run<?, ?> run, String actor) {
        String body = "{\"runId\":\"" + runId + "\",\"jobPath\":\"" + run.getParent().getFullName()
                + "\",\"buildNumber\":" + run.getNumber();
        return actor == null ? body + "}" : body + ",\"actor\":\"" + actor + "\"}";
    }

    /** Returns the COMPLETED events that the sink holds. */
    private static List<BuildEvent> completedEvents() {
        List<BuildEvent> completed = new ArrayList<>();
        for (BuildEvent e : BuildEventSink.get().drain(100).events) {
            if (BuildEvent.PHASE_COMPLETED.equals(e.getPhase())) {
                completed.add(e);
            }
        }
        return completed;
    }

    @Test
    public void cancelOfARunningPipelineNamesTheActor() throws Exception {
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, "cancel-actor");
        job.setDefinition(new CpsFlowDefinition("sleep time: 5, unit: 'MINUTES'\n", true));
        String runId = Uuid7.next();
        WorkflowRun run = job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        j.waitForMessage("Sleeping for", run);

        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = mock(StaplerResponse2.class);
            new VarroaRunTriggerAction().doCancel(requestWithBody(cancelBody(runId, run, "alice@example.com")), rsp);
            verify(rsp).setStatus(202);
        }

        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        j.assertLogContains("Aborted by alice@example.com through Varroa", run);
        j.assertLogNotContains("Aborted by mite", run);
        assertEquals("alice@example.com", VarroaUserInterruption.cancellerOf(run));
        List<BuildEvent> completed = completedEvents();
        assertEquals("one COMPLETED event", 1, completed.size());
        assertEquals("alice@example.com", completed.get(0).getCancelledBy());
    }

    @Test
    public void cancelWithNoActorNamesNoOne() throws Exception {
        j.jenkins.setNumExecutors(1);
        FreeStyleProject p = j.createFreeStyleProject("cancel-no-actor");
        CountDownLatch started = new CountDownLatch(1);
        p.getBuildersList().add(new TestBuilder() {
            @Override
            public boolean perform(AbstractBuild<?, ?> build, Launcher launcher, BuildListener listener)
                    throws InterruptedException {
                started.countDown();
                Thread.sleep(TimeUnit.MINUTES.toMillis(5));
                return true;
            }
        });
        String runId = Uuid7.next();
        FreeStyleBuild build = p.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        assertTrue("build must start within 10s", started.await(10, TimeUnit.SECONDS));

        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = mock(StaplerResponse2.class);
            new VarroaRunTriggerAction().doCancel(requestWithBody(cancelBody(runId, build, null)), rsp);
            verify(rsp).setStatus(202);
        }

        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(build));
        j.assertLogContains("Aborted through Varroa", build);
        assertEquals("", VarroaUserInterruption.cancellerOf(build));
        List<BuildEvent> completed = completedEvents();
        assertEquals("one COMPLETED event", 1, completed.size());
        assertEquals("", completed.get(0).getCancelledBy());
    }

    @Test
    public void cancelWithoutJobCancelIsRefused() throws Exception {
        j.jenkins.setSecurityRealm(j.createDummySecurityRealm());
        j.jenkins.setAuthorizationStrategy(new MockAuthorizationStrategy()
                .grant(Jenkins.READ, Item.READ, Item.BUILD).everywhere().to("mite"));
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, "cancel-refused");
        job.setDefinition(new CpsFlowDefinition("sleep time: 5, unit: 'MINUTES'\n", true));
        String runId = Uuid7.next();
        WorkflowRun run = job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        j.waitForMessage("Sleeping for", run);

        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = RefusalAssert.capturing();
            new VarroaRunTriggerAction().doCancel(requestWithBody(cancelBody(runId, run, "alice@example.com")), rsp);
            RefusalAssert.assertRefusedContaining(rsp, 403, "Job/Cancel");
        }
        assertTrue("a refused cancel must not stop the build", run.isBuilding());

        run.doStop();
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
    }

    /** A cancel body with a zero build number: the caller read the run as queued. */
    private static String queuedCancelBody(String runId, String jobPath, String actor) {
        return "{\"runId\":\"" + runId + "\",\"jobPath\":\"" + jobPath
                + "\",\"buildNumber\":0,\"actor\":\"" + actor + "\"}";
    }

    @Test
    public void cancelOfAQueuedRunStopsTheBuildThatStartedAfterTheRead() throws Exception {
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, "cancel-started-after-read");
        job.setDefinition(new CpsFlowDefinition("sleep time: 5, unit: 'MINUTES'\n", true));
        String runId = Uuid7.next();
        WorkflowRun run = job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        j.waitForMessage("Sleeping for", run);

        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = mock(StaplerResponse2.class);
            new VarroaRunTriggerAction().doCancel(
                    requestWithBody(queuedCancelBody(runId, job.getFullName(), "alice@example.com")), rsp);
            verify(rsp).setStatus(202);
        }

        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
        j.assertLogContains("Aborted by alice@example.com through Varroa", run);
        assertEquals("alice@example.com", VarroaUserInterruption.cancellerOf(run));
    }

    @Test
    public void cancelOfAQueuedRunLeavesTheBuildOfAnotherRunAlone() throws Exception {
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, "cancel-other-run");
        job.setDefinition(new CpsFlowDefinition("sleep time: 5, unit: 'MINUTES'\n", true));
        String runId = Uuid7.next();
        WorkflowRun run = job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        j.waitForMessage("Sleeping for", run);

        String otherRunId = Uuid7.next();
        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = RefusalAssert.capturing();
            new VarroaRunTriggerAction().doCancel(
                    requestWithBody(queuedCancelBody(otherRunId, job.getFullName(), "alice@example.com")), rsp);
            RefusalAssert.assertRefusedContaining(rsp, 404, otherRunId);
        }
        assertTrue("a cancel of another run must not stop the build", run.isBuilding());

        run.doStop();
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
    }

    @Test
    public void cancelOfAQueuedRunWithoutJobCancelLeavesTheStartedBuild() throws Exception {
        j.jenkins.setSecurityRealm(j.createDummySecurityRealm());
        j.jenkins.setAuthorizationStrategy(new MockAuthorizationStrategy()
                .grant(Jenkins.READ, Item.READ, Item.BUILD).everywhere().to("mite"));
        WorkflowJob job = j.jenkins.createProject(WorkflowJob.class, "cancel-started-refused");
        job.setDefinition(new CpsFlowDefinition("sleep time: 5, unit: 'MINUTES'\n", true));
        String runId = Uuid7.next();
        WorkflowRun run = job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
        j.waitForMessage("Sleeping for", run);

        try (ACLContext ctx = asMite()) {
            StaplerResponse2 rsp = RefusalAssert.capturing();
            new VarroaRunTriggerAction().doCancel(
                    requestWithBody(queuedCancelBody(runId, job.getFullName(), "alice@example.com")), rsp);
            RefusalAssert.assertRefusedContaining(rsp, 403, "Job/Cancel");
        }
        assertTrue("a refused cancel must not stop the build", run.isBuilding());

        run.doStop();
        j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
    }

    @Test
    public void cancellerOfNamesOnlyAVarroaCauseOfAnAbortedRun() {
        InterruptedBuildAction varroa = new InterruptedBuildAction(
                List.<CauseOfInterruption>of(new VarroaUserInterruption("alice@example.com")));
        InterruptedBuildAction jenkinsUser = new InterruptedBuildAction(
                List.<CauseOfInterruption>of(new CauseOfInterruption.UserInterruption("varroa-mite")));

        assertEquals("alice@example.com",
                VarroaUserInterruption.cancellerOf(runWith(Result.ABORTED, jenkinsUser, varroa)));
        assertEquals("a Jenkins user stop names no Varroa actor",
                "", VarroaUserInterruption.cancellerOf(runWith(Result.ABORTED, jenkinsUser)));
        assertEquals("a run that did not end ABORTED names no canceller",
                "", VarroaUserInterruption.cancellerOf(runWith(Result.SUCCESS, varroa)));
        assertEquals("", VarroaUserInterruption.cancellerOf(null));
    }

    @Test
    public void shortDescriptionNamesTheActor() {
        assertEquals("Aborted by alice@example.com through Varroa",
                new VarroaUserInterruption("alice@example.com").getShortDescription());
        assertEquals("Aborted through Varroa", new VarroaUserInterruption("").getShortDescription());
        assertEquals(new VarroaUserInterruption("a"), new VarroaUserInterruption("a"));
    }

    @SuppressWarnings({"unchecked", "rawtypes"})
    private static Run<?, ?> runWith(Result result, InterruptedBuildAction... actions) {
        Run run = mock(Run.class);
        when(run.getResult()).thenReturn(result);
        when(run.getActions(InterruptedBuildAction.class)).thenReturn(List.of(actions));
        return run;
    }
}
