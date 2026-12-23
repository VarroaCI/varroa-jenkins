package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import hudson.model.Action;
import hudson.model.Job;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import jenkins.branch.Branch;
import jenkins.branch.BranchProjectFactory;
import jenkins.plugins.git.AbstractGitSCMSource;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.metadata.ObjectMetadataAction;
import jenkins.scm.api.metadata.PrimaryInstanceMetadataAction;
import jenkins.scm.api.mixin.TagSCMHead;
import net.sf.json.JSONArray;
import net.sf.json.JSONObject;
import org.junit.Test;

/**
 * Proves the branch-inventory envelope has its empty shape when no Jenkins
 * instance answers, that the head row reads a branch, a change request,
 * a tag, an orphaned branch, and the primary branch, and that the head cap
 * never drops the primary branch. The branches are hand-built, so the tests
 * need no Jenkins instance and no SCM source.
 */
public class ActivityEndpointBranchesTest {

    /** A tag head: an SCM head that Jenkins reports as a tag. */
    static final class TagHead extends SCMHead implements TagSCMHead {
        private static final long serialVersionUID = 1L;

        TagHead(String name) {
            super(name);
        }

        @Override
        public long getTimestamp() {
            return 0L;
        }
    }

    /** A branch with the given head, optional metadata, and buildable state. */
    private static Branch branchWith(SCMHead head, Action metadata, boolean buildable) {
        List<Action> actions = metadata == null ? Collections.emptyList() : List.of(metadata);
        return new Branch("source", head, null, Collections.emptyList()) {
            private static final long serialVersionUID = 1L;

            @Override
            public boolean isBuildable() {
                return buildable;
            }

            @Override
            public <T extends Action> T getAction(Class<T> type) {
                for (Action a : actions) {
                    if (type.isInstance(a)) {
                        return type.cast(a);
                    }
                }
                return null;
            }
        };
    }

    @Test
    public void noJenkinsInstanceAnswersAnEmptyInventory() {
        JSONObject envelope = ActivityEndpoint.buildBranchEnvelope(null);

        assertEquals(0, envelope.getJSONArray("projects").size());
        assertEquals(0, envelope.getInt("total"));
        assertFalse(envelope.getBoolean("truncated"));
    }

    @Test
    public void branchHeadRowCarriesKindRevisionAndNoRequest() {
        Branch branch = branchWith(new SCMHead("feature/login"), null, true);

        JSONObject row = ActivityEndpoint.buildBranchHeadRow("payments/mb/feature/login", "abc123", branch);

        assertEquals("branch", row.getString("kind"));
        assertEquals("payments/mb/feature/login", row.getString("jobPath"));
        assertEquals("abc123", row.getString("revision"));
        assertFalse(row.getBoolean("orphaned"));
        assertFalse(row.getBoolean("primary"));
        assertFalse(row.has("changeRequest"));
    }

    @Test
    public void primaryBranchHeadIsMarkedPrimary() {
        Branch branch = branchWith(new SCMHead("main"), new PrimaryInstanceMetadataAction(), true);

        JSONObject row = ActivityEndpoint.buildBranchHeadRow("payments/mb/main", "abc123", branch);

        assertTrue(row.getBoolean("primary"));
        assertEquals("branch", row.getString("kind"));
    }

    @Test
    public void changeRequestHeadCarriesItsRequest() {
        VarroaRunRecorderChangeRequestTest.PullRequestHead head =
                new VarroaRunRecorderChangeRequestTest.PullRequestHead(
                        "PR-12", "12", new SCMHead("main"), "fix/cache");
        ObjectMetadataAction metadata =
                new ObjectMetadataAction("Fix the cache", "", "https://forge.example/pr/12");

        JSONObject row = ActivityEndpoint.buildBranchHeadRow(
                "payments/mb/PR-12", "def456", branchWith(head, metadata, true));

        assertEquals("changeRequest", row.getString("kind"));
        JSONObject request = row.getJSONObject("changeRequest");
        assertEquals("12", request.getString("id"));
        assertEquals("Fix the cache", request.getString("title"));
        assertEquals("fix/cache", request.getString("sourceBranch"));
        assertEquals("main", request.getString("targetBranch"));
        assertEquals("https://forge.example/pr/12", request.getString("url"));
    }

    /** The tenant door finds the job of a fork pull request by this commit alone. */
    @Test
    @SuppressWarnings({"rawtypes", "unchecked"})
    public void aChangeRequestHeadAnswersItsHeadCommit() {
        SCMHead target = new SCMHead("main");
        Job job = mock(Job.class);
        BranchProjectFactory factory = mock(BranchProjectFactory.class);
        when(factory.getLastSeenRevision(job)).thenReturn(new VarroaRunRecorderChangeRequestTest.GitHubStyleRevision(
                new VarroaRunRecorderChangeRequestTest.PullRequestHead("PR-12", "12", target, "fix/cache"),
                new AbstractGitSCMSource.SCMRevisionImpl(target, "base111"), "head222", "merge333"));

        assertEquals("head222", ActivityEndpoint.revisionOf(factory, job));
    }

    @Test
    public void tagHeadIsReportedAsATag() {
        Branch branch = branchWith(new TagHead("v1.0"), null, true);

        JSONObject row = ActivityEndpoint.buildBranchHeadRow("payments/mb/v1.0", "", branch);

        assertEquals("tag", row.getString("kind"));
        assertFalse(row.has("changeRequest"));
    }

    @Test
    public void unbuildableBranchIsMarkedOrphaned() {
        Branch branch = branchWith(new SCMHead("old-feature"), null, false);

        JSONObject row = ActivityEndpoint.buildBranchHeadRow("payments/mb/old-feature", "9f8e", branch);

        assertTrue(row.getBoolean("orphaned"));
        assertEquals("branch", row.getString("kind"));
    }

    /** Adds the heads of the given job paths with the cap, and answers the truncation flag. */
    private static boolean addHeads(Map<String, Branch> branches, int cap, JSONArray heads) {
        return ActivityEndpoint.addBranchHeads(List.copyOf(branches.keySet()), branches::get,
                (path, branch) -> ActivityEndpoint.buildBranchHeadRow(path, "", branch), cap, heads);
    }

    @Test
    public void primaryHeadPastTheCapIsStillExported() {
        Map<String, Branch> branches = new LinkedHashMap<>();
        branches.put("payments/mb/a", branchWith(new SCMHead("a"), null, true));
        branches.put("payments/mb/b", branchWith(new SCMHead("b"), null, true));
        branches.put("payments/mb/main", branchWith(new SCMHead("main"), new PrimaryInstanceMetadataAction(), true));
        JSONArray heads = new JSONArray();

        boolean truncated = addHeads(branches, 2, heads);

        assertTrue(truncated);
        assertEquals(2, heads.size());
        assertEquals("payments/mb/main", heads.getJSONObject(0).getString("jobPath"));
        assertTrue(heads.getJSONObject(0).getBoolean("primary"));
        assertEquals("payments/mb/a", heads.getJSONObject(1).getString("jobPath"));
    }

    @Test
    public void primaryHeadInsideTheCapIsExportedOnce() {
        Map<String, Branch> branches = new LinkedHashMap<>();
        branches.put("payments/mb/a", branchWith(new SCMHead("a"), null, true));
        branches.put("payments/mb/main", branchWith(new SCMHead("main"), new PrimaryInstanceMetadataAction(), true));
        branches.put("payments/mb/b", branchWith(new SCMHead("b"), null, true));
        JSONArray heads = new JSONArray();

        boolean truncated = addHeads(branches, 5, heads);

        assertFalse(truncated);
        assertEquals(3, heads.size());
        assertEquals("payments/mb/main", heads.getJSONObject(0).getString("jobPath"));
        assertEquals("payments/mb/a", heads.getJSONObject(1).getString("jobPath"));
        assertEquals("payments/mb/b", heads.getJSONObject(2).getString("jobPath"));
    }

    @Test
    public void headsWithNoPrimaryKeepJobOrderUpToTheCap() {
        Map<String, Branch> branches = new LinkedHashMap<>();
        branches.put("payments/mb/a", branchWith(new SCMHead("a"), null, true));
        branches.put("payments/mb/none", null);
        branches.put("payments/mb/b", branchWith(new SCMHead("b"), null, true));
        branches.put("payments/mb/c", branchWith(new SCMHead("c"), null, true));
        JSONArray heads = new JSONArray();

        boolean truncated = addHeads(branches, 2, heads);

        assertTrue(truncated);
        assertEquals(2, heads.size());
        assertEquals("payments/mb/a", heads.getJSONObject(0).getString("jobPath"));
        assertEquals("payments/mb/b", heads.getJSONObject(1).getString("jobPath"));
    }
}
