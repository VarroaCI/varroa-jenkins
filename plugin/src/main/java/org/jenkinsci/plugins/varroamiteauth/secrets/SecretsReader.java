package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.util.Secret;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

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

    /**
     * Reads each field of each path in one read. It answers all values, by path and field, or it
     * throws. The call waits for at most about 17 seconds, so the pipeline thread never makes it.
     */
    public Map<String, Map<String, Secret>> readDirect(BuildFacts by, String engine, String role,
            Map<String, List<String>> fieldsByPath) throws SecretsException, InterruptedException {
        checkSize(fieldsByPath);
        if (BuildFacts.LOOKUP_RUN.equals(by.lookup) && by.runId.isEmpty()) {
            throw new SecretsException(role, SecretsException.IDENTITY_REFUSED, "",
                    "Varroa did not start this build, so it has no identity.", false);
        }
        if (!by.sourceKnown) {
            throw new SecretsException(role, SecretsException.IDENTITY_REFUSED, "",
                    "Varroa does not know the source of the script of this build. Start a new build.", false);
        }
        MiteLoopbackClient.Response answer = client.secretsRead(body(by, engine, role, fieldsByPath));
        if (answer.interrupted) {
            throw new InterruptedException("the read of the secrets engine was interrupted");
        }
        if (answer.isTransportFailure()) {
            throw new SecretsException(role, SecretsException.IDENTITY_UNAVAILABLE, "",
                    "The mite of this controller does not answer.", true);
        }
        switch (answer.statusCode) {
            case 200:
                return values(role, answer.body, fieldsByPath);
            case 404:
                throw new SecretsException(role, SecretsException.INVALID_REFERENCE, "",
                        "The engine or the path is not in the configuration. The secrets engine is off for this controller.",
                        false);
            case 400:
            case 413:
                throw new SecretsException(role, SecretsException.INVALID_REFERENCE, "",
                        "The mite refuses the request with the status " + answer.statusCode + ".", false);
            default:
                throw new SecretsException(role, SecretsException.IDENTITY_UNAVAILABLE, "",
                        "The mite of this controller answers with the status " + answer.statusCode + ".", true);
        }
    }

    /** The mite gives the values in the order of the request, so the position names a value. */
    private static Map<String, Map<String, Secret>> values(String role, String body,
            Map<String, List<String>> fieldsByPath) throws SecretsException {
        try {
            JSONObject answer = JSONObject.fromObject(body);
            String reason = answer.optString("reason", "");
            if (!reason.isEmpty()) {
                throw new SecretsException(role, reason, answer.optString("claim", ""), answer.optString("text", ""),
                        answer.optBoolean("retry", false));
            }
            JSONArray given = answer.getJSONArray("values");
            Map<String, Map<String, Secret>> out = new LinkedHashMap<>();
            int next = 0;
            for (Map.Entry<String, List<String>> e : fieldsByPath.entrySet()) {
                Map<String, Secret> fields = out.computeIfAbsent(e.getKey(), path -> new LinkedHashMap<>());
                for (String field : e.getValue()) {
                    byte[] value = Base64.getDecoder().decode(given.getJSONObject(next++).getString("value"));
                    fields.put(field, Secret.fromString(new String(value, StandardCharsets.UTF_8)));
                }
            }
            if (next == given.size()) {
                return out;
            }
        } catch (JSONException | IllegalArgumentException | IndexOutOfBoundsException e) {
            // The exception can hold a part of the body, so it is not a cause.
        }
        throw new SecretsException(role, SecretsException.IDENTITY_UNAVAILABLE, "",
                "The answer of the mite is not readable.", true);
    }

    private static String body(BuildFacts by, String engine, String role, Map<String, List<String>> fieldsByPath) {
        StringBuilder b = new StringBuilder("{");
        member(b, "item_path", by.itemPath).append(',');
        member(b, "run_id", by.runId).append(",\"build_number\":").append(by.buildNumber).append(',');
        member(b, "lookup", by.lookup).append(",\"resumed\":").append(by.resumed).append(',');
        member(b, "job", by.job).append(',');
        member(b, "ref_type", by.refType).append(',');
        member(b, "ref", by.ref).append(',');
        member(b, "fork", by.fork).append(',');
        member(b, "repository", by.repository).append(',');
        member(b, "script", by.script).append(',');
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
        return b.append("]}").toString();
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
