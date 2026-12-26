package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;

import hudson.model.Queue;
import hudson.model.Slave;
import hudson.slaves.DumbSlave;
import hudson.util.Secret;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.DirectoryStream;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.Base64;
import java.util.HexFormat;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;

import jenkins.branch.BranchProperty;
import jenkins.branch.BranchSource;
import jenkins.branch.DefaultBranchPropertyStrategy;
import jenkins.branch.NoTriggerBranchProperty;
import jenkins.plugins.git.GitSCMSource;
import jenkins.plugins.git.traits.BranchDiscoveryTrait;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.gitclient.GitHostKeyVerificationConfiguration;
import org.jenkinsci.plugins.gitclient.verifier.NoHostKeyVerificationStrategy;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Recorded;
import org.jenkinsci.plugins.varroamiteauth.VarroaClaimQueue;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.SimpleCommandLauncher;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

/**
 * Varroa stores no value of the secrets engine. Each test runs one build, and searches the cell and
 * each request to the mite.
 *
 * <p>With {@code -Dvarroa.record=true} it writes the requests to {@code recorded-build.jsonl}. The
 * Go test {@code TestNoSecretValueInTheStore} sends them through the gateway and the ingest, and
 * searches the store. No person edits this file.
 */
public class NoStoredValueTest {

    /** Generated stubs. {@code no_secret_value_test.go} has the same two texts. */
    private static final String TOKEN = "stub-guard-token <&>\"' \u00fc 5f1c0a7e93";
    private static final String KEY = "stub guard first line 77d0\nstub guard second line e2b9\n";

    private static final Path SOURCES = Path.of("src/main/java/org/jenkinsci/plugins/varroamiteauth");
    private static final Path RECORDED = Path.of(
            "src/test/resources/org/jenkinsci/plugins/varroamiteauth/secrets/recorded-build.jsonl");
    private static final int MAX_RECORDED_BYTES = 256 * 1024;

    /** A declarative build has a restart copy also. */
    private static final String SCRIPT = "pipeline {\n  agent none\n  stages {\n"
            + "    stage('deploy') { steps { script { varroa.withSecrets(role: 'reader', secrets: ["
            + "[path: 'app/deploy', field: 'token', env: 'TOKEN'], [path: 'app/deploy', field: 'key', env: 'KEY']]) {\n"
            + "      echo \"token ${env.TOKEN} key ${env.KEY}\"\n"
            + "      input 'go'\n"
            + "      echo \"token ${env.TOKEN} key ${env.KEY}\"\n"
            + "    } } } }\n"
            + "    stage('after') { steps { echo 'after' } }\n  }\n}\n";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Rule
    public GitStub git = new GitStub();

    @Rule
    public TemporaryFolder agentDisk = new TemporaryFolder(new File("/tmp"));

    private StoredValueSearch search = new StoredValueSearch(TOKEN, KEY);

    private void assertNoValue(String when) throws IOException {
        assertEquals(when + ", below the Jenkins home", List.of(), search.filesIn(j.jenkins.getRootDir().toPath()));
        for (Recorded request : engine.stub.requests) {
            assertFalse(when + ", in a request to " + request.path, search.isIn(request.bytes));
            assertFalse(when + ", in the headers of " + request.path,
                    search.isIn(request.headers.toString().getBytes(StandardCharsets.UTF_8)));
        }
    }

    private boolean sent(String path, String text) {
        return engine.stub.bodiesFor(path).stream().anyMatch(body -> body.contains(text));
    }

    @Test
    public void noValueOnTheCell() throws Exception {
        assertSearchFindsAPlant();
        engine.stub.putSecret("app/deploy", "token", TOKEN);
        engine.stub.putSecret("app/deploy", "key", KEY);
        engine.stub.takeRunState();
        engine.stub.takeEventsAndLogs(engine.tokenFile());

        searchBuild(SecretsHarness.job(j, SCRIPT), SecretsHarness.RUN_ID, "token **** key ****");
        if (Boolean.getBoolean("varroa.record")) {
            record("withSecrets");
        }
    }

    /** Runs one build of {@code job}, and searches while it waits in its block and after its end. */
    private void searchBuild(WorkflowJob job, String runId, String masked) throws Exception {
        // A quiet Jenkins keeps the build in the queue until its claim has an answer.
        j.jenkins.doQuietDown();
        job.scheduleBuild2(0, StubLoopback.runId(runId));
        Queue.Item item = j.jenkins.getQueue().getItem(job);
        VarroaClaimQueue claims = engine.stub.claim(item, job, runId, engine.tokenFile());
        SecretsHarness.await("a claim", () -> !engine.stub.requestsFor("/v1/claim").isEmpty());
        j.jenkins.doCancelQuietDown();
        SecretsHarness.await("the build starts", () -> job.getBuildByNumber(1) != null);
        WorkflowRun run = job.getBuildByNumber(1);

        SecretsHarness.awaitInput(run);
        SecretsHarness.await("the program is stored in the block", () -> engine.stateChunks().stream()
                .anyMatch(r -> r.headers.get("X-Varroa-Relpath").endsWith("program.dat")));
        SecretsHarness.await("the log is sent", () -> sent(StubLoopback.LOG_PATH, masked));
        assertNoValue("while the build waits in the block");

        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        SecretsHarness.await("the end is sent", () -> sent(StubLoopback.EVENTS_PATH, "COMPLETED"));
        if (job.getDefinition() instanceof CpsFlowDefinition d && d.getScript().startsWith("pipeline")) {
            SecretsHarness.await("the restart copy is sent", () -> engine.stateChunks().stream()
                    .anyMatch(r -> r.headers.containsKey("X-Varroa-Restart-Source")));
        }
        SecretsHarness.await("the log ends", () -> engine.stub.requestsFor(StubLoopback.LOG_PATH).stream()
                .anyMatch(r -> "true".equals(r.headers.get("X-Varroa-Final"))));
        Thread.sleep(2_000L);
        assertNoValue("after the end of the build");
        assertTrue("a clean build keeps its stored state", engine.drops().isEmpty());
        claims.shutdown();
    }

    private static final String EACH_KIND = "node {\n"
            + "  checkout([$class: 'GitSCM', branches: [[name: 'main']], userRemoteConfigs: [[url: '%s', credentialsId: 'a-key']]])\n"
            + "  withCredentials([usernamePassword(credentialsId: 'a-user', usernameVariable: 'NAME', passwordVariable: 'PASSWORD'),\n"
            + "      usernameColonPassword(credentialsId: 'a-user', variable: 'BOTH'),\n"
            + "      string(credentialsId: 'a-text', variable: 'TEXT'), file(credentialsId: 'a-file', variable: 'FILE'),\n"
            + "      certificate(credentialsId: 'a-cert', keystoreVariable: 'STORE', passwordVariable: 'STORE_PASSWORD'),\n"
            + "      sshUserPrivateKey(credentialsId: 'a-key', keyFileVariable: 'KEY_FILE')]) {\n"
            + "    echo \"token ${env.PASSWORD} both ${env.BOTH} text ${env.TEXT} store ${env.STORE_PASSWORD}\"\n"
            + "    input 'go'\n"
            + "    echo \"token ${env.PASSWORD} both ${env.BOTH} text ${env.TEXT} store ${env.STORE_PASSWORD}\"\n"
            + "  }\n}\n";

    /** A scan, a checkout with an SSH key, and a block with each kind of a declared credential. */
    @Test
    public void noValueAfterCredentialsId() throws Exception {
        git.startSsh();
        byte[] store = EngineCredentialsTest.keystore(TOKEN);
        search = new StoredValueSearch(TOKEN, KEY, GitStub.pem(git.key), git.password, "stub-git:" + TOKEN,
                Base64.getEncoder().encodeToString(store));
        assertSearchFindsAPlant();
        engine.stub.declare("alpha", "a-git", "usernamePassword").literal("username", GitStub.USER)
                .field("password", git.password).hosts(GitStub.HOST);
        engine.stub.declare("alpha", "a-key", "sshPrivateKey").literal("username", GitStub.USER)
                .field("privateKey", GitStub.pem(git.key)).hosts(GitStub.HOST);
        engine.stub.declare("alpha", "a-user", "usernamePassword").literal("username", GitStub.USER).field("password", TOKEN);
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", TOKEN);
        engine.stub.declare("alpha", "a-file", "secretFile").field("file", KEY);
        engine.stub.declare("alpha", "a-cert", "certificate").field("keystore", store).field("password", TOKEN);
        engine.refresh();
        GitHostKeyVerificationConfiguration.get().setSshHostKeyVerificationStrategy(new NoHostKeyVerificationStrategy());
        engine.stub.takeRunState();
        engine.stub.takeEventsAndLogs(engine.tokenFile());

        WorkflowJob job = SecretsHarness.job(j, String.format(EACH_KIND, git.sshUrl()));
        // A block writes the file of a credential to the disk of its agent, which is not a place of the cell.
        j.jenkins.setNumExecutors(0);
        // The saved program holds the environment of the agent, so it must have nothing of this machine.
        Path jar = agentDisk.getRoot().toPath().resolve("agent.jar");
        Files.write(jar, new Slave.JnlpJar("agent.jar").readFully());
        DumbSlave agent = new DumbSlave("agent", agentDisk.getRoot().getPath(), new SimpleCommandLauncher(
                "env -i PATH=/usr/bin:/bin " + System.getProperty("java.home") + "/bin/java -jar " + jar));
        agent.setLabelString("varroa-tenant-alpha");
        agent.setNumExecutors(1);
        j.jenkins.addNode(agent);
        j.waitOnline(agent);

        WorkflowMultiBranchProject scanned = ((Folder) job.getParent()).createProject(WorkflowMultiBranchProject.class, "app");
        GitSCMSource source = new GitSCMSource(git.url());
        source.setCredentialsId("a-git");
        source.setTraits(List.of(new BranchDiscoveryTrait()));
        BranchSource branches = new BranchSource(source);
        branches.setStrategy(new DefaultBranchPropertyStrategy(new BranchProperty[] {new NoTriggerBranchProperty()}));
        scanned.getSourcesList().add(branches);
        scanned.scheduleBuild2(0).getFuture().get();
        assertNotNull("the scan finds the branch", scanned.getItem("main"));
        assertNoValue("after the scan");

        searchBuild(job, "01990000-0000-7000-8000-00000000000b", "token **** both **** text **** store ****");
        assertTrue("the build uses the SSH key", git.sshLogins.get() > 0);
        assertSearchFindsAFile();
        if (Boolean.getBoolean("varroa.record")) {
            record("credentialsId");
        }
    }

    /** Each file of Jenkins with a plain or an encrypted value is a hit. */
    private void assertSearchFindsAFile() throws IOException {
        Path plants = Files.createDirectories(j.jenkins.getRootDir().toPath().resolve("jobs/alpha/jobs/plant/builds/1"));
        List<Path> planted = new ArrayList<>();
        for (String name : List.of("program.dat", "build.xml", "credentials.xml", "config.xml", "log")) {
            String text = name.endsWith(".xml") ? Secret.fromString(TOKEN).getEncryptedValue() : TOKEN;
            planted.add(Files.writeString(plants.resolve(name), "<a>" + text + "</a>"));
        }
        assertEquals(Set.copyOf(planted), Set.copyOf(search.filesIn(j.jenkins.getRootDir().toPath())));
    }

    /** A search that finds nothing proves something only when it can find each form. */
    private void assertSearchFindsAPlant() throws IOException {
        assertTrue(search.isIn(("x" + TOKEN + "y").getBytes(StandardCharsets.UTF_8)));
        assertTrue(search.isIn(TOKEN.getBytes(StandardCharsets.UTF_16BE)));
        assertTrue(search.isIn("stub guard second line e2b9".getBytes(StandardCharsets.UTF_8)));
        assertTrue(search.isIn(Base64.getEncoder().encode(TOKEN.getBytes(StandardCharsets.UTF_8))));
        assertTrue(search.isIn(("<a>" + Secret.fromString(KEY).getEncryptedValue() + "</a>").getBytes(StandardCharsets.UTF_8)));
        java.io.ByteArrayOutputStream zipped = new java.io.ByteArrayOutputStream();
        try (java.util.zip.GZIPOutputStream gzip = new java.util.zip.GZIPOutputStream(zipped)) {
            gzip.write(TOKEN.getBytes(StandardCharsets.UTF_8));
        }
        assertTrue(search.isIn(zipped.toByteArray()));
        assertFalse(search.isIn("stub-guard".getBytes(StandardCharsets.UTF_8)));
    }

    // ---- The recorded build ----

    private static String sha256(byte[] content) {
        try {
            return HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest(content));
        } catch (java.security.NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    /** The SHA-256 of each class that sends a request or writes a reference. */
    private static Map<String, String> sources() throws IOException {
        List<Path> files = new ArrayList<>();
        for (String name : List.of("MiteLoopbackClient", "RunStatePusher", "RestartSourcePusher", "VarroaClaimQueue")) {
            files.add(SOURCES.resolve(name + ".java"));
        }
        try (DirectoryStream<Path> dir = Files.newDirectoryStream(SOURCES.resolve("secrets"), "*.java")) {
            dir.forEach(files::add);
        }
        Map<String, String> sums = new TreeMap<>();
        for (Path file : files) {
            sums.put(SOURCES.relativize(file).toString().replace('\\', '/'), sha256(Files.readAllBytes(file)));
        }
        return sums;
    }

    /**
     * Writes the requests of one build. It keeps the other build only when the same classes made it, so
     * an old build never looks fresh.
     */
    private void record(String build) throws IOException {
        StringBuilder out = new StringBuilder();
        JSONObject first = new JSONObject();
        first.put("sources", JSONObject.fromObject(sources()));
        first.put("values", sha256((TOKEN + "\0" + KEY).getBytes(StandardCharsets.UTF_8)));
        out.append(first).append('\n');
        List<String> present = Files.exists(RECORDED) ? Files.readAllLines(RECORDED) : List.of();
        if (!present.isEmpty() && first.equals(JSONObject.fromObject(present.get(0)))) {
            present.stream().skip(1).filter(line -> !build.equals(JSONObject.fromObject(line).optString("build")))
                    .forEach(line -> out.append(line).append('\n'));
        }
        StoredValueSearch machine = new StoredValueSearch(System.getProperty("user.dir"));
        for (Recorded request : engine.stub.requests) {
            assertFalse("a request has a path of this machine: " + request.path, machine.isIn(request.bytes));
            JSONObject headers = new JSONObject();
            // The other headers name the client and the token of the loopback.
            request.headers.forEach((name, value) -> {
                if (name.toLowerCase(java.util.Locale.ROOT).startsWith("x-varroa-")) {
                    headers.put(name, value);
                }
            });
            JSONObject line = new JSONObject();
            line.put("build", build);
            line.put("route", request.path);
            line.put("headers", headers);
            line.put("body", Base64.getEncoder().encodeToString(request.bytes));
            out.append(line).append('\n');
        }
        byte[] content = out.toString().getBytes(StandardCharsets.UTF_8);
        assertFalse("the file holds a value", search.isIn(content));
        assertTrue("the file has " + content.length + " bytes", content.length <= MAX_RECORDED_BYTES);
        Files.createDirectories(RECORDED.getParent());
        Files.write(RECORDED, content);
    }
}
