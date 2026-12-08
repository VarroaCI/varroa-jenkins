package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;

import java.io.IOException;
import java.io.Serializable;
import java.nio.ByteBuffer;
import java.nio.charset.CharacterCodingException;
import java.nio.charset.CodingErrorAction;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.TreeSet;
import java.util.UUID;
import java.util.regex.Pattern;

/**
 * Pure functions of the pipeline build cache: the argument read of the
 * three cache steps, the cache identity, the artifact names, the pointer
 * text, the reply classes, and the log texts. No Jenkins object enters
 * this class, so each rule has a plain unit test.
 *
 * <p>A pipeline script can call each cache step by its name, so every
 * value that this class reads is not trusted. No value becomes a pattern
 * or a command.
 */
final class VarroaCacheSupport {

    static final String CACHE_PREFIX = "varroa.cache: ";
    static final String HASH_PREFIX = "varroa.hashFiles: ";

    static final String NONE = "none";
    static final String GZIP = "gzip";
    static final String OUTCOME_MISS = "miss";
    static final String OUTCOME_OWN = "own";

    static final String ARTIFACT_ROOT = ".varroa-cache/";

    static final int MAX_KEY_CHARS = 512;
    static final int MAX_PATHS = 20;
    static final int MAX_PATH_CHARS = 1024;
    static final int MAX_BRANCHES = 5;
    static final int MAX_BRANCH_CHARS = 255;
    static final int DEFAULT_MAX_SIZE_MB = 4096;
    static final int MAX_SIZE_MB_LIMIT = 65536;
    static final int MAX_POINTER_BYTES = 4096;
    static final int MAX_GLOBS = 20;
    static final int MAX_GLOB_CHARS = 512;
    static final int MAX_FAULT_CHARS = 200;

    private static final Pattern NAME = Pattern.compile("^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$");
    private static final Pattern NONCE = Pattern.compile("^[0-9a-f]{32}$");
    private static final Pattern UUID_FORM = Pattern.compile(
            "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$");
    private static final Pattern DIGITS = Pattern.compile("^[0-9]{1,19}$");

    private static final Set<String> RESTORE_ARGS =
            Set.of("name", "key", "paths", "fallbackBranches", "compression", "maxSizeMb");
    private static final Set<String> SAVE_ARGS =
            Set.of("name", "key", "paths", "compression", "maxSizeMb", "outcome", "pointer");
    private static final Set<String> HASH_ARGS = Set.of("globs");

    private static final List<String> POINTER_FIELDS =
            List.of("version", "key", "paths", "compression", "run", "artifact", "size", "entries");

    private static final char[] HEX = "0123456789abcdef".toCharArray();

    private VarroaCacheSupport() {
    }

    /** The checked arguments of one cache call. Each field holds a checked value. */
    static final class CacheArgs implements Serializable {
        private static final long serialVersionUID = 1L;

        String name;
        String key;
        String compression;
        /** The normalized paths, sorted by {@link String#compareTo}, with no duplicate. */
        ArrayList<String> storedNames;
        /** The stored names without each name below another stored name. */
        ArrayList<String> walkNames;
        ArrayList<String> fallbackBranches;
        int maxSizeMb;

        boolean gzip() {
            return GZIP.equals(compression);
        }
    }

    /** The checked arguments of the save step. */
    static final class SaveArgs implements Serializable {
        private static final long serialVersionUID = 1L;

        CacheArgs cache;
        String outcome;
        /** The checked pointer for the outcome {@code own}; {@code null} for {@code miss}. */
        Pointer pointer;
    }

    /** A parsed pointer. {@link #text} is the decoded text of the pointer artifact. */
    static final class Pointer implements Serializable {
        private static final long serialVersionUID = 1L;

        String key;
        String paths;
        String compression;
        String run;
        String artifact;
        String text;
        long size;
        int entries;
    }

    /** The class of one recorder reply. */
    enum ReplyClass { OK, GONE, DENIED, UNAVAILABLE }

    // ---- Argument read ----

    /** Reads and checks the arguments of {@code varroaCacheRestore}. */
    static CacheArgs readRestore(Map<String, Object> raw) throws AbortException {
        Reader r = new Reader(raw, CACHE_PREFIX);
        r.refuseUnknown(RESTORE_ARGS);
        CacheArgs a = readCache(r, false);
        a.fallbackBranches = readBranches(r);
        return a;
    }

    /** Reads and checks the arguments of {@code varroaCacheSave}. */
    static SaveArgs readSave(Map<String, Object> raw) throws AbortException {
        Reader r = new Reader(raw, CACHE_PREFIX);
        r.refuseUnknown(SAVE_ARGS);
        CacheArgs a = readCache(r, true);
        a.fallbackBranches = new ArrayList<>();
        String outcome = r.text("outcome", true, null);
        if (!OUTCOME_MISS.equals(outcome) && !OUTCOME_OWN.equals(outcome)) {
            throw r.fail("outcome must be miss or own");
        }
        String pointer = r.text("pointer", true, null);
        SaveArgs s = new SaveArgs();
        s.cache = a;
        s.outcome = outcome;
        if (OUTCOME_MISS.equals(outcome)) {
            if (!pointer.isEmpty()) {
                throw r.fail("pointer must be empty for the outcome miss");
            }
            return s;
        }
        Pointer p;
        try {
            p = parsePointer(pointer.getBytes(StandardCharsets.UTF_8));
        } catch (IOException e) {
            throw r.fail("pointer is not valid");
        }
        if (!sameCache(p, a) || !isTarballArtifact(a, p.artifact)) {
            throw r.fail("pointer is not valid");
        }
        s.pointer = p;
        return s;
    }

    /** Reads and checks the one argument of {@code varroaHashFiles}. */
    static List<String> readGlobs(Map<String, Object> raw) throws AbortException {
        Reader r = new Reader(raw, HASH_PREFIX);
        r.refuseUnknown(HASH_ARGS);
        List<String> globs = r.list("globs", true);
        if (globs.isEmpty() || globs.size() > MAX_GLOBS) {
            throw r.fail("globs must have 1 to " + MAX_GLOBS + " entries");
        }
        for (String g : globs) {
            if (g.isEmpty() || g.length() > MAX_GLOB_CHARS || hasControl(g) || g.indexOf('\\') >= 0
                    || g.startsWith("/") || hasSegment(g, "..")) {
                throw r.fail("a glob is not valid: it needs 1 to " + MAX_GLOB_CHARS
                        + " characters, no control character, no backslash, no leading /, and no .. segment");
            }
        }
        return new ArrayList<>(globs);
    }

    private static CacheArgs readCache(Reader r, boolean allRequired) throws AbortException {
        CacheArgs a = new CacheArgs();
        a.name = r.text("name", true, null);
        if (!NAME.matcher(a.name).matches()) {
            throw r.fail("name must match " + NAME.pattern());
        }
        a.key = r.text("key", true, null);
        if (a.key.isEmpty() || a.key.length() > MAX_KEY_CHARS || hasControl(a.key)) {
            throw r.fail("key must have 1 to " + MAX_KEY_CHARS + " characters and no control character");
        }
        List<String> paths = r.list("paths", true);
        if (paths.isEmpty() || paths.size() > MAX_PATHS) {
            throw r.fail("paths must have 1 to " + MAX_PATHS + " entries");
        }
        TreeSet<String> stored = new TreeSet<>();
        for (String p : paths) {
            String n = normalizePath(p);
            if (n == null) {
                throw r.fail("the path " + quote(p) + " is not valid: a path is relative to the current"
                        + " directory, has 1 to " + MAX_PATH_CHARS + " characters, is not ., has no ~ first"
                        + " segment, no empty, . or .. segment, no control character, and no backslash");
            }
            stored.add(n);
        }
        a.storedNames = new ArrayList<>(stored);
        a.walkNames = walkNames(a.storedNames);
        a.compression = r.text("compression", allRequired, NONE);
        if (!NONE.equals(a.compression) && !GZIP.equals(a.compression)) {
            throw r.fail("compression must be none or gzip");
        }
        a.maxSizeMb = r.number("maxSizeMb", allRequired, DEFAULT_MAX_SIZE_MB);
        if (a.maxSizeMb < 1 || a.maxSizeMb > MAX_SIZE_MB_LIMIT) {
            throw r.fail("maxSizeMb must be from 1 to " + MAX_SIZE_MB_LIMIT);
        }
        return a;
    }

    private static ArrayList<String> readBranches(Reader r) throws AbortException {
        if (!r.has("fallbackBranches")) {
            return new ArrayList<>();
        }
        List<String> branches = r.list("fallbackBranches", false);
        if (branches.size() > MAX_BRANCHES) {
            throw r.fail("fallbackBranches must have 0 to " + MAX_BRANCHES + " entries");
        }
        for (String b : branches) {
            if (b.isEmpty() || b.length() > MAX_BRANCH_CHARS || hasControl(b)) {
                throw r.fail("a fallbackBranches entry must have 1 to " + MAX_BRANCH_CHARS
                        + " characters and no control character");
            }
        }
        return new ArrayList<>(branches);
    }

    /**
     * Applies the path rule: removes one leading {@code ./} and each
     * trailing {@code /}, then checks the result. Returns {@code null} for
     * a path that the rule refuses.
     */
    static String normalizePath(String raw) {
        String p = raw.startsWith("./") ? raw.substring(2) : raw;
        while (p.endsWith("/")) {
            p = p.substring(0, p.length() - 1);
        }
        if (p.isEmpty() || p.length() > MAX_PATH_CHARS || ".".equals(p) || p.startsWith("/")
                || hasControl(p) || p.indexOf('\\') >= 0) {
            return null;
        }
        String[] segs = p.split("/", -1);
        if ("~".equals(segs[0])) {
            return null;
        }
        for (String s : segs) {
            if (s.isEmpty() || ".".equals(s) || "..".equals(s)) {
                return null;
            }
        }
        return p;
    }

    /** The stored names without each name that is below another stored name. */
    static ArrayList<String> walkNames(List<String> storedNames) {
        ArrayList<String> out = new ArrayList<>();
        for (String n : storedNames) {
            boolean below = false;
            for (String p : storedNames) {
                if (!p.equals(n) && n.startsWith(p + "/")) {
                    below = true;
                    break;
                }
            }
            if (!below) {
                out.add(n);
            }
        }
        return out;
    }

    /** A character below U+0020, or U+007F. */
    static boolean hasControl(String s) {
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            if (c < 0x20 || c == 0x7f) {
                return true;
            }
        }
        return false;
    }

    private static boolean hasSegment(String s, String segment) {
        for (String seg : s.split("/", -1)) {
            if (segment.equals(seg)) {
                return true;
            }
        }
        return false;
    }

    private static String quote(String s) {
        StringBuilder b = new StringBuilder("'");
        int end = Math.min(s.length(), 80);
        for (int i = 0; i < end; i++) {
            char c = s.charAt(i);
            b.append(c < 0x20 || c == 0x7f ? '?' : c);
        }
        if (s.length() > end) {
            b.append("...");
        }
        return b.append('\'').toString();
    }

    /**
     * Reads the named arguments that the Pipeline DSL gives a step. A
     * present key with a {@code null} value has a wrong type.
     */
    private static final class Reader {
        private final Map<String, Object> raw;
        private final String prefix;

        Reader(Map<String, Object> raw, String prefix) {
            this.raw = raw != null ? raw : Map.of();
            this.prefix = prefix;
        }

        AbortException fail(String reason) {
            return new AbortException(prefix + reason);
        }

        void refuseUnknown(Set<String> allowed) throws AbortException {
            for (Object k : raw.keySet()) {
                String name = String.valueOf(k);
                if (!allowed.contains(name)) {
                    throw fail("unknown argument " + quoteName(name));
                }
            }
        }

        boolean has(String name) {
            return raw.containsKey(name);
        }

        String text(String name, boolean required, String dflt) throws AbortException {
            if (!raw.containsKey(name)) {
                if (required) {
                    throw fail("missing argument " + name);
                }
                return dflt;
            }
            Object v = raw.get(name);
            if (!(v instanceof CharSequence)) {
                throw fail(name + " must be text");
            }
            return v.toString();
        }

        List<String> list(String name, boolean required) throws AbortException {
            if (!raw.containsKey(name)) {
                if (required) {
                    throw fail("missing argument " + name);
                }
                return new ArrayList<>();
            }
            Object v = raw.get(name);
            if (!(v instanceof List)) {
                throw fail(name + " must be a list of text");
            }
            List<String> out = new ArrayList<>();
            for (Object e : (List<?>) v) {
                if (!(e instanceof CharSequence)) {
                    throw fail(name + " must be a list of text");
                }
                out.add(e.toString());
            }
            return out;
        }

        int number(String name, boolean required, int dflt) throws AbortException {
            if (!raw.containsKey(name)) {
                if (required) {
                    throw fail("missing argument " + name);
                }
                return dflt;
            }
            Object v = raw.get(name);
            if (v instanceof Integer) {
                return (Integer) v;
            }
            if (v instanceof Long) {
                long l = (Long) v;
                return l < Integer.MIN_VALUE || l > Integer.MAX_VALUE ? -1 : (int) l;
            }
            throw fail(name + " must be an integer");
        }

        private static String quoteName(String name) {
            return hasControl(name) || name.length() > 80 ? quote(name) : name;
        }
    }

    // ---- Identity, artifact names, pointer ----

    /** SHA-256 of {@code v1}, the key, the compression, and each stored name, each followed by a line feed. */
    static String identity(CacheArgs a) {
        StringBuilder b = new StringBuilder("v1\n").append(a.key).append('\n').append(a.compression).append('\n');
        for (String n : a.storedNames) {
            b.append(n).append('\n');
        }
        return sha256Hex(b.toString().getBytes(StandardCharsets.UTF_8));
    }

    /** SHA-256 of the stored names, each followed by a line feed. */
    static String pathsDigest(CacheArgs a) {
        StringBuilder b = new StringBuilder();
        for (String n : a.storedNames) {
            b.append(n).append('\n');
        }
        return sha256Hex(b.toString().getBytes(StandardCharsets.UTF_8));
    }

    static String pointerArtifact(String name) {
        return ARTIFACT_ROOT + name + ".ref";
    }

    static String tarballArtifact(CacheArgs a, String nonce) {
        return tarballStem(a) + nonce + tarballSuffix(a);
    }

    /** Reports whether {@code path} is a tarball artifact of this call, with any nonce. */
    static boolean isTarballArtifact(CacheArgs a, String path) {
        if (path == null) {
            return false;
        }
        String stem = tarballStem(a);
        String suffix = tarballSuffix(a);
        if (!path.startsWith(stem) || !path.endsWith(suffix)
                || path.length() != stem.length() + 32 + suffix.length()) {
            return false;
        }
        return NONCE.matcher(path.substring(stem.length(), stem.length() + 32)).matches();
    }

    private static String tarballStem(CacheArgs a) {
        return ARTIFACT_ROOT + a.name + "/" + identity(a).substring(0, 16) + "-";
    }

    private static String tarballSuffix(CacheArgs a) {
        return a.gzip() ? ".tar.gz" : ".tar";
    }

    /** The 32 lower-case hex characters of a new random UUID. */
    static String newNonce() {
        return UUID.randomUUID().toString().replace("-", "");
    }

    static String pointerText(CacheArgs a, String run, String artifact, long size, int entries) {
        return "version=1\n"
                + "key=" + a.key + "\n"
                + "paths=" + pathsDigest(a) + "\n"
                + "compression=" + a.compression + "\n"
                + "run=" + run + "\n"
                + "artifact=" + artifact + "\n"
                + "size=" + size + "\n"
                + "entries=" + entries + "\n";
    }

    /** Parses a pointer. Each refusal is an {@link IOException} with a short reason and no field value. */
    static Pointer parsePointer(byte[] utf8) throws IOException {
        if (utf8 == null || utf8.length > MAX_POINTER_BYTES) {
            throw new IOException("the pointer is above " + MAX_POINTER_BYTES + " bytes");
        }
        String text;
        try {
            text = StandardCharsets.UTF_8.newDecoder()
                    .onMalformedInput(CodingErrorAction.REPORT)
                    .onUnmappableCharacter(CodingErrorAction.REPORT)
                    .decode(ByteBuffer.wrap(utf8))
                    .toString();
        } catch (CharacterCodingException e) {
            throw new IOException("the pointer is not UTF-8", e);
        }
        String[] lines = text.split("\n", -1);
        int count = lines.length;
        if (count > 0 && lines[count - 1].isEmpty()) {
            count--;
        }
        Map<String, String> fields = new HashMap<>();
        for (int i = 0; i < count; i++) {
            String line = lines[i];
            int eq = line.indexOf('=');
            if (eq < 0) {
                throw new IOException("a pointer line has no =");
            }
            String field = line.substring(0, eq);
            if (!POINTER_FIELDS.contains(field)) {
                throw new IOException("the pointer has an unknown field");
            }
            if (fields.put(field, line.substring(eq + 1)) != null) {
                throw new IOException("the pointer repeats a field");
            }
        }
        if (fields.size() != POINTER_FIELDS.size()) {
            throw new IOException("the pointer misses a field");
        }
        if (!"1".equals(fields.get("version"))) {
            throw new IOException("the pointer has an unknown version");
        }
        Pointer p = new Pointer();
        p.key = fields.get("key");
        p.paths = fields.get("paths");
        p.compression = fields.get("compression");
        p.run = fields.get("run");
        p.artifact = fields.get("artifact");
        p.text = text;
        if (!UUID_FORM.matcher(p.run).matches()) {
            throw new IOException("the pointer run is not a UUID");
        }
        p.size = positiveLong(fields.get("size"), Long.MAX_VALUE);
        p.entries = (int) positiveLong(fields.get("entries"), Integer.MAX_VALUE);
        return p;
    }

    private static long positiveLong(String s, long max) throws IOException {
        if (!DIGITS.matcher(s).matches()) {
            throw new IOException("the pointer has a number that is not valid");
        }
        long v;
        try {
            v = Long.parseLong(s);
        } catch (NumberFormatException e) {
            throw new IOException("the pointer has a number that is not valid", e);
        }
        if (v <= 0 || v > max) {
            throw new IOException("the pointer has a number that is not valid");
        }
        return v;
    }

    /** {@code key}, {@code paths}, and {@code compression} of the pointer equal the values of the call. */
    static boolean sameCache(Pointer p, CacheArgs a) {
        return a.key.equals(p.key) && pathsDigest(a).equals(p.paths) && a.compression.equals(p.compression);
    }

    // ---- Reply classes and log texts ----

    static ReplyClass classify(VarroaCrossTenantReply r) {
        if (r.isFailure()) {
            return VarroaCrossTenantReply.CODE_NOT_FOUND.equals(r.code) ? ReplyClass.GONE : ReplyClass.UNAVAILABLE;
        }
        String reason = r.reasonCode();
        if (reason.isEmpty()) {
            return ReplyClass.OK;
        }
        if ("NOT_READY".equals(reason) || "THROTTLED".equals(reason)) {
            return ReplyClass.UNAVAILABLE;
        }
        return ReplyClass.DENIED;
    }

    /** The code that an {@code unavailable} reply names in the {@code off} line. */
    static String unavailableCode(VarroaCrossTenantReply r) {
        if (r.isFailure()) {
            return r.code;
        }
        return r.reasonCode();
    }

    static String prefix(String name) {
        return "varroa.cache[" + name + "]: ";
    }

    /** Bytes as MiB, rounded up. */
    static long mib(long bytes) {
        return (bytes + 1048575L) / 1048576L;
    }

    /** Elapsed time in seconds with one decimal place. */
    static String seconds(long startNanos, long endNanos) {
        return String.format(Locale.ROOT, "%.1f", (endNanos - startNanos) / 1e9);
    }

    /** The simple class name and the message of a fault, cut at 200 characters. */
    static String faultText(Throwable t) {
        String m = t.getMessage();
        String s = m == null || m.isEmpty() ? t.getClass().getSimpleName() : t.getClass().getSimpleName() + ": " + m;
        s = s.replace('\n', ' ').replace('\r', ' ');
        return s.length() > MAX_FAULT_CHARS ? s.substring(0, MAX_FAULT_CHARS) : s;
    }

    static String sha256Hex(byte[] data) {
        return hex(sha256().digest(data));
    }

    static MessageDigest sha256() {
        try {
            return MessageDigest.getInstance("SHA-256");
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 is not available", e);
        }
    }

    static String hex(byte[] digest) {
        char[] out = new char[digest.length * 2];
        for (int i = 0; i < digest.length; i++) {
            out[i * 2] = HEX[(digest[i] >> 4) & 0xf];
            out[i * 2 + 1] = HEX[digest[i] & 0xf];
        }
        return new String(out);
    }
}
