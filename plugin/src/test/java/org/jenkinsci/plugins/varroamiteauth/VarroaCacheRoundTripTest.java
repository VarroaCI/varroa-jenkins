package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.Label;
import hudson.model.Result;
import hudson.slaves.DumbSlave;

import java.nio.charset.StandardCharsets;
import java.util.List;

import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/**
 * Proves the build cache fixture and the whole path on a real agent JVM:
 * a miss that saves, a hit from the own job that keeps the pointer, and a
 * third build that copies the tarball from the first build. Each callable
 * crosses the agent channel, and the tarball never passes the controller
 * on the restore.
 */
public class VarroaCacheRoundTripTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private VarroaCacheFixture fixture;

    @Before
    public void setUp() throws Exception {
        fixture = new VarroaCacheFixture(tmp.getRoot().toPath());
    }

    @After
    public void tearDown() {
        fixture.close();
    }

    @Test
    public void aMissThenAHitThenAHitThatCopiesFromTheFirstBuild() throws Exception {
        Folder acme = j.jenkins.createProject(Folder.class, VarroaCacheFixture.TENANT);
        VarroaTenantResolverTest.hostTenants(j, VarroaCacheFixture.TENANT);
        DumbSlave agent = j.createOnlineSlave(Label.get(VarroaCacheFixture.LABEL));
        WorkflowJob app = VarroaCacheFixture.job(acme, "app",
                "node('" + VarroaCacheFixture.LABEL + "') {\n"
                        + "  deleteDir()\n"
                        + "  varroa.cache(name: 'deps', key: 'ключ-k-7f3a9c51e2', paths: ['.cache/deps'],"
                        + " compression: 'gzip') { c ->\n"
                        + "    echo \"BODY hit=${c.hit} source=${c.source} found=${fileExists('.cache/deps/a.txt')}\"\n"
                        + "    writeFile file: '.cache/deps/a.txt', text: 'cached-' + env.BUILD_NUMBER\n"
                        + "  }\n"
                        + "}\n");

        WorkflowRun first = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", first);
        j.assertLogContains("BODY hit=false source=null found=false", first);
        j.assertLogContains("varroa.cache[deps]: saved (", first);
        List<String> firstArtifacts = VarroaCacheFixture.cacheArtifacts(first);
        assertEquals(firstArtifacts.toString(), 2, firstArtifacts.size());
        assertEquals(".varroa-cache/deps.ref", firstArtifacts.get(0));
        String tarball = firstArtifacts.get(1);
        assertTrue(tarball, tarball.matches("\\.varroa-cache/deps/[0-9a-f]{16}-[0-9a-f]{32}\\.tar\\.gz"));
        String pointer = new String(VarroaCacheFixture.readArtifact(first, ".varroa-cache/deps.ref"),
                StandardCharsets.UTF_8);
        assertTrue(pointer, pointer.contains("run=" + VarroaCacheFixture.runIdOf(first) + "\n"));
        assertTrue(pointer, pointer.contains("artifact=" + tarball + "\n"));

        WorkflowRun second = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from own job app build #1 (1 MiB, ", second);
        j.assertLogContains("BODY hit=true source=own found=true", second);
        j.assertLogContains("varroa.cache[deps]: kept", second);
        assertEquals(List.of(".varroa-cache/deps.ref"), VarroaCacheFixture.cacheArtifacts(second));
        assertEquals(pointer, new String(VarroaCacheFixture.readArtifact(second, ".varroa-cache/deps.ref"),
                StandardCharsets.UTF_8));

        fixture.calls.clear();
        WorkflowRun third = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from own job app build #1 (1 MiB, ", third);
        j.assertLogContains("BODY hit=true source=own found=true", third);
        assertTrue(fixture.calls.toString(), fixture.calls.contains(
                "artifact_url " + VarroaCacheFixture.runIdOf(second) + " .varroa-cache/deps.ref"));
        assertTrue(fixture.calls.toString(), fixture.calls.contains(
                "artifact_url " + VarroaCacheFixture.runIdOf(first) + " " + tarball));
        for (WorkflowRun r : List.of(first, second, third)) {
            j.assertLogNotContains("k-7f3a9c51e2", r);
        }
        VarroaCacheFixture.assertNoStagingLeft(new java.io.File(agent.getWorkspaceFor(app).getRemote()));
    }
}
