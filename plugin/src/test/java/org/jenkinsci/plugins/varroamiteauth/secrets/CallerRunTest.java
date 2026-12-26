package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.FreeStyleBuild;
import hudson.model.FreeStyleProject;
import hudson.model.TaskListener;
import hudson.triggers.SCMTrigger;

import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import jenkins.plugins.git.GitSCMSource;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.scriptsecurity.scripts.ScriptApproval;
import org.jenkinsci.plugins.scriptsecurity.scripts.languages.GroovyLanguage;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.replay.ReplayAction;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.libs.FolderLibraries;
import org.jenkinsci.plugins.workflow.libs.LibraryConfiguration;
import org.jenkinsci.plugins.workflow.libs.SCMSourceRetriever;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

/** Finds the run for each way in which a build of the pinned plugins asks for a credential. */
public class CallerRunTest {

    private static final String SECOND = "01990000-0000-7000-8000-00000000000b";
    private static final String THIRD = "01990000-0000-7000-8000-00000000000c";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Rule
    public GitStub git = new GitStub();

    @Before
    public void declare() {
        engine.stub.declare("alpha", "a-git", "usernamePassword").literal("username", GitStub.USER)
                .field("password", git.password).hosts(GitStub.HOST);
        engine.refresh();
    }

    /** Starts build 1, which waits at input for the rest of the test. */
    private WorkflowJob whileBuildOneWaits(String others) throws Exception {
        WorkflowRun first = SecretsHarness.start(j, "if (currentBuild.number == 1) { input 'go' } else {\n" + others + "\n}");
        SecretsHarness.awaitInput(first);
        assertEquals(0, engine.declaredReads().size());
        return first.getParent();
    }

    private WorkflowRun build(WorkflowJob job, String runId) throws Exception {
        WorkflowRun run = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(runId)).waitForStart();
        SecretsHarness.assertSuccess(j, run);
        return run;
    }

    /**
     * Each read is of the run. The first one is of the search, so it says that the consumer did not give
     * the run. A library step then makes a checkout, which gives it.
     */
    private void assertEachReadIsOf(String runId) {
        List<JSONObject> reads = engine.declaredReads();
        assertFalse("the test asks", reads.isEmpty());
        for (JSONObject read : reads) {
            assertEquals(read.toString(), "run|" + runId, read.getString("lookup") + "|" + read.getString("run_id"));
        }
        assertFalse(reads.get(0).getBoolean("names_run"));
    }

    @Test
    public void libraryStepNamesItsBuild() throws Exception {
        WorkflowJob job = whileBuildOneWaits(git.libraryStep("a-git") + "\nstubLibrary()");
        j.assertLogContains(GitStub.LIBRARY_LINE, build(job, SECOND));
        assertEachReadIsOf(SECOND);
        assertTrue(git.accepted.get() > 0);
    }

    @Test
    public void libraryStepInAParallelBranch() throws Exception {
        WorkflowJob job = whileBuildOneWaits(
                "parallel(a: { " + git.libraryStep("a-git") + "\nstubLibrary() }, b: { sleep 1 })");
        j.assertLogContains(GitStub.LIBRARY_LINE, build(job, SECOND));
        assertEachReadIsOf(SECOND);
    }

    @Test
    public void resolveScmStep() throws Exception {
        WorkflowJob job = whileBuildOneWaits("def found = resolveScm(source: [$class: 'GitSCMSource', remote: '" + git.url()
                + "', credentialsId: 'a-git', traits: [gitBranchDiscovery()]], targets: ['main'])\n"
                + "echo \"found ${found != null}\"");
        j.assertLogContains("found true", build(job, SECOND));
        assertEachReadIsOf(SECOND);
    }

    @Test
    public void libraryAnnotation() throws Exception {
        WorkflowJob job = whileBuildOneWaits("echo 'x'");
        GitSCMSource source = new GitSCMSource(git.url());
        source.setCredentialsId("a-git");
        source.setTraits(List.of(new jenkins.plugins.git.traits.BranchDiscoveryTrait()));
        ((Folder) job.getParent()).addProperty(new FolderLibraries(List.of(
                new LibraryConfiguration("stub", new SCMSourceRetriever(source)))));
        job.setDefinition(new CpsFlowDefinition("@Library('stub@main') _\nstubLibrary()", true));
        j.assertLogContains(GitStub.LIBRARY_LINE, build(job, SECOND));
        assertEachReadIsOf(SECOND);
    }

    @Test
    public void lightweightReadOfAJenkinsfile() throws Exception {
        WorkflowJob job = whileBuildOneWaits("echo 'x'");
        CpsScmFlowDefinition definition = new CpsScmFlowDefinition(git.scm(git.url(), "a-git"), "Jenkinsfile");
        definition.setLightweight(true);
        job.setDefinition(definition);
        j.assertLogContains("from the repository", build(job, SECOND));
        assertEachReadIsOf(SECOND);
    }

    /** A poll gives the last run of the job, which has ended. */
    @Test
    public void aPollIsAReadOfTheItem() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, "node { checkout([$class: 'GitSCM', branches: [[name: 'main']],"
                + " userRemoteConfigs: [[url: '" + git.url() + "', credentialsId: 'a-git']]]) }");
        job.addTrigger(new SCMTrigger(""));
        build(job, SecretsHarness.RUN_ID);
        engine.assertLastRead("run", SecretsHarness.RUN_ID, GitStub.HOST, true);
        engine.stub.requests.clear();
        git.commit("next.txt", "x");
        assertTrue(job.poll(TaskListener.NULL).hasChanges());
        for (JSONObject read : engine.declaredReads()) {
            assertEquals(read.toString(), "item|true|false", read.getString("lookup") + "|" + read.getBoolean("finished")
                    + "|" + read.getBoolean("names_run"));
        }
        assertFalse(engine.declaredReads().isEmpty());
    }

    /** The checkout is the one place where a freestyle job of an items file names a credential. */
    @Test
    public void aFreestyleCheckoutNamesItsBuild() throws Exception {
        Folder tenant = (Folder) SecretsHarness.job(j, "echo 'x'").getParent();
        FreeStyleProject job = tenant.createProject(FreeStyleProject.class, "plain");
        job.setScm(git.scm(git.url(), "a-git"));
        job.addTrigger(new SCMTrigger(""));
        FreeStyleBuild build = j.assertBuildStatusSuccess(job.scheduleBuild2(0, StubLoopback.runId(SECOND)));
        assertTrue(build.getWorkspace().child("Jenkinsfile").exists());
        assertTrue(git.accepted.get() > 0);
        List<JSONObject> reads = engine.declaredReads();
        assertFalse("the checkout asks", reads.isEmpty());
        for (JSONObject read : reads) {
            assertEquals(read.toString(), "run|" + SECOND + "|" + GitStub.HOST, read.getString("lookup") + "|"
                    + read.getString("run_id") + "|" + read.getString("host"));
        }
        engine.stub.requests.clear();
        git.commit("next.txt", "x");
        assertTrue(job.poll(TaskListener.NULL).hasChanges());
        assertFalse(engine.declaredReads().isEmpty());
        for (JSONObject read : engine.declaredReads()) {
            assertEquals(read.toString(), "item", read.getString("lookup"));
        }
    }

    @Test
    public void replayDoesNotBlockAnotherBuild() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, git.libraryStep("a-git"));
        WorkflowRun first = build(job, SecretsHarness.RUN_ID);
        WorkflowRun replay = (WorkflowRun) first.getAction(ReplayAction.class)
                .run2("input 'go'", java.util.Map.of()).getFuture().waitForStart();
        SecretsHarness.awaitInput(replay);
        engine.stub.requests.clear();
        build(job, THIRD);
        assertEachReadIsOf(THIRD);
        SecretsHarness.proceed(replay);
        SecretsHarness.assertSuccess(j, replay);
    }

    // ---- The search for a step, with a step of this test ----

    /** What the thread of the step does. */
    private static volatile java.util.function.Function<WorkflowJob, Optional<?>> probe;
    private static volatile CountDownLatch busy;
    private static volatile CountDownLatch release;

    /** Keeps the pipeline thread busy, as a loop in a script does. */
    public static void block() throws InterruptedException {
        busy.countDown();
        assertTrue(release.await(60, TimeUnit.SECONDS));
    }

    public static final class ProbeStep extends Step {
        @DataBoundConstructor
        public ProbeStep() {
        }

        @Override
        public StepExecution start(StepContext context) {
            return new Execution(context);
        }

        private static final class Execution extends SynchronousNonBlockingStepExecution<Object> {
            private static final long serialVersionUID = 1L;

            Execution(StepContext context) {
                super(context);
            }

            @Override
            protected Object run() throws Exception {
                return probe.apply(getContext().get(WorkflowRun.class).getParent()).isPresent();
            }
        }

        @TestExtension
        public static final class DescriptorImpl extends StepDescriptor {
            @Override
            public String getFunctionName() {
                return "probe";
            }

            @Override
            public Set<? extends Class<?>> getRequiredContext() {
                return Set.of(WorkflowRun.class);
            }
        }
    }

    @Test
    public void aBusyPipelineThreadGivesNoRun() throws Exception {
        busy = new CountDownLatch(1);
        release = new CountDownLatch(1);
        CompletableFuture<Optional<?>> found = new CompletableFuture<>();
        probe = job -> {
            try {
                assertTrue(busy.await(60, TimeUnit.SECONDS));
                // The thread is busy until the search ends, so only the limit can end the search.
                found.complete(CallerRun.find(job, 50L));
            } catch (InterruptedException e) {
                found.completeExceptionally(e);
            } finally {
                release.countDown();
            }
            return CallerRun.find(job, 60_000L);
        };
        StubLoopback.hostTenants(j, "alpha");
        WorkflowJob job = j.jenkins.createProject(Folder.class, "alpha").createProject(WorkflowJob.class, "deploy");
        String script = "parallel(a: { echo \"later ${probe()}\" }, b: { " + CallerRunTest.class.getName() + ".block() })";
        ScriptApproval.get().preapprove(script, GroovyLanguage.get());
        job.setDefinition(new CpsFlowDefinition(script, false));
        WorkflowRun run = build(job, SecretsHarness.RUN_ID);
        assertEquals(Optional.empty(), found.get());
        j.assertLogContains("later true", run);
        assertEquals(1_000L, CallerRun.LIMIT_MILLIS);
    }

    /** A list on a page has a thread of its own, and no live step has its name. */
    @Test
    public void anotherThreadGivesNoRun() throws Exception {
        WorkflowRun run = SecretsHarness.start(j, "input 'go'");
        SecretsHarness.awaitInput(run);
        assertEquals(Optional.empty(), CallerRun.find(run.getParent()));
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
    }
}
