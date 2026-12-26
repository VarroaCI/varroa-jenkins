package org.jenkinsci.plugins.varroamiteauth.secrets;

import groovy.json.JsonSlurper;

import hudson.Extension;
import hudson.init.InitMilestone;
import hudson.init.Initializer;
import hudson.model.AsyncPeriodicWork;
import hudson.model.Computer;
import hudson.model.TaskListener;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.util.Timer;

import org.jenkinsci.plugins.varroamiteauth.MiteLoopbackClient;
import org.jenkinsci.plugins.varroamiteauth.VarroaRunRecorder;

/**
 * The credentials that the tenants of this cell declare. Each lookup of a credential reads this
 * list from the memory, and it never waits for the mite.
 *
 * <p>The list has no role, no path, and no host. A read sends the id, and the mite finds the rest.
 */
public final class SecretsDeclarations {

    private static final Logger LOGGER = Logger.getLogger(SecretsDeclarations.class.getName());

    /** The most time that the start of Jenkins waits for the first list. */
    static final long START_WAIT_MILLIS = 2_000L;
    /** The time between two questions until the mite has a list. */
    static final long RETRY_MILLIS = 2_000L;
    /** The time between two questions after that. */
    static final long POLL_MILLIS = 30_000L;

    private static final SecretsDeclarations INSTANCE = new SecretsDeclarations();

    /** The declarations of each tenant. It changes only as a whole. */
    private volatile Map<String, List<Declaration>> byTenant = Map.of();

    private SecretsDeclarations() {
    }

    public static SecretsDeclarations get() {
        return INSTANCE;
    }

    /**
     * One credential that a tenant declares. {@code username} is the literal of the declaration, or
     * empty when the engine has the user name.
     */
    record Declaration(String id, String kind, String description, String filename, String username) {
    }

    /** The {@code use: pipeline} declarations of {@code tenant}. */
    List<Declaration> of(String tenant) {
        return byTenant.getOrDefault(tenant, List.of());
    }

    /** Whether a tenant of the cell declares a credential. */
    boolean isEmpty() {
        return byTenant.isEmpty();
    }

    /**
     * Gets the list from the mite. It answers true when the answer of the mite is in use: a list, or
     * the empty list of a feature that is off. Another answer keeps the previous list.
     *
     * <p>Only one question runs at a time, so an older answer never replaces a newer one.
     */
    public synchronized boolean refresh() {
        MiteLoopbackClient.Response answer = SecretsReader.get().declarations();
        if (answer.isTransportFailure()) {
            return false;
        }
        Map<String, List<Declaration>> next = null;
        if (answer.statusCode == 404) {
            next = Map.of();
        } else if (answer.statusCode == 200) {
            next = parse(answer.body);
        }
        if (next == null) {
            LOGGER.fine(() -> "SecretsDeclarations: the mite has no list (status " + answer.statusCode + ")");
            return false;
        }
        if (!next.equals(byTenant)) {
            next.values().forEach(list -> list.forEach(declaration -> EngineKinds.warnWithoutPlugin(declaration.kind())));
        }
        byTenant = next;
        return true;
    }

    /** Answers null for a body that is not a list, so the previous list stays. */
    private static Map<String, List<Declaration>> parse(String body) {
        try {
            Map<String, List<Declaration>> out = new LinkedHashMap<>();
            for (Object item : (List<?>) ((Map<?, ?>) new JsonSlurper().parseText(body)).get("tenants")) {
                Map<?, ?> tenant = (Map<?, ?>) item;
                List<Declaration> list = new ArrayList<>();
                for (Object entry : (List<?>) tenant.get("credentials")) {
                    Map<?, ?> c = (Map<?, ?>) entry;
                    // The mite sends no other use. A build must never see one.
                    if ("pipeline".equals(c.get("use"))) {
                        list.add(new Declaration(text(c, "id"), text(c, "kind"), text(c, "description"),
                                text(c, "filename"), text(c, "username")));
                    }
                }
                if (!list.isEmpty()) {
                    out.put(text(tenant, "tenant"), List.copyOf(list));
                }
            }
            return Map.copyOf(out);
        } catch (RuntimeException e) {
            LOGGER.log(Level.WARNING, "SecretsDeclarations: the list of the mite is not readable", e);
            return null;
        }
    }

    private static String text(Map<?, ?> map, String key) {
        Object value = map.get(key);
        return value == null ? "" : value.toString();
    }

    /** Gets the first list, so the first scan of a job finds its credential. */
    @Initializer(after = InitMilestone.EXTENSIONS_AUGMENTED, before = InitMilestone.JOB_LOADED)
    public static void loadBeforeJobs() {
        if (VarroaRunRecorder.isCellGateEnabled()) {
            INSTANCE.start(START_WAIT_MILLIS, SecretsDeclarations::later);
        }
    }

    private static void later(Runnable task) {
        Timer.get().schedule(() -> Computer.threadPoolForRemoting.submit(task), RETRY_MILLIS, TimeUnit.MILLISECONDS);
    }

    /** Runs a task after {@link #RETRY_MILLIS}. A test runs it at once. */
    interface Later {
        void run(Runnable task);
    }

    /** Asks one time and waits for at most {@code waitMillis}. It asks again until the mite has an answer. */
    void start(long waitMillis, Later later) {
        Future<?> first = Computer.threadPoolForRemoting.submit(() -> askUntilAnswer(later));
        try {
            first.get(waitMillis, TimeUnit.MILLISECONDS);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        } catch (TimeoutException | ExecutionException e) {
            LOGGER.log(Level.INFO, "SecretsDeclarations: the mite gave no list yet, so Jenkins starts without it");
        }
    }

    private void askUntilAnswer(Later later) {
        boolean answered = false;
        try {
            answered = refresh();
        } finally {
            if (!answered) {
                later.run(() -> askUntilAnswer(later));
            }
        }
    }

    /** Asks for the list every {@link #POLL_MILLIS} milliseconds, on a controller with the claim gate on. */
    @Extension
    public static final class Refresher extends AsyncPeriodicWork {

        public Refresher() {
            super("Varroa declared credentials refresh");
        }

        @Override
        public long getRecurrencePeriod() {
            return POLL_MILLIS;
        }

        @Override
        protected void execute(TaskListener listener) {
            if (VarroaRunRecorder.isCellGateEnabled()) {
                get().refresh();
            }
        }
    }

    /** Forgets the list, as the end of the process does. Package-private for testing. */
    void resetForTesting() {
        byTenant = Map.of();
    }
}
