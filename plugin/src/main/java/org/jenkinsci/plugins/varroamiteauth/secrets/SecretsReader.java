package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.util.Secret;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Function;

import net.sf.json.JSONArray;
import net.sf.json.JSONException;
import net.sf.json.JSONObject;

import org.jenkinsci.plugins.varroamiteauth.MiteLoopbackClient;

/**
 * Reads values of the secrets engine through the mite of the cell. The mite signs in as the
 * build, and the engine decides each read.
 *
 * <p>No log line and no exception of this class holds the body of a request or of an answer.
 */
public final class SecretsReader {

    /** The limits of one read. The mite refuses a larger one. */
    static final int MAX_PATHS = 32;
    static final int MAX_FIELDS = 256;
    static final int MAX_NAME_BYTES = 64 * 1024;

    private static volatile MiteLoopbackClient clientOverride;

    private final MiteLoopbackClient client;

    private SecretsReader(MiteLoopbackClient client) {
        this.client = client;
    }

    private static final class Holder {
        static final SecretsReader INSTANCE = new SecretsReader(MiteLoopbackClient.forSecrets());
    }

    public static SecretsReader get() {
        MiteLoopbackClient override = clientOverride;
        return override != null ? new SecretsReader(override) : Holder.INSTANCE;
    }

    static void setClientForTesting(MiteLoopbackClient value) {
        clientOverride = value;
    }

    /**
     * Refuses a read that is over a limit of the mite. The text names the limit. A field that two
     * entries name counts one time for each entry, and a path counts one time for each field.
     */
    static void checkSize(Map<String, List<String>> fieldsByPath) {
        if (fieldsByPath.size() > MAX_PATHS) {
            throw new IllegalArgumentException("One read can name at most " + MAX_PATHS + " different paths.");
        }
        long fields = 0;
        long names = 0;
        for (Map.Entry<String, List<String>> e : fieldsByPath.entrySet()) {
            for (String field : e.getValue()) {
                fields++;
                names += e.getKey().getBytes(StandardCharsets.UTF_8).length + field.getBytes(StandardCharsets.UTF_8).length;
            }
        }
        if (fields > MAX_FIELDS) {
            throw new IllegalArgumentException("One read can name at most " + MAX_FIELDS + " fields.");
        }
        if (names > MAX_NAME_BYTES) {
            throw new IllegalArgumentException("The paths and the fields of one read can have at most 64 KiB."
                    + " A path counts one time for each of its fields.");
        }
    }

    /** Asks for the list of the declarations. The answer holds no secret. */
    MiteLoopbackClient.Response declarations() {
        return client.secretsDeclarations();
    }

    /** Who asks, for the text of a refusal. */
    static String role(String role) {
        return "The role " + role;
    }

    static String credential(String id) {
        return "The credential " + id;
    }

    /**
     * Reads each field of each path in one read. It answers all values, by path and field, or it
     * throws. The call waits for at most about 17 seconds, so the pipeline thread never makes it.
     */
    public Map<String, Map<String, Secret>> readDirect(BuildFacts by, String engine, String role,
            Map<String, List<String>> fieldsByPath) throws SecretsException, InterruptedException {
        checkSize(fieldsByPath);
        String body = ask(by, role(role), references(engine, role, fieldsByPath));
        return parse(role(role), body, given -> {
            // The mite gives the values in the order of the request, so the position names a value.
            Map<String, Map<String, Secret>> out = new LinkedHashMap<>();
            int next = 0;
            for (Map.Entry<String, List<String>> e : fieldsByPath.entrySet()) {
                Map<String, Secret> fields = out.computeIfAbsent(e.getKey(), path -> new LinkedHashMap<>());
                for (String field : e.getValue()) {
                    byte[] value = Base64.getDecoder().decode(given.getJSONObject(next++).getString("value"));
                    fields.put(field, Secret.fromString(new String(value, StandardCharsets.UTF_8)));
                }
            }
            return next == given.size() ? out : null;
        });
    }

    /**
     * Reads the declared credential {@code id}, for a lookup that names {@code host} or the empty
     * string. It answers each field of the credential as Base64 text, because a file can have bytes that
     * are no text.
     *
     * <p>{@code namesRun} says that the consumer gave its run to the lookup. It is false for a run that
     * {@link CallerRun} found, and the mite then keeps the host rule of a job.
     */
    Map<String, Secret> readDeclared(BuildFacts by, String id, String host, boolean namesRun)
            throws SecretsException, InterruptedException {
        StringBuilder what = new StringBuilder();
        member(what, "credential", id).append(',');
        member(what, "host", host).append(",\"names_run\":").append(namesRun);
        String body = ask(by, credential(id), what.toString());
        return parse(credential(id), body, given -> {
            Map<String, Secret> out = new LinkedHashMap<>();
            for (int i = 0; i < given.size(); i++) {
                String value = given.getJSONObject(i).getString("value");
                Base64.getDecoder().decode(value);
                out.put(given.getJSONObject(i).getString("field"), Secret.fromString(value));
            }
            return out;
        });
    }

    /** Sends one read and answers the body of its answer. {@code what} is the part that names the secret. */
    private String ask(BuildFacts by, String reader, String what) throws SecretsException, InterruptedException {
        if (BuildFacts.LOOKUP_RUN.equals(by.lookup) && by.runId.isEmpty()) {
            throw new SecretsException(reader, SecretsException.IDENTITY_REFUSED, "",
                    "Varroa did not start this build, so it has no identity.", false);
        }
        if (!by.sourceKnown) {
            throw new SecretsException(reader, SecretsException.IDENTITY_REFUSED, "",
                    "Varroa does not know the source of the script of this build. Start a new build.", false);
        }
        MiteLoopbackClient.Response answer = client.secretsRead(body(by, what));
        if (answer.interrupted) {
            throw new InterruptedException("the read of the secrets engine was interrupted");
        }
        if (answer.isTransportFailure()) {
            throw new SecretsException(reader, SecretsException.IDENTITY_UNAVAILABLE, "",
                    "The mite of this controller does not answer.", true);
        }
        switch (answer.statusCode) {
            case 200:
                return answer.body;
            case 404:
                throw new SecretsException(reader, SecretsException.INVALID_REFERENCE, "",
                        "The engine or the path is not in the configuration. The secrets engine is off for this controller.",
                        false);
            case 400:
            case 413:
                throw new SecretsException(reader, SecretsException.INVALID_REFERENCE, "",
                        "The mite refuses the request with the status " + answer.statusCode + ".", false);
            default:
                throw new SecretsException(reader, SecretsException.IDENTITY_UNAVAILABLE, "",
                        "The mite of this controller answers with the status " + answer.statusCode + ".", true);
        }
    }

    /** Reads the values of an answer, or throws its refusal. {@code read} answers null for a wrong count. */
    private static <T> T parse(String reader, String body, Function<JSONArray, T> read) throws SecretsException {
        try {
            JSONObject answer = JSONObject.fromObject(body);
            String reason = answer.optString("reason", "");
            if (!reason.isEmpty()) {
                throw new SecretsException(reader, reason, answer.optString("claim", ""), answer.optString("text", ""),
                        answer.optBoolean("retry", false));
            }
            T values = read.apply(answer.getJSONArray("values"));
            if (values != null) {
                return values;
            }
        } catch (JSONException | IllegalArgumentException | IndexOutOfBoundsException e) {
            // The exception can hold a part of the body, so it is not a cause.
        }
        throw new SecretsException(reader, SecretsException.IDENTITY_UNAVAILABLE, "",
                "The answer of the mite is not readable.", true);
    }

    private static String body(BuildFacts by, String what) {
        StringBuilder b = new StringBuilder("{");
        member(b, "item_path", by.itemPath).append(',');
        member(b, "run_id", by.runId).append(",\"build_number\":").append(by.buildNumber).append(',');
        member(b, "lookup", by.lookup).append(",\"finished\":").append(by.finished);
        b.append(",\"resumed\":").append(by.resumed).append(',');
        member(b, "job", by.job).append(',');
        member(b, "ref_type", by.refType).append(',');
        member(b, "ref", by.ref).append(',');
        member(b, "fork", by.fork).append(',');
        member(b, "repository", by.repository).append(',');
        member(b, "script", by.script).append(',');
        return b.append(what).append('}').toString();
    }

    private static String references(String engine, String role, Map<String, List<String>> fieldsByPath) {
        StringBuilder b = new StringBuilder();
        member(b, "engine", engine).append(',');
        member(b, "role", role).append(",\"refs\":[");
        String separator = "";
        for (Map.Entry<String, List<String>> e : fieldsByPath.entrySet()) {
            member(b.append(separator).append('{'), "path", e.getKey()).append(",\"fields\":[");
            String comma = "";
            for (String field : e.getValue()) {
                quote(b.append(comma), field);
                comma = ",";
            }
            b.append("]}");
            separator = ",";
        }
        return b.append(']').toString();
    }

    private static StringBuilder member(StringBuilder b, String name, String value) {
        return quote(b.append('"').append(name).append("\":"), value);
    }

    /**
     * Writes a JSON string. The JSON library of Jenkins reads a text such as {@code [a]} as a list,
     * and a branch or a path can have such a name.
     */
    static StringBuilder quote(StringBuilder b, String value) {
        b.append('"');
        for (int i = 0; i < value.length(); i++) {
            char c = value.charAt(i);
            if (c == '"' || c == '\\') {
                b.append('\\').append(c);
            } else if (c < 0x20 || Character.isSurrogate(c)) {
                b.append(String.format("\\u%04x", (int) c));
            } else {
                b.append(c);
            }
        }
        return b.append('"');
    }
}
