package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import hudson.model.Result;

import java.io.File;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/**
 * Proves that an abort stops the save step while it packs, on the built-in
 * node, so the pack runs in the JVM of the test.
 */
public class VarroaCacheAbortTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @After
    public void tearDown() {
        VarroaCacheNode.setPackHookForTesting(null);
    }

    private WorkflowJob job() throws Exception {
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, "app");
        p.setDefinition(new CpsFlowDefinition("node {\n"
                + "  deleteDir()\n"
                + "  writeFile file: 'out/a.txt', text: 'a'\n"
                + "  varroaCacheSave(name: 'deps', key: 'k1', paths: ['out'], compression: 'none', maxSizeMb: 10,"
                + " outcome: 'miss', pointer: '')\n"
                + "}\n", true));
        return p;
    }

    @Test
    public void anAbortWhileThePackRunsStopsTheBuildAndRemovesTheStaging() throws Exception {
        CountDownLatch entered = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        VarroaCacheNode.setPackHookForTesting(() -> {
            entered.countDown();
            try {
                release.await(60, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        });
        WorkflowJob p = job();
        WorkflowRun run = VarroaCacheFixture.start(p, UUID.randomUUID().toString());
        assertTrue("the pack starts", entered.await(60, TimeUnit.SECONDS));
        run.doStop();
        j.waitForCompletion(run);
        release.countDown();
        j.assertBuildStatus(Result.ABORTED, run);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(run));
        VarroaCacheFixture.assertNoStagingLeft(new File(j.jenkins.getWorkspaceFor(p).getRemote()));
    }

    @Test
    public void aPackThatIsNotStoppedSavesBothArtifacts() throws Exception {
        CountDownLatch entered = new CountDownLatch(1);
        VarroaCacheNode.setPackHookForTesting(entered::countDown);
        WorkflowJob p = job();
        WorkflowRun run = VarroaCacheFixture.start(p, UUID.randomUUID().toString());
        j.waitForCompletion(run);
        j.assertBuildStatus(Result.SUCCESS, run);
        assertEquals(0, entered.getCount());
        j.assertLogContains("varroa.cache[deps]: saved", run);
        assertEquals(2, VarroaCacheFixture.cacheArtifacts(run).size());
        VarroaCacheFixture.assertNoStagingLeft(new File(j.jenkins.getWorkspaceFor(p).getRemote()));
    }
}
