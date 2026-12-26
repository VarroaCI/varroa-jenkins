package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.CredentialsScope;
import com.cloudbees.plugins.credentials.SystemCredentialsProvider;

import com.thoughtworks.xstream.io.xml.PrettyPrintWriter;

import hudson.util.Secret;
import hudson.util.XStream2;

import java.io.ByteArrayOutputStream;
import java.io.ObjectOutputStream;
import java.io.StringWriter;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.UUID;

import org.jenkinsci.plugins.plaincredentials.impl.StringCredentialsImpl;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

public class RunStateSearchTest {

    private static final String NOT_STORED = "Varroa does not store the state of this build.";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private static RunStateSearch.Table table(String... values) {
        List<Secret> secrets = new ArrayList<>();
        for (String value : values) {
            secrets.add(Secret.fromString(value));
        }
        return new RunStateSearch.Table(secrets);
    }

    private static byte[] serialized(Object value) throws Exception {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        try (ObjectOutputStream objects = new ObjectOutputStream(out)) {
            objects.writeObject(value);
        }
        return out.toByteArray();
    }

    @Test
    public void findsEachForm() throws Exception {
        for (String value : List.of("stub-value", "stub \uD83D\uDE00 ü value", "stub<&>\"'\r\nvalue", "stub\tä\nline",
                "stub\u007f\u0085\u0001\u0378value")) {
            RunStateSearch.Table table = table(value);
            assertTrue("a Java text", table.isIn(serialized(new ArrayList<>(List.of("x", value + "y")))));
            assertTrue("bytes", table.isIn(serialized(value.getBytes(StandardCharsets.UTF_8))));
            assertTrue("characters", table.isIn(serialized(value.toCharArray())));
            assertTrue("XML", table.isIn(new XStream2().toXML(List.of("a" + value)).getBytes(StandardCharsets.UTF_8)));
            assertFalse("another value", table.isIn(serialized("another text")));
            assertFalse("no content", table.isIn(new byte[0]));
        }
        StringWriter attribute = new StringWriter();
        PrettyPrintWriter writer = new PrettyPrintWriter(attribute, PrettyPrintWriter.XML_1_1);
        writer.startNode("a");
        writer.addAttribute("b", "stub\tan\nattribute");
        writer.endNode();
        writer.flush();
        assertTrue("an XML attribute", table("stub\tan\nattribute").isIn(attribute.toString().getBytes(StandardCharsets.UTF_8)));
        // The XML writer refuses this text, and the other forms still find it.
        assertTrue(table("stub\u0000value").isIn(serialized("stub\u0000value")));
        assertTrue("white space at the ends does not count", table("\n stub-value\n").isIn(serialized("stub-value")));
        assertFalse("a short value is not searched", table("7 chars").isIn(serialized("7 chars")));
        byte[] atTheEnd = "0123stub-value".getBytes(StandardCharsets.UTF_8);
        assertTrue(table("stub-value").isIn(atTheEnd));
        assertFalse("a cut copy is not found", table("stub-value!").isIn(atTheEnd));
    }

    /**
     * The real time is near 60 ms on a free machine. The test takes the best of ten runs, because a
     * busy runner can stop each one, and the limit of the design is the bound.
     */
    @Test
    public void manyValuesInALargeFileAreFast() {
        String[] values = new String[200];
        for (int i = 0; i < values.length; i++) {
            values[i] = UUID.randomUUID() + "-stub-" + i;
        }
        RunStateSearch.Table table = table(values);
        byte[] content = new byte[64 * 1024 * 1024];
        new Random(1).nextBytes(content);
        long best = Long.MAX_VALUE;
        for (int i = 0; i < 10; i++) {
            long start = System.nanoTime();
            assertFalse(table.isIn(content));
            best = Math.min(best, System.nanoTime() - start);
        }
        System.out.println("search time of 200 values in 64 MiB: " + best / 1_000_000 + " ms");
        assertTrue("the best time is " + best / 1_000_000 + " ms", best < 200_000_000L);
    }

    @Test
    public void aBuildWithNoValueNeedsNoSearch() throws Exception {
        WorkflowRun run = SecretsHarness.start(j, "input 'go'");
        SecretsHarness.awaitInput(run);
        assertNull(RunStateSearch.snapshot(run));
        EngineReference reference = new EngineReference.Read("main", "reader",
                Map.of("app/deploy", List.of("token"))).reference("app/deploy", "token");
        EngineValues.add(run, reference, Secret.fromString("short"));
        assertNull("a short value is not searched", RunStateSearch.snapshot(run));
        EngineValues.add(run, reference, Secret.fromString(SecretsHarness.TOKEN));
        assertTrue(RunStateSearch.snapshot(run).test(serialized(SecretsHarness.TOKEN)));
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
    }

    private void assertDropped(WorkflowRun run) throws Exception {
        SecretsHarness.await("a drop", () -> !engine.drops().isEmpty());
        j.waitForMessage(NOT_STORED, run);
        assertTrue(run.getAction(VarroaSecretsMark.class).isStopped());
    }

    private void assertNoValueInTheRequests() {
        StoredValueSearch search = new StoredValueSearch(SecretsHarness.TOKEN, SecretsHarness.KEY);
        for (StubLoopback.Recorded request : engine.stub.requestsFor(StubLoopback.RUN_STATE_PATH)) {
            assertFalse(request.headers.toString(), search.isIn(request.bytes));
        }
    }

    @Test
    public void copiedValueStopsThePush() throws Exception {
        engine.stub.takeRunState();
        WorkflowRun run = SecretsHarness.startAtInput(j, "def copy = [a: \"x${env.TOKEN}\"]", "echo \"kept ${copy.a.length()}\"");
        assertDropped(run);
        int chunks = engine.stateChunks().size();
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        Thread.sleep(3_000L);
        assertEquals("nothing goes out after the drop", chunks, engine.stateChunks().size());
        assertEquals(1, engine.drops().size());
        assertNoValueInTheRequests();
    }

    @Test
    public void cleanBuildIsStored() throws Exception {
        engine.stub.takeRunState();
        WorkflowRun run = SecretsHarness.startAtInput(j, "echo env.TOKEN", "echo env.KEY");
        SecretsHarness.await("the program is stored", () -> engine.stateChunks().stream()
                .anyMatch(r -> r.headers.get("X-Varroa-Relpath").endsWith("program.dat")));
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        assertTrue(engine.drops().isEmpty());
        assertFalse(run.getAction(VarroaSecretsMark.class).isStopped());
        j.assertLogNotContains(NOT_STORED, run);
        assertNoValueInTheRequests();
    }

    @Test
    public void kubernetesCredentialsChangeNothing() throws Exception {
        String value = "stub-" + UUID.randomUUID();
        SystemCredentialsProvider.getInstance().getCredentials().add(
                new StringCredentialsImpl(CredentialsScope.GLOBAL, "deploy-token", null, Secret.fromString(value)));
        engine.stub.takeRunState();
        WorkflowRun run = SecretsHarness.start(j,
                "withCredentials([string(credentialsId: 'deploy-token', variable: 'TOKEN')]) {\n"
                        + "  def copy = \"x${env.TOKEN}\"\n  input 'go'\n  echo \"kept ${copy.length()}\"\n}\n");
        SecretsHarness.awaitInput(run);
        SecretsHarness.await("the program is stored", () -> engine.stateChunks().stream()
                .anyMatch(r -> r.headers.get("X-Varroa-Relpath").endsWith("program.dat")));
        SecretsHarness.proceed(run);
        SecretsHarness.assertSuccess(j, run);
        assertTrue(engine.drops().isEmpty());
        assertNull(run.getAction(VarroaSecretsMark.class));
    }

    private static final String DECLARED = "pipeline {\n  agent none\n  stages {\n"
            + "    stage('one') { steps { script { varroa.withSecrets(role: 'reader', secrets: ["
            + "[path: 'app/deploy', field: 'token', env: 'TOKEN']]) { input 'go' } } } }\n"
            + "    stage('two') { steps { echo 'two' } }\n  }\n}\n";

    private List<StubLoopback.Recorded> copies() {
        return engine.stateChunks().stream().filter(r -> r.headers.containsKey("X-Varroa-Restart-Source")).toList();
    }

    @Test
    public void restartCopyIsSearched() throws Exception {
        engine.stub.takeRunState();
        WorkflowJob job = SecretsHarness.job(j, DECLARED);
        WorkflowRun clean = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).waitForStart();
        SecretsHarness.proceed(clean);
        SecretsHarness.assertSuccess(j, clean);
        SecretsHarness.await("a clean build has a restart copy", () -> !copies().isEmpty());
        Thread.sleep(2_000L);
        engine.stub.requests.clear();

        // The run state does not have the directory of the libraries, and the restart copy has it.
        WorkflowRun copied = (WorkflowRun) job.scheduleBuild2(0,
                StubLoopback.runId("01990000-0000-7000-8000-00000000000b")).waitForStart();
        SecretsHarness.awaitInput(copied);
        Path libs = Files.createDirectories(copied.getRootDir().toPath().resolve("libs/stub"));
        Files.writeString(libs.resolve("copy.txt"), "x" + SecretsHarness.TOKEN);
        SecretsHarness.proceed(copied);
        SecretsHarness.assertSuccess(j, copied);
        Thread.sleep(3_000L);
        assertEquals("no part of the copy leaves the cell", List.of(), copies());
        SecretsHarness.await("a drop", () -> !engine.drops().isEmpty());
        assertEquals(1, engine.drops().size());
        assertTrue(copied.getAction(VarroaSecretsMark.class).isStopped());
        assertNoValueInTheRequests();
    }
}
