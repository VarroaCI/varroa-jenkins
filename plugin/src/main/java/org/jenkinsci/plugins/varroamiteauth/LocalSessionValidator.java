package org.jenkinsci.plugins.varroamiteauth;

import groovy.json.JsonSlurper;

import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.function.LongSupplier;
import java.util.logging.Logger;

/**
 * Checks a local account session with the BFF that issued it.
 *
 * <p>The realm verifies the token offline first. This class then sends the
 * token as a bearer header to {@code GET <issuer>/api/v1/auth/session}. The
 * BFF checks the session as on each of its own requests and answers the
 * present groups of the account. A deleted account, an account created again
 * with another UID, and a session without a UID get 401.</p>
 *
 * <p>An accepted session is cached for 30 seconds and a 401 for 10 seconds,
 * keyed on the SHA-256 of the token. Any other answer, a 200 that does not
 * match the session, a timeout, or a transport error is a failed check. A
 * failed check refuses the session and is cached for 5 seconds. So after a
 * failed check, the requests of that token do not wait on the BFF for 5
 * seconds. A local session gets no Jenkins identity while the BFF does not
 * answer. The cache uses a monotonic clock, so a wall clock step does not
 * extend an answer.</p>
 */
public class LocalSessionValidator {

    private static final Logger LOGGER = Logger.getLogger(LocalSessionValidator.class.getName());

    /** The BFF route below the issuer URL. */
    static final String CHECK_PATH = "/api/v1/auth/session";
    static final long POSITIVE_TTL_MILLIS = 30_000;
    static final long NEGATIVE_TTL_MILLIS = 10_000;
    static final long FAILURE_TTL_MILLIS = 5_000;
    private static final long WARN_INTERVAL_MILLIS = 60_000;
    static final int MAX_CACHE_SIZE = 10_000;
    private static final Duration TIMEOUT = Duration.ofSeconds(3);

    private final String checkURL;
    private final LongSupplier clock;
    private final ConcurrentHashMap<String, Entry> cache = new ConcurrentHashMap<>();
    private volatile HttpClient httpClient;
    private volatile long nextWarnMillis = Long.MIN_VALUE;

    /** A cached answer. A null groups list is a refused session. */
    private static final class Entry {
        final List<String> groups;
        final long expiresAtMillis;

        Entry(List<String> groups, long expiresAtMillis) {
            this.groups = groups;
            this.expiresAtMillis = expiresAtMillis;
        }
    }

    /**
     * @param issuer the local issuer URL; trailing slashes are removed
     */
    public LocalSessionValidator(String issuer) {
        this(issuer, () -> System.nanoTime() / 1_000_000L);
    }

    // Package-private constructor for tests that move the clock. The clock
    // must be monotonic: it gives milliseconds from any fixed origin.
    LocalSessionValidator(String issuer, LongSupplier clock) {
        String base = issuer == null ? "" : issuer;
        while (base.endsWith("/")) {
            base = base.substring(0, base.length() - 1);
        }
        this.checkURL = base + CHECK_PATH;
        this.clock = clock;
    }

    /** @return the URL of the BFF session check. */
    String getCheckURL() {
        return checkURL;
    }

    /**
     * Returns the present groups of a local session, or {@code null} when the
     * BFF refuses the session or does not answer.
     *
     * @param token   the session token that the realm verified offline
     * @param subject the {@code sub} claim of that token
     */
    public List<String> presentGroups(String token, String subject) {
        if (token == null || token.isEmpty() || subject == null || subject.isEmpty()) {
            return null;
        }
        String key = sha256(token);
        long now = clock.getAsLong();
        Entry entry = cache.get(key);
        if (entry != null && now < entry.expiresAtMillis) {
            return entry.groups;
        }
        try {
            HttpRequest request = HttpRequest.newBuilder()
                    .uri(URI.create(checkURL))
                    .header("Authorization", "Bearer " + token)
                    .header("Accept", "application/json")
                    .timeout(TIMEOUT)
                    .GET()
                    .build();
            HttpResponse<String> response = client().send(request, HttpResponse.BodyHandlers.ofString());
            if (response.statusCode() == 401) {
                remember(key, null, now + NEGATIVE_TTL_MILLIS);
                return null;
            }
            if (response.statusCode() != 200) {
                return failed(key, "the BFF answered " + response.statusCode());
            }
            List<String> groups = parseGroups(response.body(), subject);
            if (groups == null) {
                return failed(key, "the BFF answer does not match the session");
            }
            remember(key, groups, now + POSITIVE_TTL_MILLIS);
            return groups;
        } catch (InterruptedException e) {
            // An interrupt stops this thread only, so it is not cached.
            Thread.currentThread().interrupt();
            logThrottled("the check was interrupted");
            return null;
        } catch (Exception e) {
            // The message can name the URL. It never holds the token.
            return failed(key, "the check failed: " + e.getClass().getSimpleName());
        }
    }

    /**
     * Records a failed check as a refusal for {@link #FAILURE_TTL_MILLIS}.
     * The time starts when the check ends, because a timeout can take the
     * full request time. Returns null.
     */
    private List<String> failed(String key, String message) {
        logThrottled(message);
        remember(key, null, clock.getAsLong() + FAILURE_TTL_MILLIS);
        return null;
    }

    /**
     * Reads the groups of a 200 answer. Returns null when the answer names
     * another subject or holds no groups list.
     */
    @SuppressWarnings("unchecked")
    static List<String> parseGroups(String body, String subject) {
        Object parsed;
        try {
            parsed = new JsonSlurper().parseText(body);
        } catch (Exception e) {
            return null;
        }
        if (!(parsed instanceof Map)) {
            return null;
        }
        Map<String, Object> answer = (Map<String, Object>) parsed;
        if (!subject.equals(answer.get("subject")) || !(answer.get("groups") instanceof List)) {
            return null;
        }
        List<String> groups = new ArrayList<>();
        for (Object g : (List<Object>) answer.get("groups")) {
            if (g instanceof String && !((String) g).isEmpty()) {
                groups.add((String) g);
            }
        }
        return Collections.unmodifiableList(groups);
    }

    private void remember(String key, List<String> groups, long expiresAtMillis) {
        if (cache.size() >= MAX_CACHE_SIZE) {
            long now = clock.getAsLong();
            cache.values().removeIf(e -> now >= e.expiresAtMillis);
            if (cache.size() >= MAX_CACHE_SIZE) {
                cache.clear();
            }
        }
        cache.put(key, new Entry(groups, expiresAtMillis));
    }

    private HttpClient client() {
        HttpClient c = httpClient;
        if (c == null) {
            synchronized (this) {
                c = httpClient;
                if (c == null) {
                    c = HttpClient.newBuilder().connectTimeout(TIMEOUT).build();
                    httpClient = c;
                }
            }
        }
        return c;
    }

    private void logThrottled(String message) {
        long now = clock.getAsLong();
        if (now >= nextWarnMillis) {
            nextWarnMillis = now + WARN_INTERVAL_MILLIS;
            LOGGER.warning("varroa-mite-auth: local session check: " + message
                    + "; a local session gets no identity until the BFF answers");
        }
    }

    private static String sha256(String token) {
        try {
            byte[] hash = MessageDigest.getInstance("SHA-256").digest(token.getBytes(StandardCharsets.UTF_8));
            StringBuilder hex = new StringBuilder(64);
            for (byte b : hash) {
                hex.append(String.format("%02x", b & 0xff));
            }
            return hex.toString();
        } catch (Exception e) {
            throw new IllegalStateException("SHA-256 not available", e);
        }
    }
}
