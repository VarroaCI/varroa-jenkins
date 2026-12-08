package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertTrue;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.michelin.cio.hudson.plugins.rolestrategy.Role;
import com.michelin.cio.hudson.plugins.rolestrategy.RoleBasedAuthorizationStrategy;
import com.michelin.cio.hudson.plugins.rolestrategy.RoleMap;
import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import hudson.model.Computer;
import hudson.model.Item;
import hudson.model.Result;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.function.Predicate;
import java.util.regex.Pattern;

import net.sf.json.JSONObject;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jvnet.hudson.test.JenkinsRule;

/**
 * A fake recorder and a blob server for the build cache tests.
 *
 * <p>The recorder answers the three cross-tenant reads that the restore
 * step makes: the last successful run of a job, the status of a run, and
 * the URL of an artifact. A test records each finished build under the
 * run identifier of its intent action. The blob server serves the files
 * of the artifacts directory of a recorded build, so a URL stays valid
 * across a Jenkins restart over the same home.
 */
final class VarroaCacheFixture implements AutoCloseable {

    static final String TENANT = "acme";
    static final String LABEL = "varroa-tenant-acme";

    static final String UNAVAILABLE = "{\"code\":\"UNAVAILABLE\",\"error\":\"the recorder is down\"}";
    static final String NOT_FOUND = "{\"code\":\"NOT_FOUND\",\"error\":\"no such record\"}";
    static final String NOT_READY = "{\"reason_code\":\"NOT_READY\",\"message\":\"wait\"}";
    static final String CROSS_TENANT = "{\"reason_code\":\"CROSS_TENANT\",\"message\":\"no grant\"}";

    /** A recorded build: its job, its number, and its artifacts directory. */
    static final class RunRef {
        final String job;
        final int number;
        final File artifacts;

        RunRef(String job, int number, File artifacts) {
            this.job = job;
            this.number = number;
            this.artifacts = artifacts;
        }
    }

    /** One planned answer for one call. */
    private static final class Plan {
        final String kind;
        final Predicate<JSONObject> when;
        final String reply;
        final CountDownLatch entered;
        final CountDownLatch release;

        Plan(String kind, Predicate<JSONObject> when, String reply, CountDownLatch entered, CountDownLatch release) {
            this.kind = kind;
            this.when = when;
            this.reply = reply;
            this.entered = entered;
            this.release = release;
        }
    }

    private final HttpServer recorder;
    private final HttpServer blobs;
    private final Map<String, String> lastSuccessful = new ConcurrentHashMap<>();
    private final Map<String, RunRef> runs = new ConcurrentHashMap<>();
    private final List<Plan> plans = new CopyOnWriteArrayList<>();
    private final Map<String, String> blobModes = new ConcurrentHashMap<>();
    private final CountDownLatch stopped = new CountDownLatch(1);
    private final List<CountDownLatch> releases = new CopyOnWriteArrayList<>();

    /** Each call as {@code <kind> <job_path or run_id> <path>}, in arrival order. */
    final List<String> calls = new CopyOnWriteArrayList<>();

    VarroaCacheFixture(Path tokenDir) throws IOException {
        recorder = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        recorder.createContext("/v1/cross-tenant/status", this::answer);
        recorder.createContext("/v1/cross-tenant/artifact", this::answer);
        recorder.setExecutor(Executors.newCachedThreadPool());
        recorder.start();
        blobs = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        blobs.createContext("/blob/", this::blob);
        blobs.setExecutor(Executors.newCachedThreadPool());
        blobs.start();
        Path token = tokenDir.resolve("cache-fixture-token");
        Files.writeString(token, "test-token");
        VarroaCrossTenantOps.setClientForTesting(new MiteLoopbackClient(
                "http://127.0.0.1:" + recorder.getAddress().getPort(),
                new LoopbackTokenFile(token, System::currentTimeMillis),
                Duration.ofSeconds(1), Duration.ofSeconds(30)));
    }

    @Override
    public void close() {
        stopped.countDown();
        release();
        recorder.stop(0);
        blobs.stop(0);
        VarroaCrossTenantOps.setClientForTesting(null);
    }

    // ---- set up ----

    /** Makes the tenant folder, hosts the tenant, and labels the built-in node for it. */
    static Folder tenantOnBuiltIn(JenkinsRule j) throws Exception {
        Folder f = j.jenkins.createProject(Folder.class, TENANT);
        hostTenantOnBuiltIn(j);
        // The build runs as the tenant service identity. Only this realm
        // answers it, so the steps see the items of the tenant.
        j.jenkins.setSecurityRealm(new VarroaSecurityRealm());
        j.jenkins.setLabelString(LABEL);
        j.jenkins.save();
        return f;
    }

    /**
     * Installs the role-strategy document of {@link VarroaTenantResolverTest#hostTenants}
     * for the tenant, plus a global role that lets an authenticated identity
     * build on the built-in node. The built-in node checks the global
     * permission, not an agent role.
     */
    static void hostTenantOnBuiltIn(JenkinsRule j) {
        RoleMap itemRoles = new RoleMap(new TreeMap<>());
        Role tenantRole = new Role("varroa:tenant:" + TENANT, Pattern.compile("^" + TENANT + "($|/.*)$"),
                Set.of(Item.READ, Item.CONFIGURE), "tenant role");
        itemRoles.addRole(tenantRole);
        itemRoles.assignRole(tenantRole, "ROLE:varroa:tenant:" + TENANT);
        RoleMap agentRoles = new RoleMap(new TreeMap<>());
        Role anyAgent = new Role("test-fixture-any-agent", Pattern.compile(".*"), Set.of(Computer.BUILD),
                "fixture role: any authenticated identity may use any agent");
        agentRoles.addRole(anyAgent);
        agentRoles.assignRole(anyAgent, "authenticated");
        RoleMap globalRoles = new RoleMap(new TreeMap<>());
        Role build = new Role("test-fixture-build", Pattern.compile(".*"), Set.of(Computer.BUILD),
                "fixture role: any authenticated identity may build on the built-in node");
        globalRoles.addRole(build);
        globalRoles.assignRole(build, "authenticated");
        j.jenkins.setAuthorizationStrategy(new RoleBasedAuthorizationStrategy(Map.of(
                RoleBasedAuthorizationStrategy.GLOBAL, globalRoles,
                RoleBasedAuthorizationStrategy.PROJECT, itemRoles,
                RoleBasedAuthorizationStrategy.SLAVE, agentRoles)));
    }

    static WorkflowJob job(Folder parent, String name, String script) throws Exception {
        WorkflowJob p = parent.createProject(WorkflowJob.class, name);
        p.setDefinition(new CpsFlowDefinition(script, true));
        return p;
    }

    // ---- builds ----

    /** Starts a build with an intent action that holds a new run identifier. */
    static WorkflowRun start(WorkflowJob job, String runId) throws Exception {
        return (WorkflowRun) job.scheduleBuild2(0,
                new VarroaIntentAction(runId, "", null, System.currentTimeMillis())).waitForStart();
    }

    /** Runs a build to its end, checks its result, and records it under its run identifier. */
    WorkflowRun build(JenkinsRule j, WorkflowJob job, Result expected) throws Exception {
        String runId = UUID.randomUUID().toString();
        WorkflowRun run = start(job, runId);
        j.waitForCompletion(run);
        j.assertBuildStatus(expected, run);
        record(run, runId);
        return run;
    }

    /** Records a finished build. A successful build becomes the last successful run of its job. */
    void record(WorkflowRun run, String runId) {
        runs.put(runId, new RunRef(run.getParent().getFullName(), run.getNumber(), run.getArtifactsDir()));
        if (run.getResult() == Result.SUCCESS) {
            lastSuccessful.put(run.getParent().getFullName(), runId);
        }
    }

    /** Records a run of a job with no build, so a status read names that job. */
    void recordForeign(String runId, String job, File artifacts) {
        runs.put(runId, new RunRef(job, 1, artifacts));
    }

    void forget(String runId) {
        runs.remove(runId);
    }

    static String runIdOf(WorkflowRun run) {
        return VarroaCacheSteps.runId(run);
    }

    /** Writes an artifact file into a recorded build. */
    static void putArtifact(WorkflowRun run, String path, byte[] content) throws IOException {
        Path f = run.getArtifactsDir().toPath().resolve(path);
        Files.createDirectories(f.getParent());
        Files.write(f, content);
    }

    static byte[] readArtifact(WorkflowRun run, String path) throws IOException {
        return Files.readAllBytes(run.getArtifactsDir().toPath().resolve(path));
    }

    /** The relative paths of the artifacts of a run below {@code .varroa-cache/}. */
    static List<String> cacheArtifacts(WorkflowRun run) throws IOException {
        List<String> out = new ArrayList<>();
        Path root = run.getArtifactsDir().toPath();
        Path cache = root.resolve(".varroa-cache");
        if (!Files.exists(cache)) {
            return out;
        }
        try (var s = Files.walk(cache)) {
            s.filter(Files::isRegularFile).forEach(p -> out.add(root.relativize(p).toString().replace('\\', '/')));
        }
        out.sort(null);
        return out;
    }

    // ---- planned answers ----

    /** Answers the next call of {@code kind} that {@code when} matches with {@code reply}, one time. */
    void answerOnce(String kind, Predicate<JSONObject> when, String reply) {
        plans.add(new Plan(kind, when, reply, null, null));
    }

    void answerOnce(String kind, String reply) {
        answerOnce(kind, b -> true, reply);
    }

    /**
     * Holds the next call of {@code kind} until {@link #release} or the end of
     * the fixture, then answers {@code reply}, or the normal answer for a
     * {@code null} reply. Returns the latch that the call counts down when it
     * arrives.
     */
    CountDownLatch hold(String kind, String reply) {
        CountDownLatch entered = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        releases.add(release);
        plans.add(new Plan(kind, b -> true, reply, entered, release));
        return entered;
    }

    /** Ends each held call. */
    void release() {
        for (CountDownLatch r : releases) {
            r.countDown();
        }
    }

    /** Sets how the blob server sends one path: {@code longer}, {@code shorter}, or {@code stall}. */
    void blobMode(String path, String mode) {
        blobModes.put(path, mode);
    }

    void setLastSuccessful(String job, String runId) {
        lastSuccessful.put(job, runId);
    }

    String lastOf(String job) {
        return lastSuccessful.get(job);
    }

    // ---- servers ----

    private void answer(HttpExchange ex) throws IOException {
        ByteArrayOutputStream buf = new ByteArrayOutputStream();
        ex.getRequestBody().transferTo(buf);
        JSONObject req = JSONObject.fromObject(buf.toString(StandardCharsets.UTF_8));
        String kind = req.optString("kind");
        calls.add(kind + " " + (req.has("job_path") ? req.optString("target_tenant") + "/" + req.optString("job_path")
                : req.optString("run_id")) + (req.has("path") ? " " + req.optString("path") : ""));
        for (Plan p : plans) {
            if (p.kind.equals(kind) && p.when.test(req)) {
                plans.remove(p);
                if (p.entered != null) {
                    p.entered.countDown();
                    try {
                        p.release.await(120, TimeUnit.SECONDS);
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                    }
                }
                respond(ex, p.reply != null ? p.reply : reply(kind, req));
                return;
            }
        }
        respond(ex, reply(kind, req));
    }

    private String reply(String kind, JSONObject req) {
        switch (kind) {
            case "last_successful": {
                String job = req.optString("target_tenant") + "/" + req.optString("job_path");
                String runId = lastSuccessful.getOrDefault(job, "");
                JSONObject r = new JSONObject();
                r.put("run_id", runId);
                RunRef ref = runs.get(runId);
                if (ref != null) {
                    r.put("build_number", ref.number);
                }
                return r.toString();
            }
            case "status": {
                RunRef ref = runs.get(req.optString("run_id"));
                if (ref == null) {
                    return NOT_FOUND;
                }
                JSONObject r = new JSONObject();
                r.put("run_id", req.optString("run_id"));
                r.put("job_path", ref.job);
                r.put("build_number", ref.number);
                r.put("state", "completed");
                return r.toString();
            }
            case "artifact_url": {
                String runId = req.optString("run_id");
                String path = req.optString("path");
                RunRef ref = runs.get(runId);
                if (ref == null || !new File(ref.artifacts, path).isFile()) {
                    return NOT_FOUND;
                }
                JSONObject r = new JSONObject();
                r.put("url", "http://127.0.0.1:" + blobs.getAddress().getPort() + "/blob/" + runId + "/" + path);
                r.put("expires_at", "2030-01-01T00:00:00Z");
                return r.toString();
            }
            default:
                return "{\"code\":\"INVALID\",\"error\":\"unknown kind\"}";
        }
    }

    private void blob(HttpExchange ex) throws IOException {
        String rest = ex.getRequestURI().getPath().substring("/blob/".length());
        int slash = rest.indexOf('/');
        RunRef ref = slash < 0 ? null : runs.get(rest.substring(0, slash));
        String path = slash < 0 ? "" : rest.substring(slash + 1);
        File f = ref == null ? null : new File(ref.artifacts, path);
        if (f == null || !f.isFile()) {
            ex.sendResponseHeaders(404, -1);
            ex.close();
            return;
        }
        byte[] body = Files.readAllBytes(f.toPath());
        String mode = blobModes.getOrDefault(path, "");
        if ("stall".equals(mode)) {
            try {
                stopped.await(60, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
            ex.close();
            return;
        }
        if ("longer".equals(mode)) {
            byte[] longer = new byte[body.length + 10];
            System.arraycopy(body, 0, longer, 0, body.length);
            body = longer;
        } else if ("shorter".equals(mode)) {
            byte[] shorter = new byte[Math.max(0, body.length - 512)];
            System.arraycopy(body, 0, shorter, 0, shorter.length);
            body = shorter;
        }
        ex.sendResponseHeaders(200, body.length);
        try (OutputStream os = ex.getResponseBody()) {
            os.write(body);
        }
        ex.close();
    }

    private static void respond(HttpExchange ex, String json) throws IOException {
        byte[] resp = json.getBytes(StandardCharsets.UTF_8);
        ex.getResponseHeaders().set("Content-Type", "application/json");
        ex.sendResponseHeaders(200, resp.length);
        try (OutputStream os = ex.getResponseBody()) {
            os.write(resp);
        }
        ex.close();
    }

    // ---- checks ----

    static void assertNoStagingLeft(File workspace) throws Exception {
        File tmp = new File(workspace.getPath() + "@tmp");
        long deadline = System.currentTimeMillis() + 10_000;
        while (true) {
            String[] left = tmp.list((d, n) -> n.startsWith("varroa-cache-"));
            if (left == null || left.length == 0) {
                return;
            }
            assertTrue("a staging directory stays below " + tmp + ": " + String.join(",", left),
                    System.currentTimeMillis() < deadline);
            Thread.sleep(100);
        }
    }

    static String text(InputStream in) throws IOException {
        return new String(in.readAllBytes(), StandardCharsets.UTF_8);
    }
}
