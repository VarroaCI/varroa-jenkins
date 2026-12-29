package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;

import hudson.model.FreeStyleProject;
import hudson.model.Items;
import hudson.plugins.git.BranchSpec;
import hudson.plugins.git.GitSCM;
import hudson.plugins.git.UserMergeOptions;
import hudson.plugins.git.UserRemoteConfig;
import hudson.plugins.git.extensions.GitSCMExtension;
import hudson.plugins.git.extensions.impl.BuildChooserSetting;
import hudson.plugins.git.extensions.impl.CheckoutOption;
import hudson.plugins.git.extensions.impl.CleanBeforeCheckout;
import hudson.plugins.git.extensions.impl.CleanCheckout;
import hudson.plugins.git.extensions.impl.CloneOption;
import hudson.plugins.git.extensions.impl.GitLFSPull;
import hudson.plugins.git.extensions.impl.LocalBranch;
import hudson.plugins.git.extensions.impl.PreBuildMerge;
import hudson.plugins.git.extensions.impl.PruneStaleBranch;
import hudson.plugins.git.extensions.impl.PruneStaleTag;
import hudson.plugins.git.extensions.impl.RelativeTargetDirectory;
import hudson.plugins.git.extensions.impl.SparseCheckoutPaths;
import hudson.plugins.git.extensions.impl.SubmoduleOption;
import hudson.plugins.git.util.DefaultBuildChooser;
import hudson.scm.NullSCM;
import hudson.scm.SCM;

import java.util.Arrays;
import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.VarroaProvenanceAction.Code;
import org.jenkinsci.plugins.varroamiteauth.template.VarroaTemplateFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.ClassRule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests for {@link VarroaPlainJobRule} and for {@link VarroaBuildClass} on plain jobs. */
public class VarroaPlainJobRuleTest {

    @ClassRule
    public static final JenkinsRule j = new JenkinsRule();

    private static final String URL = "https://git.example.com/acme/api.git";

    private static UserRemoteConfig remote(String url, String name, String refspec) {
        return new UserRemoteConfig(url, name, refspec, null);
    }

    private static GitSCM scm(List<UserRemoteConfig> remotes, List<BranchSpec> branches, GitSCMExtension... extensions) {
        return new GitSCM(remotes, branches, null, null, Arrays.asList(extensions));
    }

    private static GitSCM branch(String entry) {
        return scm(List.of(remote(URL, null, null)), List.of(new BranchSpec(entry)));
    }

    private static GitSCM extension(GitSCMExtension extension) {
        return scm(List.of(remote(URL, null, null)), List.of(new BranchSpec("*/main")), extension);
    }

    private static VarroaBuildClass.Result classOf(FlowDefinition definition) throws Exception {
        WorkflowJob job = j.createProject(WorkflowJob.class);
        job.setDefinition(definition);
        return ProvenanceFixture.classOf(new WorkflowRun(job));
    }

    private static void check(String scenario, SCM scm, Code code) throws Exception {
        assertEquals(scenario, code == Code.NONE, VarroaPlainJobRule.allows(scm));
        VarroaBuildClass.Result got = classOf(new CpsScmFlowDefinition(scm, "Jenkinsfile"));
        assertEquals(scenario, code == Code.NONE ? "not_change_request" : "unknown", got.buildClass);
        assertEquals(scenario, code, got.code);
        assertEquals("a plain job has no branch: " + scenario, "", got.sourceBranch);
    }

    @Test
    public void plainJobClasses() throws Exception {
        String scenario = "A plain job with an inline script";
        VarroaBuildClass.Result inline = classOf(new CpsFlowDefinition("echo 'x'", true));
        assertEquals(scenario, "not_change_request", inline.buildClass);
        assertEquals(scenario, Code.NONE, inline.code);

        scenario = "A literal branch";
        for (String entry : List.of("*/main", "refs/heads/main", "*/release/1.x", "refs/heads/a_b-c.d", "*/print/me",
                "*/0123abc", "*/HEAD")) {
            check(scenario + " " + entry, branch(entry), Code.NONE);
        }
        check("An empty name and an empty refspec",
                scm(List.of(remote(URL, "", "")), List.of(new BranchSpec("*/main"))), Code.NONE);
        check("A name of the remote",
                scm(List.of(remote(URL, "upstream", null)), List.of(new BranchSpec("*/main"))), Code.NONE);

        check("A refspec for pull requests", scm(List.of(remote(URL, "origin", "+refs/pull/*:refs/remotes/origin/pr/*")),
                List.of(new BranchSpec("*/main"))), Code.SCM_REFSPEC);

        scenario = "A build parameter selects the branch";
        check(scenario, branch("${BRANCH}"), Code.SCM_BRANCH);
        check(scenario, branch("*/$BRANCH"), Code.SCM_BRANCH);
        check(scenario, scm(List.of(remote("$REPO", null, null)), List.of(new BranchSpec("*/main"))), Code.SCM_REMOTE);

        for (String entry : List.of("main", "release/1.x", "0123abc", "v1", "HEAD", "FETCH_HEAD")) {
            check("A branch entry with no prefix: " + entry, branch(entry), Code.SCM_BRANCH);
        }
        for (String entry : List.of("refs/pull/7/head", "remotes/fork/main", "origin/main", "pull/7", "pr/7",
                "merge-requests/7", "*/refs/pull/7/head", "*/remotes/fork/main", "*/origin/main", "*/pull/7", "*/pr/7",
                "*/merge-requests/7", "refs/heads/refs/pull/7", "refs/tags/v1", "refs/heads/", "**", "*",
                "feature/*", "*/*/main", ":main.*", "")) {
            check("A branch entry that can name another ref: " + entry, branch(entry), Code.SCM_BRANCH);
        }

        scenario = "An extension that merges a commit";
        check(scenario, extension(new PreBuildMerge(new UserMergeOptions("origin", "main", null, null))),
                Code.SCM_EXTENSION);
        check(scenario, extension(new BuildChooserSetting(new DefaultBuildChooser())), Code.SCM_EXTENSION);

        check("Two remotes", scm(List.of(remote(URL, "origin", null), remote(URL, "other", null)),
                List.of(new BranchSpec("*/main"))), Code.SCM_REMOTE);
        check("A build parameter in the name of the remote",
                scm(List.of(remote(URL, "$REMOTE", null)), List.of(new BranchSpec("*/main"))), Code.SCM_REMOTE);
        check("Two branch entries", scm(List.of(remote(URL, null, null)),
                List.of(new BranchSpec("*/main"), new BranchSpec("*/next"))), Code.SCM_BRANCH);
    }

    @Test
    public void eachAllowedExtensionSelectsNoCommit() throws Exception {
        for (GitSCMExtension extension : List.of(new CloneOption(true, null, null), new CheckoutOption(10),
                new CleanBeforeCheckout(), new CleanCheckout(), new SparseCheckoutPaths(List.of()),
                new SubmoduleOption(false, false, false, null, null, false), new LocalBranch("**"),
                new PruneStaleBranch(), new PruneStaleTag(true), new GitLFSPull(), new RelativeTargetDirectory("src"))) {
            check(extension.getClass().getSimpleName(), extension(extension), Code.NONE);
        }
    }

    @Test
    public void anotherTypeIsUnknown() throws Exception {
        check("Another SCM", new NullSCM(), Code.SCM_TYPE);
        check("A subclass of the git SCM", new GitSCM(URL) { }, Code.SCM_TYPE);
        assertFalse("no SCM", VarroaPlainJobRule.allows(null));

        VarroaBuildClass.Result subclass = classOf(new CpsFlowDefinition("echo 'x'", true) { });
        assertEquals("unknown", subclass.buildClass);
        assertEquals(Code.JOB_TYPE, subclass.code);

        VarroaBuildClass.Result template = classOf(new VarroaTemplateFlowDefinition("go", "1.0.0", ""));
        assertEquals("not_change_request", template.buildClass);

        FreeStyleProject freestyle = j.createFreeStyleProject();
        var build = j.buildAndAssertSuccess(freestyle);
        VarroaBuildClass.Result other = VarroaBuildClass.of(build, VarroaBuildClass.Configuration.of(build));
        assertEquals("unknown", other.buildClass);
        assertEquals(Code.JOB_TYPE, other.code);
    }

    /** A {@code config.xml} with no {@code branches} element gives a null list. */
    @Test
    public void aNullListOfBranchesIsUnknown() throws Exception {
        GitSCM scm = (GitSCM) Items.XSTREAM2.fromXML("<scm class=\"hudson.plugins.git.GitSCM\">"
                + "<configVersion>2</configVersion><userRemoteConfigs><hudson.plugins.git.UserRemoteConfig><url>" + URL
                + "</url></hudson.plugins.git.UserRemoteConfig></userRemoteConfigs></scm>");
        assertNull("the fixture has no list", scm.getBranches());
        assertFalse(VarroaPlainJobRule.allows(scm));
        assertEquals(Code.SCM_BRANCH, VarroaPlainJobRule.check(scm));
    }
}
