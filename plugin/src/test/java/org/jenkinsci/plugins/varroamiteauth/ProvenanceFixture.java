package org.jenkinsci.plugins.varroamiteauth;

import hudson.scm.NullSCM;
import hudson.scm.SCM;

import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;

import jenkins.branch.Branch;
import jenkins.branch.BranchSource;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;

import org.jenkinsci.plugin.gitea.GiteaSCMSource;
import org.jenkinsci.plugins.github_branch_source.GitHubSCMSource;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.jvnet.hudson.test.JenkinsRule;

/** Makes branch jobs with the real sources and heads of the two forge plugins, and with no scan. */
final class ProvenanceFixture {

    private static final AtomicInteger NAMES = new AtomicInteger();

    private ProvenanceFixture() {
    }

    static GiteaSCMSource gitea() {
        GiteaSCMSource source = new GiteaSCMSource("https://git.example.com", "acme", "api");
        // The configuration page stores an empty value, and a fetch refuses null.
        source.setCredentialsId("");
        return source;
    }

    static GitHubSCMSource github() {
        return new GitHubSCMSource("acme", "api");
    }

    static org.jenkinsci.plugin.gitea.PullRequestSCMHead giteaPull(String owner, String repository) {
        boolean own = owner.equalsIgnoreCase("acme") && repository.equalsIgnoreCase("api");
        return new org.jenkinsci.plugin.gitea.PullRequestSCMHead("PR-7", 7L,
                new org.jenkinsci.plugin.gitea.BranchSCMHead("main"), ChangeRequestCheckoutStrategy.MERGE,
                own ? SCMHeadOrigin.DEFAULT : new SCMHeadOrigin.Fork(owner + "/" + repository),
                owner, repository, "topic");
    }

    /** The GitHub plugin sets the origin from the owner alone. */
    static org.jenkinsci.plugins.github_branch_source.PullRequestSCMHead githubPull(String owner, String repository) {
        return new org.jenkinsci.plugins.github_branch_source.PullRequestSCMHead("PR-7", owner, repository, "topic", 7,
                new org.jenkinsci.plugins.github_branch_source.BranchSCMHead("main"),
                "acme".equalsIgnoreCase(owner) ? SCMHeadOrigin.DEFAULT : new SCMHeadOrigin.Fork(owner),
                ChangeRequestCheckoutStrategy.MERGE);
    }

    /** Makes the branch job of {@code head} below a new multibranch project of {@code source}. */
    static WorkflowJob branchJob(JenkinsRule j, SCMSource source, SCMHead head) throws Exception {
        return branchJob(j, source, head, new NullSCM());
    }

    /** A branch job reads its Jenkinsfile from {@code scm} when its source gives no tip. */
    static WorkflowJob branchJob(JenkinsRule j, SCMSource source, SCMHead head, SCM scm) throws Exception {
        WorkflowMultiBranchProject project =
                j.jenkins.createProject(WorkflowMultiBranchProject.class, "mb" + NAMES.incrementAndGet());
        project.getSourcesList().add(new BranchSource(source));
        return project.getProjectFactory().newInstance(new Branch(source.getId(), head, scm, List.of()));
    }

    /** Reads the class of a build whose job did not change since its start. */
    static VarroaBuildClass.Result classOf(WorkflowRun run) {
        return VarroaBuildClass.of(run, VarroaBuildClass.Configuration.of(run));
    }

    /** Makes a build record that never runs. */
    static WorkflowRun record(WorkflowJob job) throws Exception {
        return new WorkflowRun(job);
    }
}
