package org.jenkinsci.plugins.varroamiteauth;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import hudson.model.Action;
import hudson.model.Job;
import hudson.model.Queue;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.Base64;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.function.Function;
import java.util.function.IntFunction;
import java.util.regex.Pattern;

import jenkins.model.Jenkins;

import net.sf.json.JSONArray;
import net.sf.json.JSONObject;
import net.sf.json.util.JSONUtils;

import com.michelin.cio.hudson.plugins.rolestrategy.Role;
import com.michelin.cio.hudson.plugins.rolestrategy.RoleBasedAuthorizationStrategy;
import com.michelin.cio.hudson.plugins.rolestrategy.RoleMap;
import com.synopsys.arc.jenkins.plugins.rolestrategy.RoleType;

import org.jvnet.hudson.test.JenkinsRule;

/**
 * Stub mite loopback listener: it serves the routes of the mite, and it
 * records every request with its headers and its bytes.
 *
 * <p>Each route answers from its own settable responder, so one test can
 * drive a claim veto and a forward reply in one run. The secrets routes
 * answer from the values that a test gives to {@link #putSecret}.
 *
 * <p>The class is public, and it holds the package-private test hooks
 * that the tests of the package {@code secrets} need.
 */
public final class StubLoopback {

    /** One recorded request: its path and its body. */
    public static final class Recorded {
        public final String path;
        public final String body;
        public final Map<String, String> headers;
        public final byte[] bytes;

        Recorded(HttpExchange exchange, byte[] bytes) {
            this.path = exchange.getHttpContext().getPath();
            this.body = new String(bytes, StandardCharsets.UTF_8);
            this.bytes = bytes;
            Map<String, String> all = new TreeMap<>(String.CASE_INSENSITIVE_ORDER);
            exchange.getRequestHeaders().forEach((name, values) -> all.put(name, values.get(0)));
            this.headers = all;
        }
    }

    /** One canned reply: a status code and a body. */
    public static final class Reply {
        final int status;
        final String body;

        public Reply(int status, String body) {
            this.status = status;
            this.body = body;
        }
    }

    static final String HOMES_PATH = "/v1/homes";
    static final String CLAIM_PATH = "/v1/claim";
    static final String FORWARD_PATH = "/v1/cross-tenant/build";
    public static final String RUN_STATE_PATH = "/v1/run-state";
    public static final String EVENTS_PATH = "/v1/events";
    public static final String LOG_PATH = "/v1/log";
    public static final String SECRETS_READ_PATH = "/v1/secrets/read";
    public static final String DECLARATIONS_PATH = "/v1/secrets/declarations";

    private static final List<String> TASK_PATHS = List.of(MiteLoopbackClient.TASK_START_PATH,
            MiteLoopbackClient.TASK_STATUS_PATH, MiteLoopbackClient.TASK_CANCEL_PATH);

    public final List<Recorded> requests = new CopyOnWriteArrayList<>();

    private final AtomicInteger claimCalls = new AtomicInteger();
    private final AtomicInteger markCalls = new AtomicInteger();
    private final AtomicInteger forwardCalls = new AtomicInteger();

    private volatile String homesBody = "{\"entries\":[]}";
    private volatile IntFunction<Reply> claimResponder =
            n -> new Reply(200, "{\"decision\":\"granted\",\"run_id\":\"run-1\",\"build_number\":1}");
    private volatile IntFunction<Reply> forwardResponder = n -> new Reply(200, "{\"state\":\"pending\"}");

    /** The values of the engine, by path and field. */
    private final Map<String, Map<String, String>> secrets = new ConcurrentHashMap<>();
    /** The declarations of the tenants, by {@code tenant/id}. */
    private final Map<String, Declared> declared = new java.util.concurrent.ConcurrentSkipListMap<>();
    /** The answer for every list of the declarations in place of the list, or null. */
    private volatile Reply declarationsReply;
    /** The answer of every read in place of the values, or null. */
    private volatile Reply secretsReply;
    /** The answer of every post of events in place of the acknowledgements, or null. */
    private volatile Reply eventsReply;
    /** The phase that the gateway does not know, or null. */
    private volatile String refusedPhase;
    /** The phase of each event that the gateway answered with {@code REJECTED}. */
    final List<String> refusals = new CopyOnWriteArrayList<>();

    /** The reason that the gateway refuses each run-state push with, or null. */
    private volatile String refusedRunState;

    /** The answer of the three task routes. A mite with the feature off serves none of them. */
    private volatile Function<JSONObject, Reply> taskResponder = body -> new Reply(404, "404 page not found\n");

    private HttpServer server;
    private ExecutorService pool;
    private BuildEventDispatcher dispatcher;

    public void start() throws IOException {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext(HOMES_PATH, exchange -> answer(exchange, new Reply(200, homesBody)));
        server.createContext(CLAIM_PATH, this::answerClaim);
        server.createContext(FORWARD_PATH, exchange -> answer(exchange, forwardResponder.apply(forwardCalls.incrementAndGet())));
        server.createContext(RUN_STATE_PATH, exchange -> {
            String refused = refusedRunState;
            if (refused != null) {
                exchange.getResponseHeaders().set("X-Varroa-State-Reason", refused);
            }
            answer(exchange, new Reply(refused != null ? 503 : 202, ""));
        });
        server.createContext(LOG_PATH, exchange -> answer(exchange, new Reply(202, "")));
        server.createContext(EVENTS_PATH, this::answerEvents);
        for (String route : TASK_PATHS) {
            server.createContext(route, this::answerTask);
        }
        server.createContext(SECRETS_READ_PATH, this::answerSecretsRead);
        server.createContext(DECLARATIONS_PATH, exchange -> {
            Reply reply = declarationsReply;
            answer(exchange, reply != null ? reply : new Reply(200, declarationsList()));
        });
        // The client opens many connections at the same time.
        pool = Executors.newCachedThreadPool(r -> {
            Thread t = new Thread(r, "stub-loopback");
            t.setDaemon(true);
            return t;
        });
        server.setExecutor(pool);
        server.start();
    }

    public void stop() {
        if (server != null) {
            server.stop(0);
            pool.shutdownNow();
        }
    }

    public String baseUrl() {
        return "http://127.0.0.1:" + server.getAddress().getPort();
    }

    void setHomesBody(String body) {
        homesBody = body;
    }

    public void setClaimResponder(IntFunction<Reply> responder) {
        claimResponder = responder;
    }

    void setForwardResponder(IntFunction<Reply> responder) {
        forwardResponder = responder;
    }

    /** Refuses each next run-state push with {@code reason}. */
    void refuseRunState(String reason) {
        refusedRunState = reason;
    }

    /** Answers each task request by its body. A null reply closes the connection with no answer. */
    void setTaskResponder(Function<JSONObject, Reply> responder) {
        taskResponder = responder;
    }

    private void answerTask(HttpExchange exchange) throws IOException {
        byte[] bytes = exchange.getRequestBody().readAllBytes();
        requests.add(new Recorded(exchange, bytes));
        Reply reply = taskResponder.apply(JSONObject.fromObject(new String(bytes, StandardCharsets.UTF_8)));
        if (reply == null) {
            exchange.close();
            return;
        }
        send(exchange, reply);
    }

    /** The count of claims. A start mark on the same route counts in {@link #markCallCount()}. */
    int claimCallCount() {
        return claimCalls.get();
    }

    /** The count of start marks, which the stub always grants. */
    int markCallCount() {
        return markCalls.get();
    }

    int forwardCallCount() {
        return forwardCalls.get();
    }

    /** Every recorded body for one path, oldest first. */
    public List<String> bodiesFor(String path) {
        return requests.stream().filter(r -> r.path.equals(path)).map(r -> r.body).toList();
    }

    /** A client pointed at this stub, with its bearer token in {@code tokenFile}. */
    public MiteLoopbackClient client(Path tokenFile) throws IOException {
        Files.writeString(tokenFile, "test-token");
        LoopbackTokenFile tf = new LoopbackTokenFile(tokenFile, System::currentTimeMillis);
        return new MiteLoopbackClient(baseUrl(), tf, Duration.ofSeconds(5));
    }

    public List<Recorded> requestsFor(String path) {
        return requests.stream().filter(r -> r.path.equals(path)).toList();
    }

    // ---- The secrets engine ----

    /** Gives the engine a value. The next read answers it. */
    public void putSecret(String path, String field, String value) {
        secrets.computeIfAbsent(path, p -> new ConcurrentHashMap<>()).put(field, value);
    }

    /** Every next read answers this refusal, with status 200, as the mite does. */
    public void refuseSecrets(String reason, String claim, String text, boolean retry) {
        JSONObject body = new JSONObject();
        body.put("reason", reason);
        body.put("claim", claim);
        body.put("text", text);
        body.put("retry", retry);
        secretsReply = new Reply(200, body.toString());
    }

    /** Every next read answers this reply. A null reply answers the values again. */
    public void setSecretsReply(Reply reply) {
        secretsReply = reply;
    }

    private void answerSecretsRead(HttpExchange exchange) throws IOException {
        byte[] bytes = exchange.getRequestBody().readAllBytes();
        requests.add(new Recorded(exchange, bytes));
        Reply reply = secretsReply;
        if (reply != null) {
            send(exchange, reply);
            return;
        }
        JSONObject body = JSONObject.fromObject(new String(bytes, StandardCharsets.UTF_8));
        if (body.has("credential")) {
            send(exchange, new Reply(200, readDeclared(body)));
            return;
        }
        StringBuilder values = new StringBuilder();
        for (Object item : JSONObject.fromObject(new String(bytes, StandardCharsets.UTF_8)).getJSONArray("refs")) {
            JSONObject ref = (JSONObject) item;
            String path = ref.getString("path");
            for (Object field : ref.getJSONArray("fields")) {
                String value = secrets.getOrDefault(path, Map.of()).get(String.valueOf(field));
                if (value == null) {
                    send(exchange, new Reply(200,
                            "{\"reason\":\"NotFound\",\"text\":\"The stub has no such value.\",\"retry\":false}"));
                    return;
                }
                values.append(values.length() == 0 ? "" : ",").append("{\"path\":").append(JSONUtils.quote(path))
                        .append(",\"field\":").append(JSONUtils.quote(String.valueOf(field)))
                        .append(",\"value\":\"")
                        .append(Base64.getEncoder().encodeToString(value.getBytes(StandardCharsets.UTF_8)))
                        .append("\"}");
            }
        }
        send(exchange, new Reply(200, "{\"values\":[" + values + "]}"));
    }

    // ---- The declarations ----

    /** One declaration, with its values. */
    public static final class Declared {
        private final String tenant;
        private final String id;
        private final String kind;
        private final Map<String, String> literals = new TreeMap<>();
        private final Map<String, byte[]> fields = new TreeMap<>();
        private Set<String> hosts = Set.of();

        private Declared(String tenant, String id, String kind) {
            this.tenant = tenant;
            this.id = id;
            this.kind = kind;
        }

        /** A part of the list: {@code username}, {@code filename}, or {@code description}. */
        public Declared literal(String name, String value) {
            literals.put(name, value);
            return this;
        }

        /** A value of the engine. */
        public Declared field(String name, String value) {
            return field(name, value.getBytes(StandardCharsets.UTF_8));
        }

        public Declared field(String name, byte[] value) {
            fields.put(name, value);
            return this;
        }

        public Declared hosts(String... allowed) {
            hosts = Set.of(allowed);
            return this;
        }
    }

    /** Declares a credential of {@code tenant}. The next list has it. */
    public Declared declare(String tenant, String id, String kind) {
        Declared d = new Declared(tenant, id, kind);
        declared.put(tenant + "/" + id, d);
        return d;
    }

    /** Every next list answers this reply. A null reply answers the declarations again. */
    public void setDeclarationsReply(Reply reply) {
        declarationsReply = reply;
    }

    private String declarationsList() {
        Map<String, StringBuilder> tenants = new TreeMap<>();
        for (Declared d : declared.values()) {
            StringBuilder list = tenants.computeIfAbsent(d.tenant, t -> new StringBuilder());
            list.append(list.length() == 0 ? "" : ",").append("{\"id\":").append(JSONUtils.quote(d.id))
                    .append(",\"kind\":").append(JSONUtils.quote(d.kind)).append(",\"use\":\"pipeline\"");
            d.literals.forEach((name, value) -> list.append(",\"").append(name).append("\":").append(JSONUtils.quote(value)));
            list.append('}');
        }
        StringBuilder out = new StringBuilder();
        tenants.forEach((tenant, list) -> out.append(out.length() == 0 ? "" : ",").append("{\"tenant\":")
                .append(JSONUtils.quote(tenant)).append(",\"credentials\":[").append(list).append("]}"));
        return "{\"revision\":\"stub\",\"tenants\":[" + out + "]}";
    }

    /** Finds the declaration in the tenant of the item and checks its host, as the mite does. */
    private String readDeclared(JSONObject body) {
        String item = body.getString("item_path");
        String id = body.getString("credential");
        Declared d = declared.get((item + "/").split("/")[0] + "/" + id);
        if (d == null || body.has("engine") || body.has("role") || body.has("refs")) {
            return "{\"reason\":\"InvalidReference\",\"text\":\"The stub has no such declaration.\",\"retry\":false}";
        }
        String host = body.getString("host");
        boolean named = "run".equals(body.getString("lookup")) && body.getBoolean("names_run");
        if (!d.hosts.contains(host) && !(named && (host.isEmpty() || d.hosts.isEmpty()))) {
            return "{\"reason\":\"HostRefused\",\"text\":\"The declaration does not allow the host.\",\"retry\":false}";
        }
        StringBuilder values = new StringBuilder();
        d.fields.forEach((field, value) -> values.append(values.length() == 0 ? "" : ",").append("{\"field\":")
                .append(JSONUtils.quote(field)).append(",\"value\":\"")
                .append(Base64.getEncoder().encodeToString(value)).append("\"}"));
        return "{\"values\":[" + values + "]}";
    }

    /** Every next post of events answers this reply. A null reply stores the events again. */
    void setEventsReply(Reply reply) {
        eventsReply = reply;
    }

    /** Refuses each event of {@code phase}, as a gateway does that does not know the phase. */
    void refusePhase(String phase) {
        refusedPhase = phase;
    }

    /** Stores every event at once, except an event of the refused phase. */
    private void answerEvents(HttpExchange exchange) throws IOException {
        byte[] bytes = exchange.getRequestBody().readAllBytes();
        requests.add(new Recorded(exchange, bytes));
        Reply reply = eventsReply;
        if (reply != null) {
            send(exchange, reply);
            return;
        }
        JSONArray acks = new JSONArray();
        for (Object item : JSONArray.fromObject(new String(bytes, StandardCharsets.UTF_8))) {
            JSONObject ack = new JSONObject();
            ack.put("run_id", ((JSONObject) item).getString("run_id"));
            ack.put("event_seq", ((JSONObject) item).getLong("seq"));
            boolean refused = ((JSONObject) item).getString("phase").equals(refusedPhase);
            ack.put("status", refused ? "REJECTED" : "STORED");
            if (refused) {
                refusals.add(refusedPhase);
                ack.put("reason", "unknown phase");
            }
            acks.add(ack);
        }
        send(exchange, new Reply(202, acks.toString()));
    }

    // ---- The hooks for the tests of the package secrets ----

    /** Points the run-state push and the restart copy at this stub, on a controller that is a cell. */
    public void takeRunState() {
        RunStatePusher.setActivationUrlForTesting(baseUrl());
        RestartSourcePusher.setCellOverrideForTesting(true);
        VarroaRunRecorder.setGateOverrideForTesting("1");
    }

    /** Points the build events and the build logs at this stub also. */
    public void takeEventsAndLogs(Path tokenFile) throws IOException {
        VarroaLogStorageFactory.setActivationUrlForTesting(baseUrl() + LOG_PATH);
        dispatcher = new BuildEventDispatcher(BuildEventSink.get(), new RunSpool(), client(tokenFile), millis -> {
            try {
                Thread.sleep(Math.min(millis, 50L));
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        });
        dispatcher.start();
    }

    /** Claims {@code item} as the plugin does. The grant names {@code runId}. */
    public VarroaClaimQueue claim(Queue.Item item, Job<?, ?> job, String runId, Path tokenFile) throws IOException {
        setClaimResponder(n -> new Reply(200,
                "{\"decision\":\"granted\",\"run_id\":\"" + runId + "\",\"build_number\":1}"));
        VarroaClaimQueue queue = new VarroaClaimQueue(client(tokenFile), System::currentTimeMillis, (task, d) -> task.run());
        queue.offer(item, job);
        return queue;
    }

    /** Ends each hook. */
    public void release() {
        if (dispatcher != null) {
            dispatcher.stop();
            dispatcher = null;
        }
        VarroaLogStorageFactory.setActivationUrlForTesting(null);
        RunStatePusher.setActivationUrlForTesting(null);
        RestartSourcePusher.resetForTesting();
        VarroaRunRecorder.setGateOverrideForTesting(null);
        forgetProcess();
    }

    /** Removes what the process holds of its runs, because a second session of a test is one process with the first. */
    public static void forgetProcess() {
        RunStatePusher.resetForTesting();
        VarroaRunRecorder.resetStateForTesting();
        BuildEventSink.get().resetForTesting();
    }

    /** The action that names the run of a build. */
    public static Action runId(String runId) {
        return new VarroaIntentAction(runId, "", null, System.currentTimeMillis());
    }

    public static void hostTenants(JenkinsRule j, String... tenants) throws Exception {
        VarroaTenantResolverTest.hostTenants(j, tenants);
        RoleBasedAuthorizationStrategy roles = (RoleBasedAuthorizationStrategy) j.jenkins.getAuthorizationStrategy();
        RoleMap global = roles.getRoleMap(RoleType.Global);
        Role mite = new Role("test-fixture-mite", Pattern.compile(".*"), Set.of(Jenkins.ADMINISTER), "fixture role");
        global.addRole(mite);
        global.assignRole(mite, "ROLE:varroa:system-mite");
        Role build = new Role("test-fixture-build", Pattern.compile(".*"), Set.of(hudson.model.Computer.BUILD),
                "fixture role: a build can use the built-in node");
        global.addRole(build);
        global.assignRole(build, "authenticated");
        // Only this realm answers the service identity of the tenant.
        j.jenkins.setSecurityRealm(new VarroaSecurityRealm());
        j.jenkins.save();
    }

    /** Answers a claim from the claim responder, and grants a start mark. */
    private void answerClaim(HttpExchange exchange) throws IOException {
        byte[] bytes = exchange.getRequestBody().readAllBytes();
        String body = new String(bytes, StandardCharsets.UTF_8);
        Reply reply;
        if (body.contains("\"start_mark\":true")) {
            markCalls.incrementAndGet();
            reply = new Reply(200, "{\"decision\":\"granted\",\"run_id\":\"run-1\"}");
        } else {
            requests.add(new Recorded(exchange, bytes));
            reply = claimResponder.apply(claimCalls.incrementAndGet());
        }
        send(exchange, reply);
    }

    private void answer(HttpExchange exchange, Reply reply) throws IOException {
        byte[] requestBody = exchange.getRequestBody().readAllBytes();
        requests.add(new Recorded(exchange, requestBody));
        send(exchange, reply);
    }

    private static void send(HttpExchange exchange, Reply reply) throws IOException {
        byte[] resp = reply.body.getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().set("Content-Type", "application/json");
        exchange.sendResponseHeaders(reply.status, resp.length == 0 ? -1 : resp.length);
        if (resp.length > 0) {
            try (OutputStream os = exchange.getResponseBody()) {
                os.write(resp);
            }
        }
        exchange.close();
    }
}
