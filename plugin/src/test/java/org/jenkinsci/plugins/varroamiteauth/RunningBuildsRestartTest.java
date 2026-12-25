package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.Util;
import hudson.model.Result;
import hudson.model.TaskListener;

import java.io.ByteArrayInputStream;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Base64;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.zip.GZIPInputStream;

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
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

/** Tests of {@link RunningBuilds} over two Jenkins processes. */
public class RunningBuildsRestartTest {

    private static final String RUN_ID = "run-1";

    static volatile CountDownLatch hold;

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    @Before
    public void setUp() {
        hold = new CountDownLatch(1);
    }

    @After
    public void tearDown() {
        hold.countDown();
        VarroaCellAgentRelease.resetCellForTest();
        RunStatePusher.resetForTesting();
    }

    /**
     * A resumed Pipeline takes a one-off executor again, so a build that waits for an input
     * outside a {@code node} counts, also on a controller with no executor of its own.
     */
    @Test
    public void aResumedPipelineThatWaitsForAnInputCounts() throws Throwable {
        sessions.then(j -> {
            j.jenkins.setNumExecutors(0);
            WorkflowRun run = start(j, "input 'go on?'");
            j.waitForMessage("go on?", run);
            awaitCounts(j, 1, 0);
        });
        sessions.then(j -> {
            assertTrue(run(j).isBuilding());
            awaitCounts(j, 1, 0);
        });
    }

    /**
     * A replaced cell pod starts from the stored copy of the run, not from the Jenkins home. The
     * drain then waits for a copy that holds the end of the step.
     */
    @Test
    public void aCellHoldsTheDrainUntilTheStoredCopyHoldsTheEndOfTheStep() throws Throwable {
        StoredState stored = new StoredState();
        sessions.then(j -> {
            VarroaCellAgentRelease.setCellForTest(true);
            WorkflowRun run = start(j, "heldStep()\necho 'after the step'");
            j.waitForMessage("held step runs", run);
            RunStatePusher pusher = new RunStatePusher(RUN_ID, "acme/app", 1, run.getRootDir().toPath(),
                    "http://127.0.0.1:0", stored, new RunSpool(tmp.newFolder().toPath(), RunSpool.DEFAULT_CAP_BYTES));
            run.addAction(new VarroaIntentAction(RUN_ID, "", "", 0L));
            RunStatePusher.putForTesting(RUN_ID, pusher);
            pusher.schedule(null);
            stored.awaitProgram();

            j.jenkins.doQuietDown();
            hold.countDown();
            awaitCounts(j, 1, 0);
            stored.freeze();
        });
        Path build = sessions.getHome().toPath().resolve("jobs/acme/jobs/app/builds/1");
        stored.replace(build);
        sessions.then(j -> {
            WorkflowRun run = run(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.SUCCESS, run);
            j.assertLogContains("after the step", run);
        });
    }

    private static WorkflowRun start(JenkinsRule j, String script) throws Exception {
        Folder folder = j.jenkins.createProject(Folder.class, "acme");
        WorkflowJob job = folder.createProject(WorkflowJob.class, "app");
        job.setDefinition(new CpsFlowDefinition(script, true));
        return job.scheduleBuild2(0).waitForStart();
    }

    private static WorkflowRun run(JenkinsRule j) {
        return j.jenkins.getItemByFullName("acme/app", WorkflowJob.class).getBuildByNumber(1);
    }

    private static void awaitCounts(JenkinsRule j, int running, int restartBlocking) throws Exception {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(30);
        RunningBuilds got = RunningBuilds.count(j.jenkins);
        while ((got.running != running || got.restartBlocking != restartBlocking)
                && System.nanoTime() < deadline) {
            Thread.sleep(100);
            got = RunningBuilds.count(j.jenkins);
        }
        assertEquals("running", running, got.running);
        assertEquals("restart blocking", restartBlocking, got.restartBlocking);
    }

    /** The files of the run that left the pod. */
    private static final class StoredState implements RunStatePusher.RunStateSender {
        private final Map<String, byte[]> files = new ConcurrentHashMap<>();
        private volatile boolean frozen;

        @Override
        public Answer post(String url, net.sf.json.JSONObject record) {
            if (frozen) {
                return Answer.refused(0, "transport", 0, "");
            }
            assertEquals("each file fits one chunk", 1, record.getLong("total"));
            try (GZIPInputStream in = new GZIPInputStream(new ByteArrayInputStream(
                    Base64.getDecoder().decode(record.getString("gzip_base64"))))) {
                files.put(record.getString("relpath").replace("jobs/acme/jobs/app/builds/1/", ""), in.readAllBytes());
            } catch (java.io.IOException e) {
                throw new java.io.UncheckedIOException(e);
            }
            return Answer.accepted();
        }

        void awaitProgram() throws Exception {
            for (int i = 0; i < 300 && !files.containsKey(RunStatePusher.BUILD_XML); i++) {
                Thread.sleep(100);
            }
            assertTrue(files.keySet().toString(), files.containsKey(RunStatePusher.PROGRAM_DAT));
        }

        /** The pod stops: no later file reaches the store. */
        void freeze() {
            frozen = true;
        }

        /** Leaves only the stored files in the directory of the build. */
        void replace(Path build) throws Exception {
            Util.deleteContentsRecursive(build.toFile());
            Files.createDirectories(build.resolve("workflow"));
            for (Map.Entry<String, byte[]> file : files.entrySet()) {
                Files.write(build.resolve(file.getKey()), file.getValue());
            }
            Files.createFile(build.resolve("log"));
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
}
