package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.FilePath;
import hudson.Launcher;
import hudson.model.BuildListener;
import hudson.model.Result;
import hudson.model.Run;

import java.io.IOException;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import jenkins.model.ArtifactManager;
import jenkins.model.ArtifactManagerConfiguration;
import jenkins.model.ArtifactManagerFactory;
import jenkins.model.ArtifactManagerFactoryDescriptor;
import jenkins.model.StandardArtifactManager;

import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * Proves the restart rules of the build cache over two Jenkins sessions on
 * one home: a restart in the body keeps the save, and a restart in the
 * restore step or the save step ends that step with the error of a step
 * that cannot resume.
 */
public class VarroaCacheResumeRestartTest {

    private static final String NODE = "node('" + VarroaCacheFixture.LABEL + "') {\n";

    /** Counts down when the held tarball archive call starts. */
    static volatile CountDownLatch archiveEntered;
    /** Ends the held tarball archive call. */
    static volatile CountDownLatch archiveRelease;

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private VarroaCacheFixture fixture;

    @Before
    public void setUp() throws Exception {
        fixture = new VarroaCacheFixture(tmp.getRoot().toPath());
        archiveEntered = new CountDownLatch(1);
        archiveRelease = new CountDownLatch(1);
    }

    @After
    public void tearDown() {
        archiveRelease.countDown();
        fixture.close();
    }

    private static WorkflowRun runOf(JenkinsRule j) {
        return j.jenkins.getItemByFullName("acme/app", WorkflowJob.class).getBuildByNumber(1);
    }

    @Test
    public void aRestartInTheBodyKeepsTheSave() throws Throwable {
        String runId = UUID.randomUUID().toString();
        sessions.then(j -> {
            Folder acme = VarroaCacheFixture.tenantOnBuiltIn(j);
            WorkflowJob app = VarroaCacheFixture.job(acme, "app", NODE
                    + "  deleteDir()\n"
                    + "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { c ->\n"
                    + "    writeFile file: 'out/a.txt', text: 'a'\n"
                    + "    echo \"in-body hit=${c.hit}\"\n"
                    + "    sleep(time: 10, unit: 'SECONDS')\n"
                    + "    echo 'after-sleep'\n"
                    + "  }\n"
                    + "}\n");
            WorkflowRun run = VarroaCacheFixture.start(app, runId);
            j.waitForMessage("Sleeping for", run);
            assertTrue(run.isBuilding());
        });
        sessions.then(j -> {
            WorkflowRun run = runOf(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.SUCCESS, run);
            j.assertLogContains("in-body hit=false", run);
            j.assertLogContains("after-sleep", run);
            j.assertLogContains("varroa.cache[deps]: saved", run);
            List<String> artifacts = VarroaCacheFixture.cacheArtifacts(run);
            assertEquals(artifacts.toString(), 2, artifacts.size());
            assertEquals(".varroa-cache/deps.ref", artifacts.get(0));
        });
    }

    @Test
    public void aRestartInTheRestoreStepEndsItAndTheRetryRunsTheStageAgain() throws Throwable {
        String runId = UUID.randomUUID().toString();
        CountDownLatch held = fixture.hold("last_successful", VarroaCacheFixture.UNAVAILABLE);
        sessions.then(j -> {
            Folder acme = VarroaCacheFixture.tenantOnBuiltIn(j);
            WorkflowJob app = VarroaCacheFixture.job(acme, "app", NODE
                    + "  deleteDir()\n"
                    + "  retry(count: 2, conditions: [nonresumable()]) {\n"
                    + "    varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { c ->\n"
                    + "      echo \"BODY hit=${c.hit}\"\n"
                    + "      writeFile file: 'out/a.txt', text: 'a'\n"
                    + "    }\n"
                    + "  }\n"
                    + "}\n");
            WorkflowRun run = VarroaCacheFixture.start(app, runId);
            assertTrue("the restore step reaches the recorder", held.await(60, TimeUnit.SECONDS));
            assertTrue(run.isBuilding());
        });
        fixture.release();
        sessions.then(j -> {
            WorkflowRun run = runOf(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.SUCCESS, run);
            j.assertLogContains("SynchronousResumeNotSupportedException", run);
            j.assertLogContains("`varroaCacheRestore` cannot be resumed", run);
            j.assertLogContains("varroa.cache[deps]: miss", run);
            j.assertLogContains("BODY hit=false", run);
            j.assertLogContains("varroa.cache[deps]: saved", run);
        });
    }

    @Test
    public void aRestartInTheSaveStepFailsTheBuild() throws Throwable {
        String runId = UUID.randomUUID().toString();
        sessions.then(j -> {
            Folder acme = VarroaCacheFixture.tenantOnBuiltIn(j);
            ArtifactManagerConfiguration.get().getArtifactManagerFactories().add(new HoldingFactory());
            WorkflowJob app = VarroaCacheFixture.job(acme, "app", NODE
                    + "  deleteDir()\n"
                    + "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n"
                    + "  echo 'AFTER-CACHE'\n"
                    + "}\n");
            WorkflowRun run = VarroaCacheFixture.start(app, runId);
            assertTrue("the save step archives the tarball", archiveEntered.await(60, TimeUnit.SECONDS));
            assertTrue(run.isBuilding());
        });
        archiveRelease.countDown();
        sessions.then(j -> {
            WorkflowRun run = runOf(j);
            j.waitForCompletion(run);
            j.assertBuildStatus(Result.FAILURE, run);
            j.assertLogContains("SynchronousResumeNotSupportedException", run);
            j.assertLogContains("`varroaCacheSave` cannot be resumed", run);
            j.assertLogNotContains("AFTER-CACHE", run);
        });
    }

    /** An artifact manager factory whose manager holds the first tarball archive call. */
    public static final class HoldingFactory extends ArtifactManagerFactory {
        @DataBoundConstructor
        public HoldingFactory() {
        }

        @Override
        public ArtifactManager managerFor(Run<?, ?> build) {
            return new HoldingManager(build);
        }

        @TestExtension("aRestartInTheSaveStepFailsTheBuild")
        public static final class DescriptorImpl extends ArtifactManagerFactoryDescriptor {
        }
    }

    /**
     * Holds a tarball archive call until the test releases it, then fails it,
     * so the call of the first session writes no artifact after the restart.
     */
    public static final class HoldingManager extends StandardArtifactManager {
        HoldingManager(Run<?, ?> build) {
            super(build);
        }

        @Override
        public void archive(FilePath workspace, Launcher launcher, BuildListener listener, Map<String, String> artifacts)
                throws IOException, InterruptedException {
            if (artifacts.keySet().stream().anyMatch(k -> k.endsWith(".tar"))) {
                archiveEntered.countDown();
                archiveRelease.await(120, TimeUnit.SECONDS);
                throw new IOException("the held archive call ends");
            }
            super.archive(workspace, launcher, listener, artifacts);
        }
    }
}
