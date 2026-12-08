package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;

import jenkins.branch.BranchSource;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;
import jenkins.scm.impl.mock.MockSCMController;
import jenkins.scm.impl.mock.MockSCMDiscoverBranches;
import jenkins.scm.impl.mock.MockSCMDiscoverChangeRequests;
import jenkins.scm.impl.mock.MockSCMSource;

import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.After;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests the ordered candidate jobs of a cache lookup. */
public class VarroaCacheJobsTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    private MockSCMController controller;

    @After
    public void tearDown() {
        if (controller != null) {
            controller.close();
        }
    }

    private static List<String> describe(List<VarroaCacheJobs.Candidate> cands) {
        List<String> out = new ArrayList<>();
        for (VarroaCacheJobs.Candidate c : cands) {
            out.add(c.source + " " + c.job + " " + c.qualified);
        }
        return out;
    }

    @Test
    public void aJobWithNoTenantHasNoCandidate() throws Exception {
        WorkflowJob loose = j.jenkins.createProject(WorkflowJob.class, "loose");
        assertEquals(List.of(), VarroaCacheJobs.candidates(loose, List.of("main")));
        VarroaTenantResolverTest.hostTenants(j, "acme");
        assertEquals(List.of(), VarroaCacheJobs.candidates(loose, List.of("main")));
    }

    @Test
    public void aNestedFolderReadsItsSiblingsByItemName() throws Exception {
        Folder acme = j.jenkins.createProject(Folder.class, "acme");
        Folder apps = acme.createProject(Folder.class, "apps");
        WorkflowJob api = apps.createProject(WorkflowJob.class, "api");
        apps.createProject(WorkflowJob.class, "web");
        apps.createProject(WorkflowJob.class, "main");
        apps.createProject(Folder.class, "nested");
        VarroaTenantResolverTest.hostTenants(j, "acme");
        assertEquals(List.of(
                "own apps/api acme/apps/api",
                "fallback apps/main acme/apps/main",
                "fallback apps/web acme/apps/web"),
                describe(VarroaCacheJobs.candidates(api, List.of("main", "nested", "api", "nope", "web", "main"))));
    }

    @Test
    public void aMultibranchChangeRequestReadsItsTargetThenTheFallbacksInOrder() throws Exception {
        controller = MockSCMController.create();
        controller.createRepository("repo");
        controller.addFile("repo", "master", "add Jenkinsfile", "Jenkinsfile",
                "echo 'built'\n".getBytes(StandardCharsets.UTF_8));
        controller.cloneBranch("repo", "master", "develop");
        controller.cloneBranch("repo", "master", "release/1.2");
        Integer cr = controller.openChangeRequest("repo", "master");

        Folder acme = j.jenkins.createProject(Folder.class, "acme");
        WorkflowMultiBranchProject project = acme.createProject(WorkflowMultiBranchProject.class, "repo");
        BranchSource source = new BranchSource(new MockSCMSource(controller, "repo",
                new MockSCMDiscoverBranches(), new MockSCMDiscoverChangeRequests(ChangeRequestCheckoutStrategy.HEAD)));
        source.setBuildStrategies(new ArrayList<>(List.of(new VarroaPushedBranchBuildStrategy())));
        project.getSourcesList().add(source);
        project.save();
        project.scheduleBuild2(0).getFuture().get();
        j.waitUntilNoActivity();
        VarroaTenantResolverTest.hostTenants(j, "acme");

        WorkflowJob change = project.getItem("CR-" + cr);
        assertNotNull("the scan makes the change request job", change);
        WorkflowJob release = project.getItem("release%2F1.2");
        assertNotNull("the scan makes the release job with an encoded name", release);

        assertEquals(List.of(
                "own repo/CR-" + cr + " acme/repo/CR-" + cr,
                "target repo/master acme/repo/master",
                "fallback repo/release%2F1.2 acme/repo/release%2F1.2",
                "fallback repo/develop acme/repo/develop"),
                describe(VarroaCacheJobs.candidates(change,
                        List.of("release/1.2", "master", "develop", "release%2F1.2", "gone"))));

        WorkflowJob master = project.getItem("master");
        assertEquals(List.of(
                "own repo/master acme/repo/master",
                "fallback repo/develop acme/repo/develop"),
                describe(VarroaCacheJobs.candidates(master, List.of("master", "develop"))));
        assertTrue(VarroaCacheJobs.candidates(master, null).size() == 1);
    }
}
