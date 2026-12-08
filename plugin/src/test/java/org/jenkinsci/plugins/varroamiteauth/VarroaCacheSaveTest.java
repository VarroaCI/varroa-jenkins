package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.AbortException;
import hudson.FilePath;
import hudson.Launcher;
import hudson.model.BuildListener;
import hudson.model.Result;
import hudson.model.Run;

import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;

import jenkins.model.ArtifactManager;
import jenkins.model.ArtifactManagerConfiguration;
import jenkins.model.ArtifactManagerFactory;
import jenkins.model.ArtifactManagerFactoryDescriptor;
import jenkins.model.StandardArtifactManager;

import org.apache.tools.tar.TarEntry;
import org.apache.tools.tar.TarInputStream;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

/** Tests the save step and the {@code varroa.cache} block around the body. */
public class VarroaCacheSaveTest {

    private static final String NODE = "node('" + VarroaCacheFixture.LABEL + "') {\n";

    /** The fault that {@link FaultyManager} throws for a tarball archive call; {@code null} for none. */
    static volatile IOException fault;

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private VarroaCacheFixture fixture;
    private Folder acme;

    @Before
    public void setUp() throws Exception {
        fixture = new VarroaCacheFixture(tmp.getRoot().toPath());
        acme = VarroaCacheFixture.tenantOnBuiltIn(j);
    }

    @After
    public void tearDown() {
        fault = null;
        ClaimRegistry.get().resetForTesting();
        fixture.close();
    }

    private WorkflowJob job(String name, String body) throws Exception {
        return VarroaCacheFixture.job(acme, name, NODE + "  deleteDir()\n" + body + "}\n");
    }

    private static List<String> tarEntries(WorkflowRun run, String tarball) throws IOException {
        List<String> out = new ArrayList<>();
        try (InputStream in = Files.newInputStream(run.getArtifactsDir().toPath().resolve(tarball));
                TarInputStream t = new TarInputStream(in)) {
            TarEntry e;
            while ((e = t.getNextEntry()) != null) {
                out.add(e.getName());
            }
        }
        return out;
    }

    private static List<String> tarballs(WorkflowRun run) throws IOException {
        List<String> out = new ArrayList<>();
        for (String a : VarroaCacheFixture.cacheArtifacts(run)) {
            if (!a.endsWith(".ref")) {
                out.add(a);
            }
        }
        return out;
    }

    private static String pointerOf(WorkflowRun run) throws IOException {
        return new String(VarroaCacheFixture.readArtifact(run, ".varroa-cache/deps.ref"), StandardCharsets.UTF_8);
    }

    private static String groovyText(String s) {
        return "'" + s.replace("\\", "\\\\").replace("'", "\\'").replace("\n", "\\n") + "'";
    }

    private static VarroaCacheSupport.CacheArgs callArgs(String key, String... paths) throws Exception {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", "deps");
        m.put("key", key);
        m.put("paths", List.of(paths));
        return VarroaCacheSupport.readRestore(m);
    }

    @Test
    public void aSaveWritesBothArtifactsAndTheBlockReturnsTheBodyValue() throws Exception {
        WorkflowJob app = job("app",
                "  def v = varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { -> writeFile file: 'out/a.txt',"
                        + " text: 'a'; 42 }\n"
                        + "  echo \"VALUE=${v}\"\n");
        WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("VALUE=42", run);
        j.assertLogContains("varroa.cache[deps]: saved (1 MiB, ", run);
        List<String> artifacts = VarroaCacheFixture.cacheArtifacts(run);
        assertEquals(2, artifacts.size());
        assertEquals(".varroa-cache/deps.ref", artifacts.get(0));
        assertTrue(artifacts.get(1).startsWith(".varroa-cache/deps/"));
        assertEquals(List.of("out/", "out/a.txt"), tarEntries(run, artifacts.get(1)));
        assertTrue(run.getArtifacts().size() >= 2);
    }

    @Test
    public void notSavedWhenNoPathExistsOrTheTarballIsTooLarge() throws Exception {
        WorkflowRun none = fixture.build(j, job("none",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out', 'more']) { echo 'nothing' }\n"),
                Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: not saved: no path exists", none);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(none));

        WorkflowRun large = fixture.build(j, job("large",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out'], maxSizeMb: 1) {\n"
                        + "    writeFile file: 'out/big.txt', text: 'x' * 2097152\n"
                        + "  }\n"),
                Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: not saved: tarball above maxSizeMb", large);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(large));
        VarroaCacheFixture.assertNoStagingLeft(new File(j.jenkins.getWorkspaceFor(large.getParent()).getRemote()));
    }

    @Test
    public void aDirectSaveWithNoRunIdentifierWritesNothing() throws Exception {
        WorkflowJob app = job("app",
                "  writeFile file: 'out/a.txt', text: 'a'\n"
                        + "  varroaCacheSave(name: 'deps', key: 'k1', paths: ['out'], compression: 'none',"
                        + " maxSizeMb: 10, outcome: 'miss', pointer: '')\n");
        WorkflowRun run = j.buildAndAssertSuccess(app);
        j.assertLogContains("varroa.cache[deps]: not saved: no run identifier", run);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(run));
        String[] staged = new File(j.jenkins.getWorkspaceFor(app).getRemote() + "@tmp").list();
        assertTrue(staged == null || staged.length == 0);
    }

    @Test
    public void aTarballArchiveFaultArchivesNoPointer() throws Exception {
        ArtifactManagerConfiguration.get().getArtifactManagerFactories().add(new FaultyFactory());
        WorkflowJob app = job("app",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n"
                        + "  echo 'AFTER'\n");
        fault = new IOException("the store is down");
        WorkflowRun io = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: not saved: IOException: the store is down", io);
        j.assertLogContains("AFTER", io);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(io));

        fault = new AbortException("the store refuses the file");
        WorkflowRun abort = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: not saved: AbortException: the store refuses the file", abort);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(abort));
    }

    @Test
    public void aBodyExceptionPropagatesAndSavesNothing() throws Exception {
        WorkflowRun run = fixture.build(j, job("app",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) {\n"
                        + "    writeFile file: 'out/a.txt', text: 'a'\n"
                        + "    error 'BODY-BROKE'\n"
                        + "  }\n"),
                Result.FAILURE);
        j.assertLogContains("BODY-BROKE", run);
        j.assertLogNotContains("not saved", run);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(run));
    }

    @Test
    public void aBodyThatChangesTheArgumentsChangesNothingInTheSave() throws Exception {
        WorkflowRun run = fixture.build(j, job("app",
                "  def a = [name: 'deps', key: 'k1', paths: ['out']]\n"
                        + "  varroa.cache(a) {\n"
                        + "    a.paths = ['other']\n"
                        + "    a.name = 'changed'\n"
                        + "    writeFile file: 'out/a.txt', text: 'a'\n"
                        + "    writeFile file: 'other/b.txt', text: 'b'\n"
                        + "  }\n"),
                Result.SUCCESS);
        List<String> tars = tarballs(run);
        assertEquals(1, tars.size());
        assertEquals(List.of("out/", "out/a.txt"), tarEntries(run, tars.get(0)));
        assertTrue(VarroaCacheFixture.cacheArtifacts(run).contains(".varroa-cache/deps.ref"));
    }

    @Test
    public void aForgedPointerIsKeptAndTheNextRestoreSkipsIt() throws Exception {
        VarroaCacheSupport.CacheArgs a = callArgs("k1", "out");
        String foreign = UUID.randomUUID().toString();
        File foreignArtifacts = tmp.newFolder("foreign");
        fixture.recordForeign(foreign, "acme/other", foreignArtifacts);
        String forged = VarroaCacheSupport.pointerText(a, foreign,
                VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce()), 10, 1);
        WorkflowJob app = job("app",
                "  varroaCacheSave(name: 'deps', key: 'k1', paths: ['out'], compression: 'none', maxSizeMb: 10,"
                        + " outcome: 'own', pointer: " + groovyText(forged) + ")\n");
        WorkflowRun first = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: kept", first);
        assertEquals(forged, pointerOf(first));

        app.setDefinition(new org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition(NODE + "  deleteDir()\n"
                + "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n"
                + "}\n", true));
        WorkflowRun second = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: skipped own job app: producer is another job", second);
        j.assertLogContains("varroa.cache[deps]: miss", second);
        j.assertLogContains("varroa.cache[deps]: saved", second);
    }

    @Test
    public void aDirectSaveWithAPointerForAnotherKeyIsAnArgumentError() throws Exception {
        VarroaCacheSupport.CacheArgs other = callArgs("k-other", "out");
        String text = VarroaCacheSupport.pointerText(other, UUID.randomUUID().toString(),
                VarroaCacheSupport.tarballArtifact(other, VarroaCacheSupport.newNonce()), 10, 1);
        WorkflowRun run = fixture.build(j, job("app",
                "  varroaCacheSave(name: 'deps', key: 'k1', paths: ['out'], compression: 'none', maxSizeMb: 10,"
                        + " outcome: 'own', pointer: " + groovyText(text) + ")\n"),
                Result.FAILURE);
        j.assertLogContains("varroa.cache: pointer is not valid", run);
        j.assertLogNotContains("k-other", run);
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(run));
    }

    @Test
    public void thePointerNamesTheRunIdentifierOfTheClaimRegistry() throws Exception {
        WorkflowJob app = job("app",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n");
        String intentRun = UUID.randomUUID().toString();
        String registryRun = UUID.randomUUID().toString();
        VarroaIntentAction action = new VarroaIntentAction(intentRun, "", null, System.currentTimeMillis());
        action.setIntentKey("ik-cache-registry");
        ClaimRegistry.get().record("ik-cache-registry", registryRun);
        WorkflowRun run = (WorkflowRun) app.scheduleBuild2(0, action).waitForStart();
        j.waitForCompletion(run);
        j.assertBuildStatusSuccess(run);
        String pointer = pointerOf(run);
        assertTrue(pointer, pointer.contains("run=" + registryRun + "\n"));
        assertFalse(pointer, pointer.contains(intentRun));
    }

    @Test
    public void twoSavesOfNewTarballsWithOneNameKeepThePointerOfTheLastSave() throws Exception {
        WorkflowRun run = fixture.build(j, job("app",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['a']) { writeFile file: 'a/x.txt', text: 'a' }\n"
                        + "  varroa.cache(name: 'deps', key: 'k1', paths: ['b']) { writeFile file: 'b/y.txt', text: 'b' }\n"),
                Result.SUCCESS);
        List<String> tars = tarballs(run);
        assertEquals(2, tars.size());
        String second = ".varroa-cache/deps/" + VarroaCacheSupport.identity(callArgs("k1", "b")).substring(0, 16) + "-";
        String pointer = pointerOf(run);
        assertTrue(pointer, pointer.contains("artifact=" + second));
    }

    @Test
    public void aPointerOnlySaveAfterANewTarballKeepsThePointerOfTheHit() throws Exception {
        WorkflowJob app = job("app",
                "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n");
        WorkflowRun first = fixture.build(j, app, Result.SUCCESS);
        app.setDefinition(new org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition(NODE + "  deleteDir()\n"
                + "  varroa.cache(name: 'deps', key: 'k2', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n"
                + "  varroa.cache(name: 'deps', key: 'k1', paths: ['out']) { c -> echo \"SECOND hit=${c.hit}\" }\n"
                + "}\n", true));
        WorkflowRun second = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: saved", second);
        j.assertLogContains("SECOND hit=true", second);
        j.assertLogContains("varroa.cache[deps]: kept", second);
        assertEquals(1, tarballs(second).size());
        String pointer = pointerOf(second);
        assertTrue(pointer, pointer.contains("run=" + VarroaCacheFixture.runIdOf(first) + "\n"));
        assertEquals(pointerOf(first), pointer);
    }

    /** An artifact manager factory whose manager can fail a tarball archive call. */
    public static final class FaultyFactory extends ArtifactManagerFactory {
        @DataBoundConstructor
        public FaultyFactory() {
        }

        @Override
        public ArtifactManager managerFor(Run<?, ?> build) {
            return new FaultyManager(build);
        }

        @TestExtension("aTarballArchiveFaultArchivesNoPointer")
        public static final class DescriptorImpl extends ArtifactManagerFactoryDescriptor {
        }
    }

    /** Fails each archive call that holds a tarball while {@link #fault} is set. */
    public static final class FaultyManager extends StandardArtifactManager {
        FaultyManager(Run<?, ?> build) {
            super(build);
        }

        @Override
        public void archive(FilePath workspace, Launcher launcher, BuildListener listener, Map<String, String> artifacts)
                throws IOException, InterruptedException {
            IOException f = fault;
            if (f != null && artifacts.keySet().stream().anyMatch(k -> k.endsWith(".tar"))) {
                throw f;
            }
            super.archive(workspace, launcher, listener, artifacts);
        }
    }
}
