package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.sun.net.httpserver.HttpServer;

import hudson.model.FreeStyleProject;
import hudson.util.Secret;

import java.util.List;
import java.util.Map;
import java.util.TreeMap;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.varroamiteauth.MiteLoopbackClient;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.LoggerRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

public class SecretsReaderTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Rule
    public LoggerRule logs = new LoggerRule()
            .record("org.jenkinsci.plugins.varroamiteauth", java.util.logging.Level.ALL).capture(1000);

    private BuildFacts facts;

    @Before
    public void item() throws Exception {
        FreeStyleProject job = j.createFreeStyleProject("deploy");
        facts = BuildFacts.of(job);
    }

    private Map<String, Map<String, Secret>> read(Map<String, List<String>> fields) throws Exception {
        return SecretsReader.get().readDirect(facts, "main", "reader", fields);
    }

    private SecretsException refused() {
        return assertThrows(SecretsException.class, () -> read(Map.of("app/deploy", List.of("token"))));
    }

    @Test
    public void allValuesComeFromOneRead() throws Exception {
        engine.stub.putSecret("[a]", "null", "stub-odd-name");
        engine.stub.putSecret("ü\"\\", "f", "stub-ü");
        Map<String, List<String>> fields = new TreeMap<>(Map.of(
                "app/deploy", List.of("token", "key", "token"), "[a]", List.of("null"), "ü\"\\", List.of("f")));
        Map<String, Map<String, Secret>> got = read(fields);

        assertEquals(SecretsHarness.TOKEN, got.get("app/deploy").get("token").getPlainText());
        assertEquals(SecretsHarness.KEY, got.get("app/deploy").get("key").getPlainText());
        assertEquals("stub-odd-name", got.get("[a]").get("null").getPlainText());
        assertEquals("stub-ü", got.get("ü\"\\").get("f").getPlainText());
        assertEquals(1, engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size());
        JSONObject body = JSONObject.fromObject(engine.stub.bodiesFor(StubLoopback.SECRETS_READ_PATH).get(0));
        assertEquals("deploy", body.getString("item_path"));
        assertEquals("item", body.getString("lookup"));
        assertEquals("main", body.getString("engine"));
        assertEquals("reader", body.getString("role"));
    }

    @Test
    public void aRefusalHasTheReasonTheClaimAndTheText() {
        engine.stub.refuseSecrets("LoginRefused", "ref_type", "The engine refused the login.", false);
        SecretsException e = refused();
        assertEquals("LoginRefused", e.getReason());
        assertEquals("ref_type", e.getClaim());
        assertFalse(e.isRetry());
        assertEquals("The role reader got no secret. The engine refused the login. (LoginRefused)", e.getMessage());
    }

    @Test
    public void eachStatusHasAReason() {
        engine.stub.setSecretsReply(new StubLoopback.Reply(404, "x"));
        assertEquals("InvalidReference", refused().getReason());
        assertTrue(refused().getMessage().contains("The secrets engine is off for this controller."));
        engine.stub.setSecretsReply(new StubLoopback.Reply(400, "x"));
        assertEquals("InvalidReference", refused().getReason());
        engine.stub.setSecretsReply(new StubLoopback.Reply(503, "x"));
        assertEquals("IdentityUnavailable", refused().getReason());
        assertTrue(refused().isRetry());
        engine.stub.setSecretsReply(new StubLoopback.Reply(200, "{\"values\":[]}"));
        assertEquals("IdentityUnavailable", refused().getReason());
        engine.stub.setSecretsReply(new StubLoopback.Reply(200, "not json"));
        assertEquals("IdentityUnavailable", refused().getReason());
    }

    @Test
    public void aMiteThatIsGoneIsARetry() throws Exception {
        HttpServer closed = HttpServer.create(new java.net.InetSocketAddress("127.0.0.1", 0), 0);
        closed.start();
        closed.stop(0);
        engine.stub.stop();
        SecretsException e = refused();
        assertEquals("IdentityUnavailable", e.getReason());
        assertTrue(e.isRetry());
        assertFalse("no address is in the text", e.getMessage().contains("127.0.0.1"));
    }

    @Test
    public void eachLimitRefusesBeforeACall() {
        Map<String, List<String>> paths = new TreeMap<>();
        for (int i = 0; i <= SecretsReader.MAX_PATHS; i++) {
            paths.put("p" + i, List.of("f"));
        }
        assertLimit("32 different paths", paths);
        assertLimit("256 fields", Map.of("p", java.util.Collections.nCopies(257, "f")));
        assertLimit("64 KiB", Map.of("p".repeat(1024), java.util.Collections.nCopies(64, "f")));
        assertTrue(engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).isEmpty());
    }

    private void assertLimit(String text, Map<String, List<String>> fields) {
        IllegalArgumentException e = assertThrows(IllegalArgumentException.class, () -> read(fields));
        assertTrue(e.getMessage(), e.getMessage().contains(text));
    }

    @Test
    public void noLogLineHasTheBodyOrTheAnswer() throws Exception {
        read(Map.of("app/deploy", List.of("token", "key")));
        engine.stub.setSecretsReply(new StubLoopback.Reply(200, "{\"values\":[{\"value\":\"" + SecretsHarness.TOKEN));
        refused();
        engine.stub.stop();
        refused();
        StoredValueSearch search = new StoredValueSearch(SecretsHarness.TOKEN, SecretsHarness.KEY);
        logs.getRecords().forEach(record -> {
            String line = record.getMessage() + java.util.Arrays.toString(record.getParameters()) + record.getThrown();
            assertFalse("a log line holds a value", search.isIn(line.getBytes(java.nio.charset.StandardCharsets.UTF_8)));
            assertFalse("a log line holds the request", line.contains("item_path"));
        });
    }

    @Test
    public void theClientOfTheSecretsRoutesWaitsLongerThanTheMite() throws Exception {
        java.lang.reflect.Field field = MiteLoopbackClient.class.getDeclaredField("readTimeout");
        field.setAccessible(true);
        assertEquals(java.time.Duration.ofSeconds(16), field.get(MiteLoopbackClient.forSecrets()));
    }
}
