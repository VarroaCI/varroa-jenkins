package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.common.StandardUsernamePasswordCredentials;

import hudson.model.Result;

import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.stream.Collectors;

import jenkins.branch.BranchProperty;
import jenkins.branch.BranchSource;
import jenkins.branch.DefaultBranchPropertyStrategy;
import jenkins.branch.NoTriggerBranchProperty;
import jenkins.plugins.git.GitSCMSource;
import jenkins.plugins.git.traits.BranchDiscoveryTrait;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.github_branch_source.Connector;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

/** Each consumer of a multibranch project, with the host that Jenkins gives. */
public class EngineScanTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Rule
    public GitStub git = new GitStub();

    /** Who read, one text for each read since the last call: the item, the lookup, the host, and the mark. */
    private List<String> reads() {
        List<String> reads = engine.declaredReads().stream().map(EngineScanTest::who).distinct().collect(Collectors.toList());
        engine.stub.requests.clear();
        return reads;
    }

    private static String who(JSONObject read) {
        return read.getString("item_path") + " " + read.getString("lookup") + " <" + read.getString("host") + "> "
                + read.getBoolean("names_run");
    }

    private WorkflowMultiBranchProject scan() throws Exception {
        StubLoopback.hostTenants(j, "alpha");
        j.jenkins.setLabelString("varroa-tenant-alpha");
        Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
        WorkflowMultiBranchProject project = tenant.createProject(WorkflowMultiBranchProject.class, "app");
        GitSCMSource source = new GitSCMSource(git.url());
        source.setCredentialsId("a-git");
        source.setTraits(List.of(new BranchDiscoveryTrait()));
        // A build that the scan starts gets its run id from the recorder, so the test starts the build.
        BranchSource branches = new BranchSource(source);
        branches.setStrategy(new DefaultBranchPropertyStrategy(new BranchProperty[] {new NoTriggerBranchProperty()}));
        project.getSourcesList().add(branches);
        project.scheduleBuild2(0).getFuture().get();
        return project;
    }

    @Test
    public void scanReadsTheEngine() throws Exception {
        git.commit("Jenkinsfile", git.libraryStep("a-git") + "\nstubLibrary()\ninput 'checkout'\nnode {\n  checkout scm\n"
                + "  echo \"file ${fileExists('vars/stubLibrary.groovy')}\"\n}\ninput 'block'\n"
                + "withCredentials([usernamePassword(credentialsId: 'a-git', usernameVariable: 'NAME',"
                + " passwordVariable: 'PASSWORD')]) { echo \"length ${env.PASSWORD.length()}\" }");
        engine.stub.declare("alpha", "a-git", "usernamePassword").literal("username", GitStub.USER)
                .field("password", git.password).hosts(GitStub.HOST, "api.git.example.org");
        engine.refresh();
        WorkflowMultiBranchProject project = scan();
        WorkflowJob main = project.getItem("main");
        assertNotNull("the scan finds the branch", main);
        WorkflowRun run = (WorkflowRun) main.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).waitForStart();

        String branch = "alpha/app/main run <" + GitStub.HOST + "> ";
        SecretsHarness.awaitInput(run);
        assertEquals("the scan and the Jenkinsfile, and then the library",
                List.of("alpha/app project <" + GitStub.HOST + "> false", branch + "false", branch + "true"), reads());
        SecretsHarness.proceed(run);
        SecretsHarness.await("the checkout ends", () -> logOf(run).contains("file true"));
        assertEquals(List.of(branch + "true"), reads());
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        assertEquals(List.of("alpha/app/main run <> true"), reads());
        j.assertLogContains("length " + git.password.length(), run);
        assertFalse(new StoredValueSearch(git.password).isIn(logOf(run).getBytes(StandardCharsets.UTF_8)));

        // The GitHub plugin writes a commit status with the credential of the scan.
        StandardCredentials status = Connector.lookupScanCredentials(project, "https://api.git.example.org", "a-git", "acme");
        assertEquals(git.password, ((StandardUsernamePasswordCredentials) status).getPassword().getPlainText());
        assertEquals(List.of("alpha/app project <api.git.example.org> false"), reads());
    }

    private static String logOf(WorkflowRun run) {
        try {
            return JenkinsRule.getLog(run);
        } catch (java.io.IOException e) {
            return "";
        }
    }

    /** The log of the scan names the reason, and holds no value. */
    @Test
    public void aRefusedScanSaysWhy() throws Exception {
        engine.stub.declare("alpha", "a-git", "usernamePassword").literal("username", GitStub.USER)
                .field("password", git.password).hosts("git.example.org");
        engine.refresh();
        WorkflowMultiBranchProject project = scan();
        assertEquals(Result.FAILURE, project.getIndexing().getResult());
        java.io.StringWriter log = new java.io.StringWriter();
        project.getIndexing().getLogText().writeLogTo(0, log);
        assertTrue(log.toString(), log.toString().contains(
                "The credential a-git got no secret. The declaration does not allow the host. (HostRefused)"));
        assertEquals(0, git.accepted.get());
    }
}
