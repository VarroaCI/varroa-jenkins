package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.Result;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.function.Predicate;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests the restore step: each status, each skip reason, each fault, and the directory check. */
public class VarroaCacheRestoreTest {

    private static final String KEY = "k-7f3a9c51e2";
    private static final String NODE = "node('" + VarroaCacheFixture.LABEL + "') {\n";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private VarroaCacheFixture fixture;
    private Folder acme;
    private int savedReadMillis;

    @Before
    public void setUp() throws Exception {
        savedReadMillis = VarroaCacheNode.readMillis;
        fixture = new VarroaCacheFixture(tmp.getRoot().toPath());
        acme = VarroaCacheFixture.tenantOnBuiltIn(j);
    }

    @After
    public void tearDown() {
        VarroaCacheNode.readMillis = savedReadMillis;
        fixture.close();
    }

    /** A script that deletes the workspace, calls the cache, and writes {@code out/a.txt} in the body. */
    private static String script(String extraArgs) {
        return NODE
                + "  deleteDir()\n"
                + "  varroa.cache(name: 'deps', key: '" + KEY + "', paths: ['out']" + extraArgs + ") { c ->\n"
                + "    echo \"BODY hit=${c.hit} source=${c.source} found=${fileExists('out/a.txt')}\"\n"
                + "    writeFile file: 'out/a.txt', text: 'cached'\n"
                + "  }\n"
                + "}\n";
    }

    private WorkflowJob job(String name, String extraArgs) throws Exception {
        return VarroaCacheFixture.job(acme, name, script(extraArgs));
    }

    private static VarroaCacheSupport.CacheArgs callArgs(String key) throws Exception {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", "deps");
        m.put("key", key);
        m.put("paths", List.of("out"));
        return VarroaCacheSupport.readRestore(m);
    }

    private static void putPointer(WorkflowRun run, String text) throws Exception {
        VarroaCacheFixture.putArtifact(run, ".varroa-cache/deps.ref", text.getBytes(StandardCharsets.UTF_8));
    }

    private static String tarballOf(WorkflowRun run) throws Exception {
        for (String a : VarroaCacheFixture.cacheArtifacts(run)) {
            if (a.endsWith(".tar")) {
                return a;
            }
        }
        throw new AssertionError("no tarball in " + run);
    }

    private static void assertNoCacheArtifact(WorkflowRun run) throws Exception {
        assertEquals(List.of(), VarroaCacheFixture.cacheArtifacts(run));
    }

    // ---- statuses ----

    @Test
    public void aHitFromAFallbackJobArchivesNothingAndALastRunWithNoPointerWritesNoLine() throws Exception {
        WorkflowJob main = job("main", "");
        fixture.build(j, main, Result.SUCCESS);
        WorkflowJob feature = job("feature", ", fallbackBranches: ['main']");

        WorkflowRun first = fixture.build(j, feature, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from fallback job main build #1 (1 MiB, ", first);
        j.assertLogContains("BODY hit=true source=fallback found=true", first);
        j.assertLogNotContains("skipped", first);
        assertNoCacheArtifact(first);

        WorkflowRun second = fixture.build(j, feature, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from fallback job main build #1", second);
        j.assertLogNotContains("skipped", second);
        j.assertLogNotContains(KEY, second);
        assertNoCacheArtifact(second);
    }

    @Test
    public void theOwnJobComesBeforeAFallback() throws Exception {
        fixture.build(j, job("main", ""), Result.SUCCESS);
        WorkflowJob own = job("own", "");
        fixture.build(j, own, Result.SUCCESS);
        own.setDefinition(new CpsFlowDefinition(script(", fallbackBranches: ['main']"), true));
        WorkflowRun run = fixture.build(j, own, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from own job own build #1", run);
        j.assertLogContains("BODY hit=true source=own found=true", run);
        j.assertLogContains("varroa.cache[deps]: kept", run);
        assertEquals(List.of(".varroa-cache/deps.ref"), VarroaCacheFixture.cacheArtifacts(run));
    }

    @Test
    public void aTarballThatIsNotATarFileGivesAPartialRestoreAndNoOtherCandidate() throws Exception {
        fixture.build(j, job("main", ""), Result.SUCCESS);
        WorkflowJob app = job("app", ", fallbackBranches: ['main']");
        VarroaCacheSupport.CacheArgs a = callArgs(KEY);
        String tarball = VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce());
        byte[] junk = "this is not a tar file".repeat(100).getBytes(StandardCharsets.UTF_8);
        String appRun = UUID.randomUUID().toString();
        File appArtifacts = tmp.newFolder("app-artifacts");
        Files.createDirectories(appArtifacts.toPath().resolve(".varroa-cache/deps"));
        Files.write(appArtifacts.toPath().resolve(tarball), junk);
        Files.writeString(appArtifacts.toPath().resolve(".varroa-cache/deps.ref"),
                VarroaCacheSupport.pointerText(a, appRun, tarball, junk.length, 1));
        fixture.recordForeign(appRun, "acme/app", appArtifacts);
        fixture.setLastSuccessful("acme/app", appRun);
        fixture.calls.clear();

        WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: restore failed, the paths can hold a partial restore;"
                + " nothing will be saved", run);
        j.assertLogContains("BODY hit=false source=null", run);
        assertNoCacheArtifact(run);
        assertFalse(fixture.calls.toString(), fixture.calls.contains("last_successful acme/main"));
    }

    @Test
    public void offWithNoRunIdentifier() throws Exception {
        WorkflowJob app = job("app", "");
        WorkflowRun run = j.buildAndAssertSuccess(app);
        j.assertLogContains("varroa.cache[deps]: off: no run identifier", run);
        j.assertLogContains("BODY hit=false source=null", run);
        assertNoCacheArtifact(run);
    }

    @Test
    public void offWithNoTenant() throws Exception {
        WorkflowJob loose = j.jenkins.createProject(WorkflowJob.class, "loose");
        loose.setDefinition(new CpsFlowDefinition(script(""), true));
        WorkflowRun run = fixture.build(j, loose, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: off: no tenant", run);
        assertNoCacheArtifact(run);
    }

    @Test
    public void aMissSavesAndAHitLineNamesTheBuildAndTheSize() throws Exception {
        WorkflowJob app = VarroaCacheFixture.job(acme, "app", NODE
                + "  deleteDir()\n"
                + "  varroa.cache(name: 'deps', key: '" + KEY + "', paths: ['out']) { c ->\n"
                + "    echo \"BODY hit=${c.hit} key-length=${c.key.length()}\"\n"
                + "    writeFile file: 'out/big.txt', text: 'x' * 5242880\n"
                + "  }\n"
                + "}\n");
        WorkflowRun first = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", first);
        j.assertLogContains("BODY hit=false key-length=12", first);
        j.assertLogContains("varroa.cache[deps]: saved (6 MiB, ", first);
        WorkflowRun second = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: hit from own job app build #1 (6 MiB, ", second);
        for (WorkflowRun r : List.of(first, second)) {
            j.assertLogNotContains(KEY, r);
        }
    }

    // ---- skip reasons ----

    @Test
    public void aPermanentVetoSkipsTheCandidateAndTheLookupGoesOn() throws Exception {
        fixture.build(j, job("main", ""), Result.SUCCESS);
        WorkflowJob app = job("app", ", fallbackBranches: ['main']");
        fixture.build(j, app, Result.SUCCESS);
        fixture.answerOnce("last_successful", b -> "main".equals(b.optString("job_path")),
                VarroaCacheFixture.CROSS_TENANT);
        fixture.answerOnce("artifact_url", b -> b.optString("path").endsWith(".ref"),
                VarroaCacheFixture.CROSS_TENANT);
        WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: skipped own job app: not permitted: CROSS_TENANT", run);
        j.assertLogContains("varroa.cache[deps]: skipped fallback job main: not permitted: CROSS_TENANT", run);
        j.assertLogContains("varroa.cache[deps]: miss", run);
        j.assertLogContains("varroa.cache[deps]: saved", run);
        j.assertLogNotContains(KEY, run);
    }

    @Test
    public void aLastSuccessfulRunThatIsGoneWritesNoLine() throws Exception {
        WorkflowJob app = job("app", "");
        fixture.build(j, app, Result.SUCCESS);
        fixture.answerOnce("last_successful", VarroaCacheFixture.NOT_FOUND);
        WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", run);
        j.assertLogNotContains("skipped", run);
    }

    @Test
    public void eachPointerThatIsNotValidIsSkipped() throws Exception {
        WorkflowJob app = job("app", "");
        WorkflowRun seed = fixture.build(j, app, Result.SUCCESS);
        String good = new String(VarroaCacheFixture.readArtifact(seed, ".varroa-cache/deps.ref"),
                StandardCharsets.UTF_8);
        VarroaCacheSupport.CacheArgs a = callArgs(KEY);
        String badArtifact = VarroaCacheSupport.pointerText(a, VarroaCacheFixture.runIdOf(seed),
                ".varroa-cache/deps/elsewhere.tar", 10, 1);
        for (String text : List.of(good + "x".repeat(5000), "garbage", badArtifact)) {
            putPointer(seed, text);
            fixture.setLastSuccessful("acme/app", VarroaCacheFixture.runIdOf(seed));
            WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
            j.assertLogContains("varroa.cache[deps]: skipped own job app: pointer not valid", run);
            j.assertLogContains("varroa.cache[deps]: miss", run);
            j.assertLogNotContains(KEY, run);
        }
    }

    @Test
    public void anotherKeyOrAnotherPathListWritesNoSkipLine() throws Exception {
        WorkflowJob app = job("app", "");
        fixture.build(j, app, Result.SUCCESS);
        WorkflowJob otherKey = VarroaCacheFixture.job(acme, "other-key", script("").replace(KEY, "k-other"));
        fixture.setLastSuccessful("acme/other-key", fixture.lastOf("acme/app"));
        WorkflowRun run = fixture.build(j, otherKey, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", run);
        j.assertLogNotContains("skipped", run);
        WorkflowJob otherPaths = VarroaCacheFixture.job(acme, "other-paths",
                script("").replace("paths: ['out']", "paths: ['out', 'more']"));
        fixture.setLastSuccessful("acme/other-paths", fixture.lastOf("acme/app"));
        WorkflowRun run2 = fixture.build(j, otherPaths, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", run2);
        j.assertLogNotContains("skipped", run2);
    }

    @Test
    public void aPointerToAnotherJobOrToARunThatIsGoneIsSkipped() throws Exception {
        WorkflowJob app = job("app", "");
        WorkflowRun seed = fixture.build(j, app, Result.SUCCESS);
        VarroaCacheSupport.CacheArgs a = callArgs(KEY);
        String tarball = tarballOf(seed);
        long size = Files.size(seed.getArtifactsDir().toPath().resolve(tarball));

        String foreign = UUID.randomUUID().toString();
        fixture.recordForeign(foreign, "acme/other", seed.getArtifactsDir());
        String gone = UUID.randomUUID().toString();
        for (String run : List.of(foreign, gone)) {
            putPointer(seed, VarroaCacheSupport.pointerText(a, run, tarball, size, 2));
            fixture.setLastSuccessful("acme/app", VarroaCacheFixture.runIdOf(seed));
            WorkflowRun r = fixture.build(j, app, Result.SUCCESS);
            j.assertLogContains("varroa.cache[deps]: skipped own job app: producer is another job", r);
            j.assertLogContains("varroa.cache[deps]: miss", r);
        }
        putPointer(seed, VarroaCacheSupport.pointerText(a, VarroaCacheFixture.runIdOf(seed), tarball, size, 2));
        fixture.setLastSuccessful("acme/app", VarroaCacheFixture.runIdOf(seed));
        fixture.answerOnce("status", VarroaCacheFixture.CROSS_TENANT);
        WorkflowRun denied = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: skipped own job app: producer is another job", denied);
    }

    @Test
    public void aTarballThatIsGoneIsSkippedAndAMissSavesANewOne() throws Exception {
        WorkflowJob app = job("app", "");
        WorkflowRun seed = fixture.build(j, app, Result.SUCCESS);
        String tarball = tarballOf(seed);
        Files.delete(seed.getArtifactsDir().toPath().resolve(tarball));
        WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: skipped own job app: tarball is gone", run);
        j.assertLogContains("varroa.cache[deps]: miss", run);
        j.assertLogContains("varroa.cache[deps]: saved", run);
        assertEquals(2, VarroaCacheFixture.cacheArtifacts(run).size());
    }

    @Test
    public void aLongerAShorterAndAStalledTarballAreSkipped() throws Exception {
        VarroaCacheNode.readMillis = 1000;
        WorkflowJob app = job("app", "");
        WorkflowRun seed = fixture.build(j, app, Result.SUCCESS);
        String seedRun = VarroaCacheFixture.runIdOf(seed);
        String tarball = tarballOf(seed);
        Map<String, String> reasons = new LinkedHashMap<>();
        reasons.put("longer", "copy failed");
        reasons.put("shorter", "size differs");
        reasons.put("stall", "copy failed");
        for (Map.Entry<String, String> e : reasons.entrySet()) {
            fixture.blobMode(tarball, e.getKey());
            fixture.setLastSuccessful("acme/app", seedRun);
            WorkflowRun run = fixture.build(j, app, Result.SUCCESS);
            j.assertLogContains("varroa.cache[deps]: skipped own job app: " + e.getValue(), run);
            j.assertLogContains("varroa.cache[deps]: miss", run);
        }
        VarroaCacheFixture.assertNoStagingLeft(new File(j.jenkins.getWorkspaceFor(app).getRemote()));
    }

    // ---- faults ----

    @Test
    public void anUnavailableAnswerAtEachCallTurnsTheCacheOff() throws Exception {
        fixture.build(j, job("main", ""), Result.SUCCESS);
        WorkflowJob own = job("own", "");
        String seedRun = VarroaCacheFixture.runIdOf(fixture.build(j, own, Result.SUCCESS));
        own.setDefinition(new CpsFlowDefinition(script(", fallbackBranches: ['main']"), true));

        List<Object[]> cases = List.of(
                new Object[] {"last_successful", (Predicate<JSONObject>) b -> "own".equals(b.optString("job_path")),
                    VarroaCacheFixture.UNAVAILABLE, "UNAVAILABLE"},
                new Object[] {"artifact_url", (Predicate<JSONObject>) b -> b.optString("path").endsWith(".ref"),
                    VarroaCacheFixture.UNAVAILABLE, "UNAVAILABLE"},
                new Object[] {"status", (Predicate<JSONObject>) b -> true, VarroaCacheFixture.UNAVAILABLE,
                    "UNAVAILABLE"},
                new Object[] {"artifact_url", (Predicate<JSONObject>) b -> b.optString("path").endsWith(".tar"),
                    VarroaCacheFixture.UNAVAILABLE, "UNAVAILABLE"},
                new Object[] {"status", (Predicate<JSONObject>) b -> true, VarroaCacheFixture.NOT_READY,
                    "NOT_READY"});
        for (Object[] c : cases) {
            @SuppressWarnings("unchecked")
            Predicate<JSONObject> when = (Predicate<JSONObject>) c[1];
            fixture.setLastSuccessful("acme/own", seedRun);
            fixture.answerOnce((String) c[0], when, (String) c[2]);
            fixture.calls.clear();
            WorkflowRun run = fixture.build(j, own, Result.SUCCESS);
            j.assertLogContains("varroa.cache[deps]: off: lookup not available: " + c[3], run);
            j.assertLogContains("BODY hit=false source=null", run);
            assertFalse(c[0] + " " + fixture.calls, fixture.calls.contains("last_successful acme/main"));
            assertNoCacheArtifact(run);
        }
    }

    @Test
    public void anAbortInARecorderCallStopsTheBuild() throws Exception {
        WorkflowJob app = job("app", "");
        CountDownLatch entered = fixture.hold("last_successful", null);
        WorkflowRun run = VarroaCacheFixture.start(app, UUID.randomUUID().toString());
        assertTrue("the lookup reaches the recorder", entered.await(60, TimeUnit.SECONDS));
        run.getExecutor().interrupt(Result.ABORTED);
        j.waitForCompletion(run);
        fixture.release();
        j.assertBuildStatus(Result.ABORTED, run);
        j.assertLogNotContains("BODY hit", run);
        j.assertLogNotContains("varroa.cache[deps]: off", run);
        assertNoCacheArtifact(run);
    }

    // ---- arguments and the directory check ----

    @Test
    public void eachArgumentErrorFailsBeforeTheBody() throws Exception {
        Map<String, String> cases = new LinkedHashMap<>();
        cases.put("name: 'deps', key: 'k', pathz: ['.npm']", "varroa.cache: unknown argument pathz");
        cases.put("name: 'deps', key: 'k', paths: '.npm'", "varroa.cache: paths must be a list of text");
        cases.put("name: 'deps', key: 'k', paths: ['.npm'], maxSizeMb: '10'",
                "varroa.cache: maxSizeMb must be an integer");
        cases.put("name: 'deps', key: 'k', paths: ['~/.gradle']", "varroa.cache: the path '~/.gradle' is not valid");
        cases.put("name: 'deps', key: 'k', paths: ['/var/cache']", "varroa.cache: the path '/var/cache' is not valid");
        cases.put("name: 'deps', key: 'k', paths: ['../other']", "varroa.cache: the path '../other' is not valid");
        cases.put("name: 'deps', key: 'k', paths: ['.']", "varroa.cache: the path '.' is not valid");
        cases.put("name: 'my cache', key: 'k', paths: ['.npm']", "varroa.cache: name must match");
        cases.put("name: 'deps', key: '', paths: ['.npm']", "varroa.cache: key must have");
        cases.put("name: 'deps', key: 'k', paths: ['.npm'], compression: 'zstd'",
                "varroa.cache: compression must be none or gzip");
        int i = 0;
        for (Map.Entry<String, String> e : cases.entrySet()) {
            WorkflowJob p = VarroaCacheFixture.job(acme, "args-" + i++, NODE
                    + "  varroa.cache(" + e.getKey() + ") { echo 'BODY-RAN' }\n}\n");
            WorkflowRun run = fixture.build(j, p, Result.FAILURE);
            j.assertLogContains(e.getValue(), run);
            j.assertLogNotContains("BODY-RAN", run);
        }
        assertTrue(fixture.calls.isEmpty());
    }

    @Test
    public void aCallAsTheFirstStepOfANodeWorks() throws Exception {
        WorkflowJob p = VarroaCacheFixture.job(acme, "first", NODE
                + "  varroa.cache(name: 'deps', key: 'k', paths: ['out']) { writeFile file: 'out/a.txt', text: 'a' }\n"
                + "}\n");
        assertFalse(new File(j.jenkins.getWorkspaceFor(p).getRemote()).exists());
        WorkflowRun run = fixture.build(j, p, Result.SUCCESS);
        j.assertLogContains("varroa.cache[deps]: miss", run);
        j.assertLogContains("varroa.cache[deps]: saved", run);
    }

    @Test
    public void aCallInADirThatDoesNotExistYetRestoresBelowItAndStagesBesideTheWorkspace() throws Exception {
        WorkflowJob app = VarroaCacheFixture.job(acme, "app", NODE
                + "  deleteDir()\n"
                + "  dir('app') {\n"
                + "    varroa.cache(name: 'deps', key: 'k', paths: ['out']) { c ->\n"
                + "      echo \"BODY hit=${c.hit} found=${fileExists('out/a.txt')}\"\n"
                + "      writeFile file: 'out/a.txt', text: 'a'\n"
                + "    }\n"
                + "  }\n"
                + "}\n");
        fixture.build(j, app, Result.SUCCESS);
        File ws = new File(j.jenkins.getWorkspaceFor(app).getRemote());
        CountDownLatch entered = fixture.hold("last_successful", null);
        String runId = UUID.randomUUID().toString();
        WorkflowRun run = VarroaCacheFixture.start(app, runId);
        assertTrue("the lookup starts", entered.await(60, TimeUnit.SECONDS));
        String[] staged = new File(ws.getPath() + "@tmp").list((d, n) -> n.startsWith("varroa-cache-"));
        assertTrue("a staging directory is below the temporary directory of the workspace",
                staged != null && staged.length == 1);
        fixture.release();
        j.waitForCompletion(run);
        j.assertBuildStatusSuccess(run);
        fixture.record(run, runId);
        j.assertLogContains("varroa.cache[deps]: hit from own job app build #1", run);
        j.assertLogContains("BODY hit=true found=true", run);
        assertTrue(new File(ws, "app/out/a.txt").isFile());
        VarroaCacheFixture.assertNoStagingLeft(ws);
    }

    @Test
    public void eachRefusalOfTheDirectoryCheckFailsBeforeTheBody() throws Exception {
        File elsewhere = tmp.newFolder("elsewhere");
        WorkflowJob outsideJob = VarroaCacheFixture.job(acme, "outside", NODE
                + "  dir('" + elsewhere.getPath() + "') {\n"
                + "    varroa.cache(name: 'deps', key: 'k', paths: ['out']) { echo 'BODY-RAN' }\n"
                + "  }\n}\n");
        WorkflowJob tmpJob = VarroaCacheFixture.job(acme, "tmpdir", NODE
                + "  dir('app@tmp') {\n"
                + "    varroa.cache(name: 'deps', key: 'k', paths: ['out']) { echo 'BODY-RAN' }\n"
                + "  }\n}\n");
        WorkflowJob linkJob = VarroaCacheFixture.job(acme, "linked", NODE
                + "  dir('out') {\n"
                + "    varroa.cache(name: 'deps', key: 'k', paths: ['x']) { echo 'BODY-RAN' }\n"
                + "  }\n}\n");
        Path linkWs = new File(j.jenkins.getWorkspaceFor(linkJob).getRemote()).toPath();
        Files.createDirectories(linkWs);
        Files.createSymbolicLink(linkWs.resolve("out"), elsewhere.toPath());
        for (WorkflowJob p : List.of(outsideJob, tmpJob, linkJob)) {
            WorkflowRun run = fixture.build(j, p, Result.FAILURE);
            j.assertLogContains("varroa.cache: the current directory is not in the workspace", run);
            j.assertLogNotContains("BODY-RAN", run);
        }
        assertTrue(fixture.calls.isEmpty());
        String[] left = elsewhere.list();
        assertEquals(0, left == null ? 0 : left.length);
    }
}
