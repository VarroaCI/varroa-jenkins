package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import com.cloudbees.hudson.plugins.folder.Folder;
import hudson.Launcher;
import hudson.model.AbstractBuild;
import hudson.model.BuildListener;
import hudson.model.FreeStyleProject;
import hudson.model.Queue;
import hudson.model.TaskListener;
import hudson.model.queue.AbstractQueueTask;
import hudson.security.ACL;
import hudson.security.ACLContext;

import java.io.PrintWriter;
import java.io.StringWriter;
import java.util.List;
import java.util.Set;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import net.sf.json.JSONObject;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.TestBuilder;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;
import org.kohsuke.stapler.StaplerRequest2;
import org.kohsuke.stapler.StaplerResponse2;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.authority.SimpleGrantedAuthority;

/**
 * Tests for {@link RunningBuilds} and the {@code running-builds} route. Every job is in a folder,
 * because a list of the top-level jobs does not name such a job.
 */
public class RunningBuildsTest {

    private static final String MITE_AUTHORITY = "ROLE:varroa:system-mite";

    /** Holds the freestyle build, the held step, and the task that is no build. */
    private static volatile CountDownLatch hold;

    @Rule
    public JenkinsRule j = new JenkinsRule();

    private Folder folder;

    @Before
    public void setUp() throws Exception {
        hold = new CountDownLatch(1);
        folder = j.jenkins.createProject(Folder.class, "acme");
    }

    @After
    public void tearDown() throws Exception {
        hold.countDown();
        if (j.jenkins.isQuietingDown()) {
            j.jenkins.doCancelQuietDown();
        }
    }

    @Test
    public void aFreestyleBuildInAFolderBlocksARestartUntilItEnds() throws Exception {
        FreeStyleProject job = folder.createProject(FreeStyleProject.class, "app");
        job.getBuildersList().add(new HeldBuilder());
        job.scheduleBuild2(0).waitForStart();
        assertCounts(1, 1);

        j.jenkins.doQuietDown();
        assertCounts(1, 1);

        hold.countDown();
        awaitCounts(0, 0);
    }

    /**
     * Quiet-down pauses the program, so the step ends and the build does not. A drain that waits
     * for the end of this build waits for its full timeout.
     */
    @Test
    public void aPipelineThatCanResumeDoesNotBlockARestartAndNeverEndsInQuietDown() throws Exception {
        WorkflowRun run = start("node { sleep 3 }\necho 'after'");
        j.waitForMessage("Sleeping for", run);
        awaitCounts(1, 0);

        j.jenkins.doQuietDown();
        j.waitForMessage("Pausing (Preparing for shutdown)", run);
        TimeUnit.SECONDS.sleep(5);
        assertTrue("the build stays in progress", run.isBuilding());
        assertCounts(1, 0);

        j.jenkins.doCancelQuietDown();
        j.waitForCompletion(run);
        awaitCounts(0, 0);
    }

    /** A wait does not save this build: quiet-down pauses it like every other Pipeline. */
    @Test
    public void aPipelineWithResumeDisabledNeverEndsInQuietDown() throws Exception {
        WorkflowJob job = folder.createProject(WorkflowJob.class, "app");
        job.setResumeBlocked(true);
        job.setDefinition(new CpsFlowDefinition("node { sleep 3 }\necho 'after'", true));
        WorkflowRun run = job.scheduleBuild2(0).waitForStart();
        j.waitForMessage("Sleeping for", run);

        j.jenkins.doQuietDown();
        j.waitForMessage("Pausing (Preparing for shutdown)", run);
        TimeUnit.SECONDS.sleep(5);
        assertTrue("the build stays in progress", run.isBuilding());
        assertCounts(1, 0);

        j.jenkins.doCancelQuietDown();
        j.waitForCompletion(run);
    }

    @Test
    public void aPipelineBlocksARestartWhileItsStepCannotResume() throws Exception {
        WorkflowRun run = start("node { heldStep() }\nsleep 600");
        j.waitForMessage("held step runs", run);
        assertCounts(1, 1);

        j.jenkins.doQuietDown();
        assertCounts(1, 1);

        hold.countDown();
        awaitCounts(1, 0);
        assertTrue(run.isBuilding());
        run.doKill();
        j.waitForCompletion(run);
    }

    @Test
    public void aPipelineCountsOnceForItsProgramAndItsNodeBlocks() throws Exception {
        j.jenkins.setNumExecutors(4);
        WorkflowRun run = start("parallel a: { node { echo 'held-a'; sleep 600 } }, b: { node { echo 'held-b'; sleep 600 } }");
        j.waitForMessage("held-a", run);
        j.waitForMessage("held-b", run);

        assertEquals("the idle gauge counts executors", 3, ActivityEndpoint.countRunningBuilds());
        awaitCounts(1, 0);
        run.doKill();
        j.waitForCompletion(run);
    }

    @Test
    public void aTaskThatIsNoBuildDoesNotCount() throws Exception {
        Queue.getInstance().schedule2(new HeldTask(), 0);
        long deadline = System.currentTimeMillis() + TimeUnit.SECONDS.toMillis(30);
        while (ActivityEndpoint.countRunningBuilds() == 0 && System.currentTimeMillis() < deadline) {
            Thread.sleep(50);
        }
        assertEquals("the task holds an executor", 1, ActivityEndpoint.countRunningBuilds());
        assertCounts(0, 0);
    }

    @Test
    public void theRouteAnswersBothCountsToTheMite() throws Exception {
        FreeStyleProject job = folder.createProject(FreeStyleProject.class, "app");
        job.getBuildersList().add(new HeldBuilder());
        job.scheduleBuild2(0).waitForStart();

        StringWriter body = new StringWriter();
        StaplerResponse2 rsp = mock(StaplerResponse2.class);
        when(rsp.getWriter()).thenReturn(new PrintWriter(body));
        call("GET", MITE_AUTHORITY, rsp);

        verify(rsp).setStatus(200);
        verify(rsp).setContentType("application/json");
        JSONObject answer = JSONObject.fromObject(body.toString());
        assertEquals(Set.of("running_builds", "restart_blocking_builds"), answer.keySet());
        assertEquals(1, answer.getInt("running_builds"));
        assertEquals(1, answer.getInt("restart_blocking_builds"));
    }

    @Test
    public void theRouteRefusesAnotherCallerAndAnotherMethod() throws Exception {
        StaplerResponse2 other = RefusalAssert.capturing();
        call("GET", "ROLE:varroa:developer", other);
        RefusalAssert.assertRefused(other, 403, "Forbidden: requires ROLE:varroa:system-mite authority");

        StaplerResponse2 post = RefusalAssert.capturing();
        call("POST", MITE_AUTHORITY, post);
        RefusalAssert.assertRefused(post, 405, "Method Not Allowed: only GET is served");
    }

    private static void call(String method, String authority, StaplerResponse2 rsp) {
        StaplerRequest2 req = mock(StaplerRequest2.class);
        when(req.getMethod()).thenReturn(method);
        try (ACLContext ignored = ACL.as2(new UsernamePasswordAuthenticationToken(
                "caller", "", List.of(new SimpleGrantedAuthority(authority))))) {
            new ActivityEndpoint().doRunningBuilds(req, rsp);
        }
    }

    private WorkflowRun start(String script) throws Exception {
        WorkflowJob job = folder.createProject(WorkflowJob.class, "app");
        job.setDefinition(new CpsFlowDefinition(script, true));
        return job.scheduleBuild2(0).waitForStart();
    }

    private RunningBuilds count() {
        return RunningBuilds.count(j.jenkins);
    }

    private void assertCounts(int running, int restartBlocking) {
        RunningBuilds got = count();
        assertEquals("running", running, got.running);
        assertEquals("restart blocking", restartBlocking, got.restartBlocking);
    }

    /** A Pipeline blocks a restart for a short time while its program runs between two steps. */
    private void awaitCounts(int running, int restartBlocking) throws Exception {
        long deadline = System.currentTimeMillis() + TimeUnit.SECONDS.toMillis(30);
        RunningBuilds got = count();
        while ((got.running != running || got.restartBlocking != restartBlocking)
                && System.currentTimeMillis() < deadline) {
            Thread.sleep(100);
            got = count();
        }
        assertCounts(running, restartBlocking);
    }

    private static final class HeldBuilder extends TestBuilder {
        @Override
        public boolean perform(AbstractBuild<?, ?> build, Launcher launcher, BuildListener listener)
                throws InterruptedException {
            return hold.await(2, TimeUnit.MINUTES);
        }
    }

    /** A step that runs in the Jenkins process and cannot resume, like a checkout. */
    public static final class HeldStep extends Step {
        @DataBoundConstructor
        public HeldStep() {}

        @Override
        public StepExecution start(StepContext context) {
            return new Execution(context);
        }

        private static final class Execution extends SynchronousNonBlockingStepExecution<Void> {
            private static final long serialVersionUID = 1L;

            Execution(StepContext context) {
                super(context);
            }

            @Override
            protected Void run() throws Exception {
                getContext().get(TaskListener.class).getLogger().println("held step runs");
                assertTrue("the test releases the step", hold.await(2, TimeUnit.MINUTES));
                return null;
            }
        }

        @TestExtension
        public static final class DescriptorImpl extends StepDescriptor {
            @Override
            public String getFunctionName() {
                return "heldStep";
            }

            @Override
            public Set<? extends Class<?>> getRequiredContext() {
                return Set.of(TaskListener.class);
            }
        }
    }

    /** Holds an executor and is no build, like a branch scan. */
    private static final class HeldTask extends AbstractQueueTask {
        @Override
        public String getName() {
            return "held-task";
        }

        @Override
        public String getDisplayName() {
            return getName();
        }

        @Override
        public String getUrl() {
            return "held-task/";
        }

        @Override
        public Queue.Executable createExecutable() {
            HeldTask task = this;
            return new Queue.Executable() {
                @Override
                public HeldTask getParent() {
                    return task;
                }

                @Override
                public void run() {
                    try {
                        assertTrue(hold.await(2, TimeUnit.MINUTES));
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                    }
                }
            };
        }
    }
}
