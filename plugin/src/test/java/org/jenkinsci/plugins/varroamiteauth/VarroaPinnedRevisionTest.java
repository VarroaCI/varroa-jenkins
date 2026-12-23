package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import hudson.ExtensionList;
import hudson.model.FreeStyleProject;
import hudson.model.Job;
import hudson.model.Queue;
import hudson.model.Result;
import hudson.model.TaskListener;
import hudson.model.queue.QueueListener;
import hudson.security.ACL;
import hudson.security.ACLContext;

import java.io.BufferedReader;
import java.io.File;
import java.io.StringReader;
import java.io.StringWriter;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.stream.Collectors;

import jenkins.ExtensionFilter;
import jenkins.branch.BranchSource;
import jenkins.plugins.git.AbstractGitSCMSource;
import jenkins.plugins.git.GitSCMSource;
import jenkins.plugins.git.traits.BranchDiscoveryTrait;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMRevision;
import jenkins.scm.api.SCMRevisionAction;
import jenkins.scm.api.SCMSourceDescriptor;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;
import jenkins.scm.api.mixin.ChangeRequestSCMHead2;
import jenkins.scm.api.mixin.ChangeRequestSCMRevision;

import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.StaplerRequest2;
import org.kohsuke.stapler.StaplerResponse2;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.authority.SimpleGrantedAuthority;

/**
 * Tests for {@link VarroaPinnedRevisionAction} and {@link
 * VarroaQueuedStatusFilter}: a trigger with a revision builds that commit
 * of a real git branch, and never another commit.
 */
public class VarroaPinnedRevisionTest {

    static {
        // The fixture repository is a local directory, which the git
        // plugin refuses by default.
        System.setProperty("hudson.plugins.git.GitSCM.ALLOW_LOCAL_CHECKOUT", "true");
    }

    private static final String UNKNOWN = "0123456789abcdef0123456789abcdef01234567";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private File repo;
    private String first;
    private String second;
    private WorkflowJob job;

    @Before
    public void aBranchWithTwoCommits() throws Exception {
        repo = tmp.newFolder("repo");
        git("init", "-q", "-b", "main");
        git("config", "user.email", "test@example.com");
        git("config", "user.name", "test");
        first = commit("one");
        second = commit("two");

        WorkflowMultiBranchProject project = j.jenkins.createProject(WorkflowMultiBranchProject.class, "app");
        GitSCMSource source = new GitSCMSource(repo.getAbsolutePath());
        source.setTraits(List.of(new BranchDiscoveryTrait()));
        project.getSourcesList().add(new BranchSource(source));
        project.scheduleBuild2(0).getFuture().get();
        j.waitUntilNoActivity();
        job = project.getItem("main");
        assertNotNull("the scan must create the branch job", job);
    }

    private String commit(String text) throws Exception {
        Files.writeString(new File(repo, "Jenkinsfile").toPath(),
                "echo 'script " + text + "'\nnode {\n  checkout scm\n  echo 'file ' + readFile('file.txt')\n}\n");
        Files.writeString(new File(repo, "file.txt").toPath(), text);
        git("add", "Jenkinsfile", "file.txt");
        git("commit", "-q", "-m", text);
        return git("rev-parse", "HEAD");
    }

    private String git(String... args) throws Exception {
        List<String> command = new ArrayList<>(List.of("git"));
        command.addAll(Arrays.asList(args));
        Process process = new ProcessBuilder(command).directory(repo).redirectErrorStream(true).start();
        String out = new String(process.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
        assertEquals("git " + command + ": " + out, 0, process.waitFor());
        return out.trim();
    }

    private static StaplerResponse2 trigger(String jobPath, String revision) throws Exception {
        String runId = Uuid7.next();
        StaplerRequest2 req = mock(StaplerRequest2.class);
        when(req.getMethod()).thenReturn("POST");
        when(req.getReader()).thenReturn(new BufferedReader(new StringReader("{\"runId\":\"" + runId
                + "\",\"intentKey\":\"manual:" + runId + "\",\"jobPath\":\"" + jobPath
                + "\",\"actor\":\"github:bob\",\"revision\":\"" + revision + "\"}")));
        StaplerResponse2 rsp = RefusalAssert.capturing(new StringWriter());
        try (ACLContext ctx = ACL.as2(new UsernamePasswordAuthenticationToken(
                "mite", "", List.of(new SimpleGrantedAuthority("ROLE:varroa:system-mite"))))) {
            new VarroaRunTriggerAction().doTrigger(req, rsp);
        }
        return rsp;
    }

    private WorkflowRun build(String revision) throws Exception {
        int number = job.getNextBuildNumber();
        verify(trigger(job.getFullName(), revision)).setStatus(202);
        j.waitUntilNoActivity();
        WorkflowRun run = job.getBuildByNumber(number);
        assertNotNull("the trigger must start a build", run);
        return run;
    }

    private static List<String> revisionsOf(WorkflowRun run) {
        return run.getActions(SCMRevisionAction.class).stream()
                .map(a -> VarroaRunRecorder.revisionHash(a.getRevision())).collect(Collectors.toList());
    }

    @Test
    public void aPinnedBuildUsesTheCommitForItsScriptAndItsCheckout() throws Exception {
        WorkflowRun run = j.assertBuildStatusSuccess(build(first));

        j.assertLogContains("script one", run);
        j.assertLogContains("file one", run);
        j.assertLogNotContains("script two\n", run);
        assertEquals("the pinned commit is the only revision of the run", List.of(first), revisionsOf(run));
        assertEquals("the start event names the pinned commit", first,
                run.getAction(VarroaIntentAction.class).getForgeRevision());
    }

    @Test
    public void theBuildAfterAPinnedBuildUsesTheHead() throws Exception {
        j.assertBuildStatusSuccess(build(first));

        WorkflowRun run = j.assertBuildStatusSuccess(build(""));

        j.assertLogContains("script two", run);
        j.assertLogContains("file two", run);
        assertEquals(List.of(second), revisionsOf(run));
    }

    @Test
    public void aPinOnTheHeadBuildsTheHead() throws Exception {
        WorkflowRun run = j.assertBuildStatusSuccess(build(second));

        j.assertLogContains("script two", run);
        j.assertLogContains("file two", run);
        assertEquals(List.of(second), revisionsOf(run));
    }

    @Test
    public void aPinStaysOnItsCommitWhenTheBranchMovesAfterTheScan() throws Exception {
        String third = commit("three");

        WorkflowRun run = j.assertBuildStatusSuccess(build(second));

        j.assertLogContains("file two", run);
        assertEquals(List.of(second), revisionsOf(run));
        assertEquals(List.of(third), revisionsOf(j.assertBuildStatusSuccess(build(""))));
    }

    @Test
    public void aCommitThatAForcePushRemovedFailsTheBuild() throws Exception {
        git("reset", "-q", "--hard", first);
        String replacement = commit("replacement");
        // The repository still holds the object, as a forge does.
        assertEquals("commit", git("cat-file", "-t", second));

        WorkflowRun run = j.assertBuildStatus(Result.FAILURE, build(second));

        j.assertLogContains("Varroa could not load the pipeline of commit " + second, run);
        j.assertLogContains("This re-run builds no other commit", run);
        j.assertLogNotContains("script replacement\n", run);
        assertEquals("the failure must report on the pinned commit", List.of(second), revisionsOf(run));
        assertEquals(List.of(replacement), revisionsOf(j.assertBuildStatusSuccess(build(""))));
    }

    @Test
    public void aCommitOfAnotherRepositoryFailsTheBuild() throws Exception {
        WorkflowRun run = j.assertBuildStatus(Result.FAILURE, build(UNKNOWN));

        j.assertLogContains("Varroa could not load the pipeline of commit " + UNKNOWN, run);
    }

    @Test
    public void aRevisionThatIsNoCommitIsRefused() throws Exception {
        StaplerResponse2 rsp = trigger(job.getFullName(), "main");

        RefusalAssert.assertRefusedContaining(rsp, 400, "full commit SHA");
        assertEquals(0, Queue.getInstance().getItems().length);
    }

    @Test
    public void aJobOutsideAMultibranchProjectIgnoresTheRevision() throws Exception {
        FreeStyleProject plain = j.createFreeStyleProject("plain");

        verify(trigger("plain", first)).setStatus(202);
        j.waitUntilNoActivity();

        assertNull(plain.getLastBuild().getAction(VarroaPinnedRevisionAction.class));
        assertEquals("", plain.getLastBuild().getAction(VarroaIntentAction.class).getForgeRevision());
    }

    // ---- The revision of a change request ----

    /** The shape of the pull-request head of the GitHub plugin. */
    public static final class PullHead extends SCMHead implements ChangeRequestSCMHead2 {
        private static final long serialVersionUID = 1L;

        public PullHead() {
            super("PR-7");
        }

        @Override
        public String getId() {
            return "7";
        }

        @Override
        public SCMHead getTarget() {
            return new SCMHead("main");
        }

        @Override
        public ChangeRequestCheckoutStrategy getCheckoutStrategy() {
            return ChangeRequestCheckoutStrategy.MERGE;
        }

        @Override
        public String getOriginName() {
            return "topic";
        }
    }

    /** The shape of the pull-request revision of the GitHub plugin: base commit first, then head commit. */
    public static final class PullRevision extends ChangeRequestSCMRevision<PullHead> {
        private static final long serialVersionUID = 1L;
        private final String baseHash;
        private final String pullHash;

        public PullRevision(PullHead head, String baseHash, String pullHash) {
            super(head, new AbstractGitSCMSource.SCMRevisionImpl(head.getTarget(), baseHash));
            this.baseHash = baseHash;
            this.pullHash = pullHash;
        }

        public String getBaseHash() {
            return baseHash;
        }

        public String getPullHash() {
            return pullHash;
        }

        @Override
        public boolean equivalent(ChangeRequestSCMRevision<?> other) {
            return other instanceof PullRevision && ((PullRevision) other).pullHash.equals(pullHash);
        }

        @Override
        protected int _hashCode() {
            return pullHash.hashCode();
        }
    }

    @Test
    public void aChangeRequestPinReplacesTheHeadCommitAndKeepsTheBase() {
        PullRevision seen = new PullRevision(new PullHead(), first, second);

        SCMRevision pinned = VarroaPinnedRevisionAction.derive(seen, UNKNOWN);

        assertEquals(PullRevision.class, pinned.getClass());
        assertEquals(first, ((PullRevision) pinned).getBaseHash());
        assertEquals(UNKNOWN, ((PullRevision) pinned).getPullHash());
        assertSame("the head keeps the revision of the source", seen,
                VarroaPinnedRevisionAction.derive(seen, second));
        assertNull(VarroaPinnedRevisionAction.derive(null, second));
    }

    // ---- The trust decision of the source ----

    /** A source that trusts one commit alone. GitHub decides in this way for the pull request of an untrusted fork. */
    public static final class UntrustedSource extends GitSCMSource {
        private static final long serialVersionUID = 1L;
        private final String trusted;

        public UntrustedSource(String remote, String trusted) {
            super(remote);
            this.trusted = trusted;
        }

        @Override
        public SCMRevision getTrustedRevision(SCMRevision revision, TaskListener listener) {
            return new SCMRevisionImpl(revision.getHead(), trusted);
        }

        @TestExtension
        public static class DescriptorImpl extends SCMSourceDescriptor {
        }
    }

    @Test
    public void aPinnedBuildOfAnUntrustedSourceReadsTheTrustedScript() throws Exception {
        WorkflowMultiBranchProject project = j.jenkins.createProject(WorkflowMultiBranchProject.class, "fork");
        UntrustedSource source = new UntrustedSource(repo.getAbsolutePath(), first);
        source.setTraits(List.of(new BranchDiscoveryTrait()));
        project.getSourcesList().add(new BranchSource(source));
        project.scheduleBuild2(0).getFuture().get();
        j.waitUntilNoActivity();
        job = project.getItem("main");

        WorkflowRun head = j.assertBuildStatusSuccess(build(second));
        String third = commit("three");
        WorkflowRun older = j.assertBuildStatusSuccess(build(second));
        WorkflowRun moved = j.assertBuildStatusSuccess(build(third));

        for (WorkflowRun run : List.of(head, older, moved)) {
            j.assertLogContains("script one", run);
            j.assertLogNotContains("script two\n", run);
            j.assertLogNotContains("script three\n", run);
        }
        j.assertLogContains("file two", head);
        j.assertLogContains("file two", older);
        j.assertLogContains("file three", moved);
        assertEquals("the status goes to the pinned commit", List.of(second), revisionsOf(older));
    }

    // ---- The queued status ----

    /** Counts the jobs that enter the queue. */
    @TestExtension
    public static class CountingListener extends QueueListener {
        final List<String> entered = new ArrayList<>();

        @Override
        public synchronized void onEnterWaiting(Queue.WaitingItem item) {
            if (item.task instanceof Job) {
                entered.add(item.task.getFullDisplayName());
            }
        }
    }

    @Test
    public void theQueuedCheckListenerIsHeldAndRunsForAnUnpinnedItemOnly() throws Exception {
        VarroaQueuedStatusFilter filter = ExtensionFilter.all().get(VarroaQueuedStatusFilter.class);
        assertNotNull(filter);
        String checks = "io.jenkins.plugins.checks.status.BuildStatusChecksPublisher$JobScheduledListener";
        assertEquals("the queue must not call the listener itself", 0, QueueListener.all().stream()
                .filter(l -> l.getClass().getName().equals(checks)).count());
        assertEquals("the filter must hold the listener", 1, filter.held().stream()
                .filter(l -> l.getClass().getName().equals(checks)).count());

        CountingListener counting = ExtensionList.lookupSingleton(CountingListener.class);
        CountingListener relayed = new CountingListener();
        filter.hold(relayed);
        counting.entered.clear();
        build(first);
        build("");

        assertEquals("the queue calls any other listener for both items", 2, counting.entered.size());
        assertEquals("the relay must skip the pinned item", 1, relayed.entered.size());
    }
}
