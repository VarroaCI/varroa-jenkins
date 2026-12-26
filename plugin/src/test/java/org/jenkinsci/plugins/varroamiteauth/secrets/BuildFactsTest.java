package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.Queue;
import hudson.model.Result;

import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;

import jenkins.branch.BranchProperty;
import jenkins.branch.BranchSource;
import jenkins.branch.DefaultBranchPropertyStrategy;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;
import jenkins.scm.impl.mock.MockChangeRequestSCMHead;
import jenkins.scm.impl.mock.MockSCM;
import jenkins.scm.impl.mock.MockSCMController;
import jenkins.scm.impl.mock.MockSCMDiscoverBranches;
import jenkins.scm.impl.mock.MockSCMHead;
import jenkins.scm.impl.mock.MockSCMSource;
import jenkins.scm.impl.mock.MockTagSCMHead;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

public class BuildFactsTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    /**
     * The recorder compares the item path of a read with the job path of the claim of the same build.
     */
    @Test
    public void branchNamesEqualTheClaim() throws Exception {
        List<String> branches = List.of("feature/x", "a%2Fb", "ü");
        try (MockSCMController scm = MockSCMController.create()) {
            scm.createRepository("app");
            for (String branch : branches) {
                scm.createBranch("app", branch);
                scm.addFile("app", branch, "add the file", "Jenkinsfile", "echo 'x'".getBytes());
            }
            Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
            WorkflowMultiBranchProject project = tenant.createProject(WorkflowMultiBranchProject.class, "site");
            BranchSource source = new BranchSource(new MockSCMSource(scm, "app", new MockSCMDiscoverBranches()));
            source.setStrategy(new DefaultBranchPropertyStrategy(new BranchProperty[0]));
            project.getSourcesList().add(source);
            project.scheduleBuild2(0).getFuture().get();
            assertEquals(branches.size(), project.getItems().size());
            j.waitUntilNoActivity();
            // A quiet Jenkins starts no build, so each next build stays in the queue for its claim.
            j.jenkins.doQuietDown();
            // The ref is the name in Git, and the item path has the name that Jenkins gives the branch job.
            List<String> refs = new ArrayList<>();
            for (WorkflowJob job : project.getItems()) {
                engine.stub.requests.clear();
                job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID));
                Queue.Item item = j.jenkins.getQueue().getItem(job);
                engine.stub.claim(item, job, SecretsHarness.RUN_ID, engine.tokenFile());
                SecretsHarness.await("a claim", () -> !engine.stub.requestsFor("/v1/claim").isEmpty());
                JSONObject claim = JSONObject.fromObject(engine.stub.bodiesFor("/v1/claim").get(0));

                SecretsReader.get().readDirect(BuildFacts.of(job), "main", "reader",
                        Map.of("app/deploy", List.of("token")));
                JSONObject read = JSONObject.fromObject(engine.stub.bodiesFor(StubLoopback.SECRETS_READ_PATH).get(0));

                assertEquals(claim.getString("job_path"), read.getString("item_path"));
                assertEquals("the item path ends with the branch of the claim",
                        "alpha/site/" + claim.getString("branch"), read.getString("item_path"));
                refs.add(read.getString("ref"));
                assertEquals("site", read.getString("job"));
                assertEquals("branch", read.getString("ref_type"));
                assertEquals("repository", read.getString("script"));
            }
            assertEquals(Set.copyOf(branches), Set.copyOf(refs));
            j.jenkins.getQueue().clear();
        }
    }

    @Test
    public void headFacts() {
        SCMHead branch = new MockSCMHead("main");
        assertEquals("branch", BuildSource.refTypeOf(branch));
        assertEquals("false", BuildSource.forkOf(branch));
        SCMHead tag = new MockTagSCMHead("v1", 1L);
        assertEquals("tag", BuildSource.refTypeOf(tag));
        assertEquals("false", BuildSource.forkOf(tag));
        SCMHead change = new MockChangeRequestSCMHead(SCMHeadOrigin.DEFAULT, 1, "main",
                ChangeRequestCheckoutStrategy.HEAD, true);
        assertEquals("change_request", BuildSource.refTypeOf(change));
        assertEquals("false", BuildSource.forkOf(change));
        SCMHead fork = new MockChangeRequestSCMHead(new SCMHeadOrigin.Fork("other"), 2, "main",
                ChangeRequestCheckoutStrategy.HEAD, true);
        assertEquals("change_request", BuildSource.refTypeOf(fork));
        assertEquals("true", BuildSource.forkOf(fork));
        assertEquals("", BuildSource.refTypeOf(null));
    }

    @Test
    public void factsOfABuildAndOfAJobWithNoBranch() throws Exception {
        Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
        Folder group = tenant.createProject(Folder.class, "group");
        WorkflowJob job = group.createProject(WorkflowJob.class, "deploy");
        job.setDefinition(new CpsFlowDefinition("echo 'x'", true));
        WorkflowRun run = j.assertBuildStatus(Result.SUCCESS,
                job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)));

        BuildFacts facts = BuildFacts.of(run, true);
        assertEquals("alpha/group/deploy", facts.itemPath);
        assertEquals("group/deploy", facts.job);
        assertEquals(SecretsHarness.RUN_ID, facts.runId);
        assertEquals(1L, facts.buildNumber);
        assertEquals("run", facts.lookup);
        assertEquals(true, facts.resumed);
        assertEquals("job", facts.script);
        assertEquals("", facts.refType);
        assertEquals("", facts.ref);
        assertEquals("", facts.fork);
        assertEquals("", facts.repository);

        assertEquals("item", BuildFacts.of(job).lookup);
        assertEquals("project", BuildFacts.of(group).lookup);
    }

    private static CpsScmFlowDefinition fromScm(MockSCMController scm, String repository) {
        return new CpsScmFlowDefinition(
                new MockSCM(scm, repository, new MockSCMHead("master"), null), "Jenkinsfile");
    }

    /**
     * A person changes the job from an inline script to a repository while its build waits. The build
     * has the old script, so its read must not have the facts of the new definition. A later build has them.
     */
    @Test
    public void aRunningBuildKeepsTheSourceOfItsStart() throws Exception {
        try (MockSCMController scm = MockSCMController.create()) {
            scm.createRepository("app");
            scm.addFile("app", "master", "add the file", "Jenkinsfile", "echo 'from the repository'".getBytes());
            WorkflowJob job = SecretsHarness.job(j, "input 'go'\n" + String.format(SecretsHarness.BLOCK, ""));
            WorkflowRun run = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).waitForStart();
            SecretsHarness.awaitInput(run);

            job.setDefinition(fromScm(scm, "app"));
            job.save();
            assertEquals("repository", BuildFacts.of(job).script);
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
            JSONObject read = JSONObject.fromObject(engine.stub.bodiesFor(StubLoopback.SECRETS_READ_PATH).get(0));
            assertEquals("job", read.getString("script"));

            WorkflowRun next = j.assertBuildStatus(Result.SUCCESS,
                    job.scheduleBuild2(0, StubLoopback.runId("01990000-0000-7000-8000-00000000000b")));
            assertEquals("repository", BuildFacts.of(next, false).script);
        }
    }

    /** The source is in build.xml, and a build with no known source gets no secret. */
    @Test
    public void aBuildWithNoKnownSourceGetsNoSecret() throws Exception {
        WorkflowRun run = SecretsHarness.start(j, "input 'go'");
        SecretsHarness.awaitInput(run);
        assertTrue(Files.readString(run.getRootDir().toPath().resolve("build.xml")).contains("BuildSource"));
        assertTrue(BuildFacts.of(run, false).sourceKnown);
        BuildSource.check(run);
        assertTrue("the job did not change", BuildFacts.of(run, false).sourceKnown);

        // A job that changes between the start of the build and the end of its program.
        try (MockSCMController scm = MockSCMController.create()) {
            run.getParent().setDefinition(fromScm(scm, "app"));
            BuildSource.check(run);
        }
        assertRefused(run);
        run.removeActions(BuildSource.class);
        assertRefused(run);
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
    }

    private void assertRefused(WorkflowRun run) {
        SecretsException refused = assertThrows(SecretsException.class, () -> SecretsReader.get().readDirect(
                BuildFacts.of(run, false), "main", "reader", Map.of("app/deploy", List.of("token"))));
        assertEquals("IdentityRefused", refused.getReason());
        assertTrue(engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).isEmpty());
    }
}
