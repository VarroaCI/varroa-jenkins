package org.jenkinsci.plugins.varroamiteauth;

import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.branchJob;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.classOf;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.gitea;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.giteaPull;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.github;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.githubPull;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.record;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.cloudbees.jenkins.plugins.sshcredentials.impl.BasicSSHUserPrivateKey;
import com.cloudbees.plugins.credentials.CredentialsScope;
import com.cloudbees.plugins.credentials.SystemCredentialsProvider;

import hudson.model.Action;
import hudson.model.Result;

import java.lang.reflect.Constructor;
import java.util.List;

import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMRevision;
import jenkins.scm.api.SCMRevisionAction;
import jenkins.scm.api.SCMSource;

import org.jenkinsci.plugin.gitea.BranchSCMHead;
import org.jenkinsci.plugin.gitea.BranchSCMRevision;
import org.jenkinsci.plugin.gitea.GiteaSCMSource;
import org.jenkinsci.plugin.gitea.PullRequestSCMHead;
import org.jenkinsci.plugin.gitea.PullRequestSCMRevision;
import org.jenkinsci.plugin.gitea.TagSCMHead;
import org.jenkinsci.plugin.gitea.TagSCMRevision;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.ClassRule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests for {@link VarroaTrustedRevision}, with the real classes of the two forge plugins. */
public class VarroaTrustedRevisionTest {

    @ClassRule
    public static final JenkinsRule j = new JenkinsRule();

    private static final String GITEA_URL = "https://git.example.com/acme/api";
    private static final List<String> NONE = List.of("none", "", "", "");

    @After
    public void closeTheGate() {
        VarroaRunRecorder.setGateOverrideForTesting(null);
        StubLoopback.forgetProcess();
    }

    private static List<String> decide(SCMSource source, SCMHead head, Action... actions) throws Exception {
        WorkflowRun run = record(branchJob(j, source, head));
        for (Action action : actions) {
            run.addAction(action);
        }
        VarroaTrustedRevision.Decision d = VarroaTrustedRevision.of(run, classOf(run));
        return List.of(d.decision, d.repository, d.ref, d.commit);
    }

    /** Makes the revision that the source gives for a pull request. Its constructor is not public. */
    private static SCMRevision giteaPullRevision(PullRequestSCMHead head, String target, String origin)
            throws Exception {
        Constructor<PullRequestSCMRevision> c = PullRequestSCMRevision.class.getDeclaredConstructor(
                PullRequestSCMHead.class, BranchSCMRevision.class, BranchSCMRevision.class);
        c.setAccessible(true);
        return c.newInstance(head, new BranchSCMRevision(head.getTarget(), target),
                new BranchSCMRevision(new BranchSCMHead(head.getOriginName()), origin));
    }

    @Test
    public void trustedRevisions() throws Exception {
        BranchSCMHead main = new BranchSCMHead("main");
        GiteaSCMSource gitea = gitea();
        gitea.setId("gitea");
        Action tipOfMain = new SCMRevisionAction(gitea, new BranchSCMRevision(main, "aaa111"));

        assertEquals("A branch build has a trusted revision",
                List.of("trusted", GITEA_URL, "refs/heads/main", "aaa111"), decide(gitea, main, tipOfMain));

        TagSCMHead tag = new TagSCMHead("v1", 0L);
        assertEquals("A tag keeps its own ref", List.of("trusted", GITEA_URL, "refs/tags/v1", "bbb222"),
                decide(gitea, tag, new SCMRevisionAction(gitea, new TagSCMRevision(tag, "bbb222"))));

        PullRequestSCMHead pull = giteaPull("acme", "api");
        assertEquals("A pull request gives its head commit",
                List.of("trusted", GITEA_URL, "refs/pull/7/head", "ccc333"),
                decide(gitea, pull, new SCMRevisionAction(gitea, giteaPullRevision(pull, "eee555", "ccc333"))));
        var github = github();
        github.setId("github");
        var githubPull = githubPull("acme", "api");
        assertEquals("A pull request gives its head commit",
                List.of("trusted", "https://github.com/acme/api.git", "refs/pull/7/head", "ccc333"),
                decide(github, githubPull, new SCMRevisionAction(github,
                        new org.jenkinsci.plugins.github_branch_source.PullRequestSCMRevision(
                                githubPull, "eee555", "ccc333"))));

        assertEquals("A template build has a trusted revision",
                List.of("trusted", GITEA_URL, "refs/heads/main", "ddd444"),
                decide(gitea(), main, new VarroaSourceTipAction("ddd444")));

        assertEquals("A pinned commit is not trusted", NONE,
                decide(gitea, main, tipOfMain, new VarroaPinnedRevisionAction("aaa111")));
        assertEquals("A null tip is not trusted", NONE, decide(gitea(), main));
    }

    @Test
    public void aTipOfAnotherSourceOrHeadIsNotTrusted() throws Exception {
        BranchSCMHead main = new BranchSCMHead("main");
        GiteaSCMSource source = gitea();
        source.setId("one");
        GiteaSCMSource other = gitea();
        other.setId("two");
        assertEquals("another source", NONE,
                decide(source, main, new SCMRevisionAction(other, new BranchSCMRevision(main, "aaa111"))));
        BranchSCMHead next = new BranchSCMHead("next");
        assertEquals("another head", NONE,
                decide(source, main, new SCMRevisionAction(source, new BranchSCMRevision(next, "aaa111"))));
        TagSCMHead tag = new TagSCMHead("main", 0L);
        assertEquals("a tag with the name of the branch", NONE,
                decide(source, main, new SCMRevisionAction(source, new TagSCMRevision(tag, "aaa111"))));
        TagSCMHead sameTag = new TagSCMHead("main", 5L);
        assertEquals("a source makes a tag head again", "trusted",
                decide(source, tag, new SCMRevisionAction(source, new TagSCMRevision(sameTag, "aaa111"))).get(0));
    }

    /** A tip with no commit is a failed read. A run with no tip is not. */
    @Test
    public void aFailedReadOfTheRevisionIsNoAbsentTip() throws Exception {
        WorkflowRun run = record(branchJob(j, gitea(), new BranchSCMHead("main")));
        assertFalse(VarroaTrustedRevision.of(run, classOf(run)).readFailed);
        run.addAction(new VarroaSourceTipAction(""));
        VarroaTrustedRevision.Decision d = VarroaTrustedRevision.of(run, classOf(run));
        assertEquals("none", d.decision);
        assertTrue(d.readFailed);
    }

    @Test
    public void aForkAndAnUnknownClassHaveNoTrustedRevision() throws Exception {
        PullRequestSCMHead fork = giteaPull("other", "api");
        assertEquals(NONE, decide(gitea(), fork,
                new SCMRevisionAction(gitea(), giteaPullRevision(fork, "eee555", "ccc333"))));
        SCMHead other = new SCMHead("main");
        assertEquals(NONE, decide(gitea(), other, new VarroaSourceTipAction("aaa111")));

        WorkflowJob plain = j.createProject(WorkflowJob.class);
        plain.setDefinition(new CpsFlowDefinition("echo 'x'", true));
        WorkflowRun run = record(plain);
        run.addAction(new VarroaSourceTipAction("aaa111"));
        VarroaBuildClass.Result build = classOf(run);
        assertEquals("not_change_request", build.buildClass);
        assertEquals("a plain job has no trusted revision", "none", VarroaTrustedRevision.of(run, build).decision);
    }

    /** The remote of this source is an {@code ssh} address, which the comparison of repositories refuses. */
    @Test
    public void aSourceWithAnSshKeyGivesAnHttpsAddress() throws Exception {
        SystemCredentialsProvider.getInstance().getCredentials().add(new BasicSSHUserPrivateKey(CredentialsScope.GLOBAL,
                "ssh-key", "git", new BasicSSHUserPrivateKey.DirectEntryPrivateKeySource("no key"), "", ""));
        GiteaSCMSource source = gitea();
        source.setSshRemote("git@git.example.com:acme/api.git");
        source.setCredentialsId("ssh-key");
        assertTrue("the fixture has an ssh remote", source.getRemote().startsWith("ssh://"));

        assertEquals(List.of("trusted", GITEA_URL, "refs/heads/main", "aaa111"),
                decide(source, new BranchSCMHead("main"), new VarroaSourceTipAction("aaa111")));
    }

    private static GiteaSCMSource server(String url) {
        return new GiteaSCMSource(url, "acme", "api");
    }

    @Test
    public void theAddressIsHttpsWithNoCredential() throws Exception {
        BranchSCMHead main = new BranchSCMHead("main");
        Action tip = new VarroaSourceTipAction("aaa111");
        assertEquals("a slash at the end", GITEA_URL, decide(server("https://git.example.com/"), main, tip).get(1));
        assertEquals("a port and a context path", "https://git.example.com:8443/forge/acme/api",
                decide(server("HTTPS://git.example.com:8443/forge/"), main, tip).get(1));
        for (String refused : List.of("http://git.example.com", "https://user:pass@git.example.com",
                "https://user@git.example.com/", "https://git.example.com/?token=t", "https://git.example.com/#t",
                "https:///forge", "git.example.com", "https://git example.com", "")) {
            assertEquals(refused, NONE, decide(server(refused), main, tip));
        }
    }

    /** The limits are 2,048 bytes for a repository and a ref, and 64 bytes for a commit. */
    @Test
    public void aValueAboveItsLimitIsNeverCut() throws Exception {
        BranchSCMHead main = new BranchSCMHead("main");
        String longest = "b".repeat(2048 - "refs/heads/".length());
        String sha256 = "a".repeat(64);
        assertEquals(List.of("trusted", GITEA_URL, "refs/heads/" + longest, sha256),
                decide(gitea(), new BranchSCMHead(longest), new VarroaSourceTipAction(sha256)));

        Action tip = new VarroaSourceTipAction("aaa111");
        assertEquals("the ref", NONE, decide(gitea(), new BranchSCMHead(longest + "b"), tip));
        assertEquals("the ref in bytes", NONE, decide(gitea(), new BranchSCMHead("\u00e9".repeat(1020)), tip));
        assertEquals("the commit", NONE, decide(gitea(), main, new VarroaSourceTipAction(sha256 + "a")));
        assertEquals("the repository", NONE,
                decide(new GiteaSCMSource("https://git.example.com", "acme", "r".repeat(2048)), main, tip));
    }

    @Test
    public void theSandboxRefusesAScriptThatAddsATip() throws Exception {
        VarroaRunRecorder.setGateOverrideForTesting("1");
        WorkflowJob job = branchJob(j, gitea(), new BranchSCMHead("main"));
        job.setDefinition(new CpsFlowDefinition("currentBuild.rawBuild.addAction(new "
                + "org.jenkinsci.plugins.varroamiteauth.VarroaSourceTipAction('aaa111'))", true));

        WorkflowRun run = job.scheduleBuild2(0, StubLoopback.runId(Uuid7.next())).get();

        j.assertBuildStatus(Result.FAILURE, run);
        assertEquals("the sandbox refuses the script", List.of(), run.getActions(VarroaSourceTipAction.class));
        List<BuildEvent> events = BuildEventSink.get().drain(400).events.stream()
                .filter(e -> e.getPhase().equals(BuildEvent.PHASE_RUN_PROVENANCE)).toList();
        assertEquals(1, events.size());
        assertEquals("the job reads no script of its branch", "unknown", events.get(0).getBuildClass());
        assertEquals("none", events.get(0).getRevisionDecision());
        assertEquals("", events.get(0).getTrustedCommit());
    }
}
