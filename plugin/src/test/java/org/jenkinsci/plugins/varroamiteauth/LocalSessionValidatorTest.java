package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.*;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/**
 * The local session check against a plain-HTTP stand-in for the BFF route
 * {@code GET /api/v1/auth/session}. A test clock moves the cache expiry.
 */
public class LocalSessionValidatorTest {

    private static final String TOKEN_A = "header.payload-a.signature";
    private static final String TOKEN_B = "header.payload-b.signature";

    private HttpServer server;
    private final AtomicInteger hits = new AtomicInteger();
    private final AtomicLong now = new AtomicLong(1_000_000);
    private volatile int status = 200;
    private volatile String body = answer("alex", "devs");
    private volatile String lastAuthorization;
    private volatile String lastMethod;
    private volatile boolean hang;
    private final CountDownLatch release = new CountDownLatch(1);

    private static String answer(String subject, String... groups) {
        StringBuilder sb = new StringBuilder("{\"subject\":\"" + subject + "\",\"groups\":[");
        for (int i = 0; i < groups.length; i++) {
            if (i > 0) sb.append(',');
            sb.append('"').append(groups[i]).append('"');
        }
        return sb.append("]}").toString();
    }

    @Before
    public void startServer() throws Exception {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/api/v1/auth/session", this::handle);
        // A hanging exchange must not hold the only server thread.
        server.setExecutor(Executors.newCachedThreadPool());
        server.start();
    }

    @After
    public void stopServer() {
        release.countDown();
        if (server != null) {
            server.stop(0);
        }
    }

    private void handle(HttpExchange exchange) throws java.io.IOException {
        hits.incrementAndGet();
        lastAuthorization = exchange.getRequestHeaders().getFirst("Authorization");
        lastMethod = exchange.getRequestMethod();
        if (hang) {
            try {
                release.await(10, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        }
        if (status >= 300 && status < 400) {
            exchange.getResponseHeaders().set("Location", "/api/v1/auth/session");
        }
        byte[] out = status == 200 ? body.getBytes(StandardCharsets.UTF_8) : new byte[0];
        exchange.getResponseHeaders().set("Content-Type", "application/json");
        exchange.sendResponseHeaders(status, out.length == 0 ? -1 : out.length);
        if (out.length > 0) {
            try (OutputStream os = exchange.getResponseBody()) {
                os.write(out);
            }
        }
        exchange.close();
    }

    private LocalSessionValidator newValidator() {
        return new LocalSessionValidator("http://127.0.0.1:" + server.getAddress().getPort() + "/", now::get);
    }

    @Test
    public void checkURLIsBelowTheIssuer() {
        assertEquals("https://varroa.example/api/v1/auth/session",
                new LocalSessionValidator("https://varroa.example//").getCheckURL());
    }

    @Test
    public void acceptedSessionAnswersThePresentGroupsAndIsCached() {
        LocalSessionValidator v = newValidator();
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals("GET", lastMethod);
        assertEquals("Bearer " + TOKEN_A, lastAuthorization);

        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals("the second check inside the cache time sends no request", 1, hits.get());
    }

    @Test
    public void groupChangeAppliesAfterThirtySeconds() {
        LocalSessionValidator v = newValidator();
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));

        body = answer("alex", "ops");
        now.addAndGet(LocalSessionValidator.POSITIVE_TTL_MILLIS - 1);
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(1, hits.get());

        now.addAndGet(1);
        assertEquals(List.of("ops"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(2, hits.get());
    }

    @Test
    public void deletedAccountIsRefusedAfterThirtySeconds() {
        LocalSessionValidator v = newValidator();
        assertNotNull(v.presentGroups(TOKEN_A, "alex"));

        status = 401;
        now.addAndGet(LocalSessionValidator.POSITIVE_TTL_MILLIS);
        assertNull(v.presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void refusalIsCachedForTenSeconds() {
        status = 401;
        LocalSessionValidator v = newValidator();
        assertNull(v.presentGroups(TOKEN_A, "alex"));

        status = 200;
        now.addAndGet(LocalSessionValidator.NEGATIVE_TTL_MILLIS - 1);
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        assertEquals(1, hits.get());

        now.addAndGet(1);
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(2, hits.get());
    }

    @Test
    public void failedCheckIsCachedForFiveSeconds() {
        status = 503;
        LocalSessionValidator v = newValidator();
        assertNull(v.presentGroups(TOKEN_A, "alex"));

        status = 200;
        now.addAndGet(LocalSessionValidator.FAILURE_TTL_MILLIS - 1);
        assertNull("a failed check refuses from the cache", v.presentGroups(TOKEN_A, "alex"));
        assertEquals(1, hits.get());

        now.addAndGet(1);
        assertEquals("after 5 seconds the BFF is asked again",
                List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(2, hits.get());
    }

    @Test
    public void timeoutIsCachedAsAFailedCheck() {
        hang = true;
        LocalSessionValidator v = newValidator();
        assertNull("a timeout refuses the session", v.presentGroups(TOKEN_A, "alex"));
        assertEquals(1, hits.get());

        long start = System.nanoTime();
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        long waitedMillis = (System.nanoTime() - start) / 1_000_000L;
        assertEquals("the second check sends no request", 1, hits.get());
        assertTrue("the second check does not wait: " + waitedMillis + " ms", waitedMillis < 1_000);
    }

    @Test
    public void redirectAnswerRefusesAndIsNotFollowed() {
        status = 302;
        LocalSessionValidator v = newValidator();
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        assertEquals("the client does not follow the redirect", 1, hits.get());
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        assertEquals("a redirect is a failed check", 1, hits.get());
    }

    @Test
    public void defaultClockCachesAnAnswer() {
        LocalSessionValidator v = new LocalSessionValidator(
                "http://127.0.0.1:" + server.getAddress().getPort());
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        assertEquals(1, hits.get());
    }

    @Test
    public void unreachableBffRefusesTheSession() {
        LocalSessionValidator v = newValidator();
        server.stop(0);
        server = null;
        assertNull(v.presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void unreachableBffServesTheCachedAnswerUntilItExpires() {
        LocalSessionValidator v = newValidator();
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        server.stop(0);
        server = null;

        now.addAndGet(LocalSessionValidator.POSITIVE_TTL_MILLIS - 1);
        assertEquals(List.of("devs"), v.presentGroups(TOKEN_A, "alex"));
        now.addAndGet(1);
        assertNull("after the cache time the session needs the BFF", v.presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void answerForAnotherSubjectIsRefused() {
        body = answer("bob", "admins");
        LocalSessionValidator v = newValidator();
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        assertNull(v.presentGroups(TOKEN_A, "alex"));
        assertEquals("a mismatched answer is a failed check", 1, hits.get());
    }

    @Test
    public void answerWithoutGroupsIsRefused() {
        body = "{\"subject\":\"alex\"}";
        assertNull(newValidator().presentGroups(TOKEN_A, "alex"));
        body = "not json";
        assertNull(newValidator().presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void answerWithNullGroupsIsRefused() {
        body = "{\"subject\":\"alex\",\"groups\":null}";
        assertNull(newValidator().presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void emptyGroupsListIsAValidAnswer() {
        body = answer("alex");
        assertEquals(List.of(), newValidator().presentGroups(TOKEN_A, "alex"));
    }

    @Test
    public void eachTokenHasItsOwnCacheEntry() {
        LocalSessionValidator v = newValidator();
        v.presentGroups(TOKEN_A, "alex");
        v.presentGroups(TOKEN_B, "alex");
        assertEquals(2, hits.get());
        assertEquals("Bearer " + TOKEN_B, lastAuthorization);
    }

    @Test
    public void missingTokenOrSubjectSendsNoRequest() {
        LocalSessionValidator v = newValidator();
        assertNull(v.presentGroups(null, "alex"));
        assertNull(v.presentGroups("", "alex"));
        assertNull(v.presentGroups(TOKEN_A, null));
        assertEquals(0, hits.get());
    }
}
