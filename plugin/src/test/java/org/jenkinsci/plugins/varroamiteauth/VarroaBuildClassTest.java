package org.jenkinsci.plugins.varroamiteauth;

import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.branchJob;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.classOf;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.gitea;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.giteaPull;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.github;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.githubPull;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.record;
import static org.junit.Assert.assertEquals;

import hudson.scm.NullSCM;

import java.lang.reflect.Constructor;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;

import jenkins.branch.Branch;
import jenkins.branch.BranchSource;
import jenkins.branch.MultiBranchProjectDescriptor;
import jenkins.plugins.git.GitSCMSource;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;

import org.jenkinsci.plugin.gitea.BranchSCMHead;
import org.jenkinsci.plugin.gitea.GiteaSCMSource;
import org.jenkinsci.plugin.gitea.ReleaseSCMHead;
import org.jenkinsci.plugins.github_branch_source.GitHubSCMSource;
import org.jenkinsci.plugins.github_branch_source.GitHubTagSCMHead;
import org.jenkinsci.plugins.github_branch_source.PullRequestSCMHead;
import org.jenkinsci.plugins.varroamiteauth.VarroaProvenanceAction.Code;
import org.jenkinsci.plugins.varroamiteauth.template.VarroaMarkerFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.SCMBinder;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.ClassRule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests for {@link VarroaBuildClass} on branch jobs, with the real classes of the two forge plugins. */
public class VarroaBuildClassTest {

    @ClassRule
    public static final JenkinsRule j = new JenkinsRule();

    private static void check(String scenario, SCMSource source, SCMHead head, String buildClass, String branch,
            Code code) throws Exception {
        VarroaBuildClass.Result got = classOf(record(branchJob(j, source, head)));
        String name = scenario + ": " + source.getClass().getSimpleName() + " " + head.getClass().getSimpleName();
        assertEquals(name, buildClass, got.buildClass);
        assertEquals(name, branch, got.sourceBranch);
        assertEquals(name, code, got.code);
    }

    @Test
    public void branchJobClasses() throws Exception {
        String scenario = "A pull request of a fork";
        check(scenario, gitea(), giteaPull("other", "api"), "fork", "topic", Code.NONE);
        check(scenario, github(), githubPull("other", "api"), "fork", "topic", Code.NONE);

        scenario = "A fork below the same owner";
        check(scenario, gitea(), giteaPull("acme", "api-copy"), "fork", "topic", Code.NONE);
        PullRequestSCMHead sameOwner = githubPull("acme", "api-copy");
        assertEquals("the plugin answers the default origin", SCMHeadOrigin.DEFAULT, sameOwner.getOrigin());
        check(scenario, github(), sameOwner, "fork", "topic", Code.NONE);

        check("A pull request with no origin repository", github(), githubPull(null, null), "fork", "topic", Code.NONE);

        // The origin alone makes this pull request a fork.
        check("An origin that is not the default one", gitea(),
                new org.jenkinsci.plugin.gitea.PullRequestSCMHead("PR-7", 7L,
                        new org.jenkinsci.plugin.gitea.BranchSCMHead("main"), ChangeRequestCheckoutStrategy.MERGE,
                        new SCMHeadOrigin.Fork("acme/api"), "acme", "api", "topic"),
                "fork", "topic", Code.NONE);
        check("An origin that is not the default one", github(),
                new PullRequestSCMHead("PR-7", "acme", "api", "topic", 7,
                        new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                        new SCMHeadOrigin.Fork("acme"), ChangeRequestCheckoutStrategy.MERGE),
                "fork", "topic", Code.NONE);

        scenario = "A pull request of the same repository";
        check(scenario, gitea(), giteaPull("Acme", "Api"), "change_request", "topic", Code.NONE);
        check(scenario, github(), githubPull("Acme", "Api"), "change_request", "topic", Code.NONE);

        scenario = "A branch and a tag";
        check(scenario, gitea(), new org.jenkinsci.plugin.gitea.BranchSCMHead("main"),
                "not_change_request", "main", Code.NONE);
        check(scenario, gitea(), new org.jenkinsci.plugin.gitea.TagSCMHead("v1", 0L),
                "not_change_request", "v1", Code.NONE);
        check(scenario, github(), new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                "not_change_request", "main", Code.NONE);
        check(scenario, github(), new GitHubTagSCMHead("v1", 0L), "not_change_request", "v1", Code.NONE);

        scenario = "A head class that is not proven";
        check(scenario, gitea(), new ReleaseSCMHead("v1", 1L), "unknown", "v1", Code.HEAD_NOT_PROVEN);
        check(scenario, github(), fixOrigin(), "unknown", "topic", Code.HEAD_NOT_PROVEN);
        check(scenario, github(), fixMetadata(), "unknown", "", Code.HEAD_NOT_PROVEN);
        check(scenario, gitea(), new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                "unknown", "main", Code.HEAD_NOT_PROVEN);

        check("A source class that is not proven", new GitSCMSource("https://git.example.com/acme/api.git"),
                new SCMHead("main"), "unknown", "main", Code.SOURCE_NOT_PROVEN);
    }

    @Test
    public void aBranchNameAboveItsLimitIsNeverCut() throws Exception {
        String longest = "b".repeat(2048);
        check("The limit", gitea(), new org.jenkinsci.plugin.gitea.BranchSCMHead(longest),
                "not_change_request", longest, Code.NONE);
        check("Above the limit", gitea(), new org.jenkinsci.plugin.gitea.BranchSCMHead(longest + "b"),
                "unknown", "", Code.READ_FAILED);
    }

    /** The definition can use the first configuration, and the listener reads the second one. */
    @Test
    public void aConfigurationThatChangedSinceTheStartIsUnknown() throws Exception {
        BranchSCMHead main = new BranchSCMHead("main");
        GiteaSCMSource source = gitea();
        source.setId("fixed");
        WorkflowRun run = record(branchJob(j, source, main));
        VarroaBuildClass.Configuration start = VarroaBuildClass.Configuration.of(run);
        assertEquals("not_change_request", VarroaBuildClass.of(run, start).buildClass);
        assertEquals("no read at the start", Code.READ_FAILED, VarroaBuildClass.of(run, null).code);

        WorkflowMultiBranchProject project = (WorkflowMultiBranchProject) run.getParent().getParent();
        project.getProjectFactory().setBranch(run.getParent(),
                new Branch("fixed", new BranchSCMHead("main"), new NullSCM(), List.of()));
        assertEquals("a scan makes an equal head", Code.NONE, VarroaBuildClass.of(run, start).code);

        GiteaSCMSource other = new GiteaSCMSource("https://git.example.com", "acme", "other");
        other.setId("fixed");
        project.getSourcesList().replaceBy(List.of(new BranchSource(other)));
        assertEquals("another source with the same id", Code.READ_FAILED, VarroaBuildClass.of(run, start).code);
        assertEquals("unknown", VarroaBuildClass.of(run, start).buildClass);

        WorkflowJob plain = j.createProject(WorkflowJob.class);
        plain.setDefinition(new CpsFlowDefinition("echo 'one'", true));
        run = record(plain);
        start = VarroaBuildClass.Configuration.of(run);
        assertEquals(Code.NONE, VarroaBuildClass.of(run, start).code);
        plain.setDefinition(new CpsFlowDefinition("echo 'two'", true));
        assertEquals("another definition", Code.READ_FAILED, VarroaBuildClass.of(run, start).code);
    }

    /** A scan gives a branch job a new definition of the same class. */
    @Test
    public void aBranchJobNeedsADefinitionThatReadsItsBranch() throws Exception {
        WorkflowJob job = branchJob(j, gitea(), new BranchSCMHead("main"));
        WorkflowRun run = record(job);
        VarroaBuildClass.Configuration start = VarroaBuildClass.Configuration.of(run);
        job.setDefinition(new SCMBinder("Jenkinsfile"));
        assertEquals("a scan", Code.NONE, VarroaBuildClass.of(run, start).code);
        job.setDefinition(new VarroaMarkerFlowDefinition());
        assertEquals("another class since the start", Code.READ_FAILED, VarroaBuildClass.of(run, start).code);
        assertEquals("a template", "not_change_request", classOf(run).buildClass);

        for (FlowDefinition other : List.of(new CpsFlowDefinition("echo 'x'", true),
                new CpsScmFlowDefinition(new NullSCM(), "Jenkinsfile"), new SCMBinder("Jenkinsfile") { })) {
            job.setDefinition(other);
            VarroaBuildClass.Result got = classOf(run);
            assertEquals("unknown", got.buildClass);
            assertEquals("main", got.sourceBranch);
            assertEquals(Code.JOB_TYPE, got.code);
        }
    }

    @Test
    public void aFailedSourceLookupIsUnknown() throws Exception {
        AtomicBoolean fail = new AtomicBoolean();
        GiteaSCMSource source = gitea();
        WorkflowMultiBranchProject project = new WorkflowMultiBranchProject(j.jenkins, "failing") {
            @Override
            public SCMSource getSCMSource(String sourceId) {
                if (fail.get()) {
                    throw new IllegalStateException("the lookup failed");
                }
                return source;
            }

            @Override
            public MultiBranchProjectDescriptor getDescriptor() {
                return (MultiBranchProjectDescriptor) j.jenkins.getDescriptorOrDie(WorkflowMultiBranchProject.class);
            }
        };
        WorkflowRun run = record(project.getProjectFactory().newInstance(
                new Branch(source.getId(), new BranchSCMHead("main"), new NullSCM(), List.of())));
        VarroaBuildClass.Configuration start = VarroaBuildClass.Configuration.of(run);
        assertEquals("not_change_request", VarroaBuildClass.of(run, start).buildClass);
        fail.set(true);
        VarroaBuildClass.Result got = VarroaBuildClass.of(run, start);
        assertEquals("unknown", got.buildClass);
        assertEquals(Code.READ_FAILED, got.code);
        assertEquals("none", VarroaTrustedRevision.of(run, got).decision);
    }

    @Test
    public void aSubclassOfAProvenClassIsUnknown() throws Exception {
        String scenario = "A subclass";
        check(scenario, new GiteaSource(), new org.jenkinsci.plugin.gitea.BranchSCMHead("main"),
                "unknown", "main", Code.SOURCE_NOT_PROVEN);
        check(scenario, new GitHubSource(), new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                "unknown", "main", Code.SOURCE_NOT_PROVEN);
        check(scenario, gitea(), new GiteaBranch(), "unknown", "main", Code.HEAD_NOT_PROVEN);
        check(scenario, gitea(), new GiteaTag(), "unknown", "v1", Code.HEAD_NOT_PROVEN);
        check(scenario, gitea(), new GiteaPull(), "unknown", "topic", Code.HEAD_NOT_PROVEN);
        check(scenario, github(), new GitHubBranch(), "unknown", "main", Code.HEAD_NOT_PROVEN);
        check(scenario, github(), new GitHubTag(), "unknown", "v1", Code.HEAD_NOT_PROVEN);
        check(scenario, github(), new GitHubPull(), "unknown", "topic", Code.HEAD_NOT_PROVEN);
    }

    /** The two classes hold old saved data. Their constructors are not public. */
    private static SCMHead fixOrigin() throws Exception {
        Constructor<PullRequestSCMHead.FixOrigin> c =
                PullRequestSCMHead.FixOrigin.class.getDeclaredConstructor(PullRequestSCMHead.class);
        c.setAccessible(true);
        return c.newInstance(githubPull("acme", "api"));
    }

    private static SCMHead fixMetadata() throws Exception {
        Constructor<PullRequestSCMHead.FixMetadata> c = PullRequestSCMHead.FixMetadata.class.getDeclaredConstructor(
                String.class, Boolean.class, int.class, org.jenkinsci.plugins.github_branch_source.BranchSCMHead.class);
        c.setAccessible(true);
        return c.newInstance("PR-7", true, 7, new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"));
    }

    private static final class GiteaSource extends GiteaSCMSource {
        GiteaSource() {
            super("https://git.example.com", "acme", "api");
        }
    }

    private static final class GitHubSource extends GitHubSCMSource {
        GitHubSource() {
            super("acme", "api");
        }
    }

    private static final class GiteaBranch extends org.jenkinsci.plugin.gitea.BranchSCMHead {
        GiteaBranch() {
            super("main");
        }
    }

    private static final class GiteaTag extends org.jenkinsci.plugin.gitea.TagSCMHead {
        GiteaTag() {
            super("v1", 0L);
        }
    }

    private static final class GiteaPull extends org.jenkinsci.plugin.gitea.PullRequestSCMHead {
        GiteaPull() {
            super("PR-7", 7L, new org.jenkinsci.plugin.gitea.BranchSCMHead("main"),
                    ChangeRequestCheckoutStrategy.MERGE, SCMHeadOrigin.DEFAULT, "acme", "api", "topic");
        }
    }

    private static final class GitHubBranch extends org.jenkinsci.plugins.github_branch_source.BranchSCMHead {
        GitHubBranch() {
            super("main");
        }
    }

    private static final class GitHubTag extends GitHubTagSCMHead {
        GitHubTag() {
            super("v1", 0L);
        }
    }

    private static final class GitHubPull extends PullRequestSCMHead {
        GitHubPull() {
            super("PR-7", "acme", "api", "topic", 7,
                    new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                    SCMHeadOrigin.DEFAULT, ChangeRequestCheckoutStrategy.MERGE);
        }
    }
}
