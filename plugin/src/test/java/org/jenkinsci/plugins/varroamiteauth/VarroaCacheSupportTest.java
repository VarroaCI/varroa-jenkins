package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

import hudson.AbortException;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import org.junit.Test;

/** Tests the argument read, the identity, the pointer, and the reply classes of the build cache. */
public class VarroaCacheSupportTest {

    private static final String RUN = "0193b2c4-1111-7aaa-8bbb-0123456789ab";

    private static Map<String, Object> restoreArgs() {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", "deps");
        m.put("key", "k-1");
        m.put("paths", List.of(".gradle/caches"));
        return m;
    }

    private static Map<String, Object> with(Map<String, Object> m, String k, Object v) {
        Map<String, Object> out = new LinkedHashMap<>(m);
        out.put(k, v);
        return out;
    }

    private static String refused(Map<String, Object> raw) {
        AbortException e = assertThrows(AbortException.class, () -> VarroaCacheSupport.readRestore(raw));
        assertTrue(e.getMessage(), e.getMessage().startsWith("varroa.cache: "));
        return e.getMessage();
    }

    private static VarroaCacheSupport.CacheArgs args(String key, String compression, String... paths)
            throws AbortException {
        Map<String, Object> m = restoreArgs();
        m.put("key", key);
        m.put("compression", compression);
        m.put("paths", List.of(paths));
        return VarroaCacheSupport.readRestore(m);
    }

    @Test
    public void theDefaultsApply() throws Exception {
        VarroaCacheSupport.CacheArgs a = VarroaCacheSupport.readRestore(restoreArgs());
        assertEquals("deps", a.name);
        assertEquals("k-1", a.key);
        assertEquals("none", a.compression);
        assertEquals(4096, a.maxSizeMb);
        assertEquals(List.of(), a.fallbackBranches);
        assertEquals(List.of(".gradle/caches"), a.storedNames);
    }

    @Test
    public void anUnknownNameIsRefusedFirst() {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", "deps");
        m.put("key", "k");
        m.put("pathz", List.of(".npm"));
        assertEquals("varroa.cache: unknown argument pathz", refused(m));
    }

    @Test
    public void aMissingRequiredArgumentIsRefused() {
        Map<String, Object> m = restoreArgs();
        m.remove("key");
        assertEquals("varroa.cache: missing argument key", refused(m));
    }

    @Test
    public void theNameRule() throws Exception {
        assertEquals("a.b_c-1", VarroaCacheSupport.readRestore(with(restoreArgs(), "name", "a.b_c-1")).name);
        String max = "a" + "b".repeat(62);
        assertEquals(max, VarroaCacheSupport.readRestore(with(restoreArgs(), "name", max)).name);
        refused(with(restoreArgs(), "name", "my cache"));
        refused(with(restoreArgs(), "name", ".deps"));
        refused(with(restoreArgs(), "name", max + "c"));
        refused(with(restoreArgs(), "name", ""));
        assertTrue(refused(with(restoreArgs(), "name", 7)).endsWith("name must be text"));
    }

    @Test
    public void theKeyRule() throws Exception {
        assertEquals("ключ", VarroaCacheSupport.readRestore(with(restoreArgs(), "key", "ключ")).key);
        assertEquals(512, VarroaCacheSupport.readRestore(with(restoreArgs(), "key", "k".repeat(512))).key.length());
        refused(with(restoreArgs(), "key", ""));
        refused(with(restoreArgs(), "key", "k".repeat(513)));
        refused(with(restoreArgs(), "key", "a\nb"));
        refused(with(restoreArgs(), "key", "a\u007fb"));
        String message = refused(with(restoreArgs(), "key", "secret\tvalue"));
        assertFalse("the key stays out of the message", message.contains("secret"));
    }

    @Test
    public void aGStringLikeTextIsText() throws Exception {
        StringBuilder sb = new StringBuilder("k-2");
        assertEquals("k-2", VarroaCacheSupport.readRestore(with(restoreArgs(), "key", sb)).key);
    }

    @Test
    public void theCompressionRule() throws Exception {
        assertEquals("gzip", VarroaCacheSupport.readRestore(with(restoreArgs(), "compression", "gzip")).compression);
        refused(with(restoreArgs(), "compression", "zstd"));
        refused(with(restoreArgs(), "compression", List.of("gzip")));
    }

    @Test
    public void theMaxSizeRule() throws Exception {
        assertEquals(1, VarroaCacheSupport.readRestore(with(restoreArgs(), "maxSizeMb", 1)).maxSizeMb);
        assertEquals(65536, VarroaCacheSupport.readRestore(with(restoreArgs(), "maxSizeMb", 65536L)).maxSizeMb);
        refused(with(restoreArgs(), "maxSizeMb", 0));
        refused(with(restoreArgs(), "maxSizeMb", 65537));
        refused(with(restoreArgs(), "maxSizeMb", 1L << 40));
        assertTrue(refused(with(restoreArgs(), "maxSizeMb", "10")).endsWith("maxSizeMb must be an integer"));
        refused(with(restoreArgs(), "maxSizeMb", 10.5));
    }

    @Test
    public void theFallbackRule() throws Exception {
        assertEquals(List.of("main", "release/1.2"), VarroaCacheSupport.readRestore(
                with(restoreArgs(), "fallbackBranches", List.of("main", "release/1.2"))).fallbackBranches);
        refused(with(restoreArgs(), "fallbackBranches", List.of("a", "b", "c", "d", "e", "f")));
        refused(with(restoreArgs(), "fallbackBranches", List.of("")));
        refused(with(restoreArgs(), "fallbackBranches", List.of("b".repeat(256))));
        refused(with(restoreArgs(), "fallbackBranches", List.of("a\tb")));
        refused(with(restoreArgs(), "fallbackBranches", "main"));
    }

    @Test
    public void thePathsListRule() {
        assertTrue(refused(with(restoreArgs(), "paths", ".npm")).endsWith("paths must be a list of text"));
        assertTrue(refused(with(restoreArgs(), "paths", List.of(".npm", 3))).endsWith("paths must be a list of text"));
        refused(with(restoreArgs(), "paths", List.of()));
        List<String> many = new ArrayList<>();
        for (int i = 0; i < 21; i++) {
            many.add("p" + i);
        }
        refused(with(restoreArgs(), "paths", many));
    }

    @Test
    public void eachPathRefusal() {
        for (String p : List.of("~/x", "~", "/x", "../x", "a/../b", "a/./b", "a//b", ".", "./", "/", "a\\b", "a\tb",
                "a\u007fb", "x".repeat(1025))) {
            refused(with(restoreArgs(), "paths", List.of(p)));
        }
    }

    @Test
    public void aPathIsNormalized() throws Exception {
        VarroaCacheSupport.CacheArgs a = VarroaCacheSupport.readRestore(
                with(restoreArgs(), "paths", List.of("./a/", "b//".replace("//", "/"), "~x/y", "a")));
        assertEquals(List.of("a", "b", "~x/y"), a.storedNames);
        assertEquals("x".repeat(1024), VarroaCacheSupport.normalizePath("x".repeat(1024)));
        assertNull(VarroaCacheSupport.normalizePath("./"));
    }

    @Test
    public void walkNamesDropANameBelowAnother() throws Exception {
        VarroaCacheSupport.CacheArgs a = args("k", "none", ".gradle/caches", ".gradle", ".gradlew", ".gradle/wrapper");
        assertEquals(List.of(".gradle", ".gradle/caches", ".gradle/wrapper", ".gradlew"), a.storedNames);
        assertEquals(List.of(".gradle", ".gradlew"), a.walkNames);
    }

    @Test
    public void theIdentityChangesWithTheKeyTheCompressionAndThePaths() throws Exception {
        String base = VarroaCacheSupport.identity(args("k", "none", "a", "b"));
        assertEquals(64, base.length());
        assertEquals(base, VarroaCacheSupport.identity(args("k", "none", "b", "a")));
        assertNotEquals(base, VarroaCacheSupport.identity(args("k2", "none", "a", "b")));
        assertNotEquals(base, VarroaCacheSupport.identity(args("k", "gzip", "a", "b")));
        assertNotEquals(base, VarroaCacheSupport.identity(args("k", "none", "a", "c")));
        assertEquals(VarroaCacheSupport.sha256Hex("v1\nk\nnone\na\nb\n".getBytes(StandardCharsets.UTF_8)), base);
    }

    @Test
    public void theArtifactNames() throws Exception {
        VarroaCacheSupport.CacheArgs a = args("k", "none", "a");
        String id16 = VarroaCacheSupport.identity(a).substring(0, 16);
        String nonce = VarroaCacheSupport.newNonce();
        assertTrue(nonce.matches("[0-9a-f]{32}"));
        assertEquals(".varroa-cache/deps.ref", VarroaCacheSupport.pointerArtifact("deps"));
        String tar = VarroaCacheSupport.tarballArtifact(a, nonce);
        assertEquals(".varroa-cache/deps/" + id16 + "-" + nonce + ".tar", tar);
        assertTrue(VarroaCacheSupport.isTarballArtifact(a, tar));
        assertTrue(VarroaCacheSupport.isTarballArtifact(a, ".varroa-cache/deps/" + id16 + "-" + "0".repeat(32) + ".tar"));
        assertFalse(VarroaCacheSupport.isTarballArtifact(a, tar + ".gz"));
        assertFalse(VarroaCacheSupport.isTarballArtifact(a, ".varroa-cache/deps/" + id16 + "-" + "G".repeat(32) + ".tar"));
        assertFalse(VarroaCacheSupport.isTarballArtifact(a, "../" + tar));
        assertFalse(VarroaCacheSupport.isTarballArtifact(a, null));
        VarroaCacheSupport.CacheArgs g = args("k", "gzip", "a");
        assertTrue(VarroaCacheSupport.tarballArtifact(g, nonce).endsWith(".tar.gz"));
        assertFalse(VarroaCacheSupport.isTarballArtifact(g, tar));
    }

    @Test
    public void aPointerRoundTripsWithAKeyThatIsNotAscii() throws Exception {
        VarroaCacheSupport.CacheArgs a = args("ключ-€", "gzip", "a", "b");
        String artifact = VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce());
        String text = VarroaCacheSupport.pointerText(a, RUN, artifact, 12345L, 7);
        VarroaCacheSupport.Pointer p = VarroaCacheSupport.parsePointer(text.getBytes(StandardCharsets.UTF_8));
        assertEquals("ключ-€", p.key);
        assertEquals(VarroaCacheSupport.pathsDigest(a), p.paths);
        assertEquals("gzip", p.compression);
        assertEquals(RUN, p.run);
        assertEquals(artifact, p.artifact);
        assertEquals(12345L, p.size);
        assertEquals(7, p.entries);
        assertEquals(text, p.text);
        assertTrue(VarroaCacheSupport.sameCache(p, a));
        assertFalse(VarroaCacheSupport.sameCache(p, args("ключ-€", "none", "a", "b")));
        assertFalse(VarroaCacheSupport.sameCache(p, args("other", "gzip", "a", "b")));
        assertFalse(VarroaCacheSupport.sameCache(p, args("ключ-€", "gzip", "a")));
    }

    private static String pointer(String... lines) {
        return String.join("\n", lines) + "\n";
    }

    private static final String[] GOOD = {
        "version=1", "key=k", "paths=" + "a".repeat(64), "compression=none", "run=" + RUN,
        "artifact=.varroa-cache/deps/x.tar", "size=10", "entries=2",
    };

    private static void parseRefused(byte[] bytes) {
        assertThrows(IOException.class, () -> VarroaCacheSupport.parsePointer(bytes));
    }

    private static void parseRefused(String text) {
        parseRefused(text.getBytes(StandardCharsets.UTF_8));
    }

    private static String[] replaced(int index, String line) {
        String[] out = GOOD.clone();
        out[index] = line;
        return out;
    }

    @Test
    public void eachParseRefusal() throws Exception {
        VarroaCacheSupport.parsePointer(pointer(GOOD).getBytes(StandardCharsets.UTF_8));
        // A pointer with no final line feed and fields in another order parses too.
        VarroaCacheSupport.parsePointer(String.join("\n", GOOD[7], GOOD[0], GOOD[1], GOOD[2], GOOD[3], GOOD[4],
                GOOD[5], GOOD[6]).getBytes(StandardCharsets.UTF_8));
        byte[] big = new byte[4097];
        java.util.Arrays.fill(big, (byte) 'a');
        parseRefused(big);
        parseRefused(new byte[] {'v', '=', (byte) 0xC3, (byte) 0x28});
        parseRefused(pointer(replaced(0, "version=2")));
        parseRefused(pointer(replaced(4, "run=not-a-uuid")));
        parseRefused(pointer(replaced(6, "size=0")));
        parseRefused(pointer(replaced(6, "size=-5")));
        parseRefused(pointer(replaced(6, "size=+5")));
        parseRefused(pointer(replaced(6, "size=99999999999999999999")));
        parseRefused(pointer(replaced(7, "entries=0")));
        parseRefused(pointer(replaced(7, "entries=2147483648")));
        parseRefused(pointer(replaced(7, "colour=blue")));
        parseRefused(pointer(replaced(7, "entries")));
        String[] missing = java.util.Arrays.copyOf(GOOD, 7);
        parseRefused(pointer(missing));
        String[] repeated = java.util.Arrays.copyOf(GOOD, 9);
        repeated[8] = "key=k2";
        parseRefused(pointer(repeated));
        parseRefused(pointer(GOOD) + "\n");
    }

    private static Map<String, Object> saveArgs(String outcome, String pointer) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", "deps");
        m.put("key", "k");
        m.put("paths", List.of("a"));
        m.put("compression", "none");
        m.put("maxSizeMb", 10);
        m.put("outcome", outcome);
        m.put("pointer", pointer);
        return m;
    }

    private static String saveRefused(Map<String, Object> raw) {
        AbortException e = assertThrows(AbortException.class, () -> VarroaCacheSupport.readSave(raw));
        assertTrue(e.getMessage(), e.getMessage().startsWith("varroa.cache: "));
        return e.getMessage();
    }

    @Test
    public void readSaveAcceptsAMissAndAValidOwnPointer() throws Exception {
        VarroaCacheSupport.SaveArgs miss = VarroaCacheSupport.readSave(saveArgs("miss", ""));
        assertEquals("miss", miss.outcome);
        assertNull(miss.pointer);
        VarroaCacheSupport.CacheArgs a = args("k", "none", "a");
        String text = VarroaCacheSupport.pointerText(a, RUN,
                VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce()), 5, 1);
        VarroaCacheSupport.SaveArgs own = VarroaCacheSupport.readSave(saveArgs("own", text));
        assertEquals(text, own.pointer.text);
    }

    @Test
    public void eachReadSaveRefusal() throws Exception {
        VarroaCacheSupport.CacheArgs a = args("k", "none", "a");
        String good = VarroaCacheSupport.pointerText(a, RUN,
                VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce()), 5, 1);
        saveRefused(with(saveArgs("miss", ""), "fallbackBranches", List.of("main")));
        Map<String, Object> noCompression = saveArgs("miss", "");
        noCompression.remove("compression");
        assertTrue(saveRefused(noCompression).endsWith("missing argument compression"));
        Map<String, Object> noSize = saveArgs("miss", "");
        noSize.remove("maxSizeMb");
        saveRefused(noSize);
        saveRefused(saveArgs("hit", ""));
        saveRefused(saveArgs("miss", good));
        saveRefused(saveArgs("own", ""));
        saveRefused(saveArgs("own", "version=1\n"));
        VarroaCacheSupport.CacheArgs other = args("k-other", "none", "a");
        String otherKey = VarroaCacheSupport.pointerText(other, RUN,
                VarroaCacheSupport.tarballArtifact(a, VarroaCacheSupport.newNonce()), 5, 1);
        String message = saveRefused(saveArgs("own", otherKey));
        assertFalse("the key stays out of the message", message.contains("k-other"));
        String badArtifact = VarroaCacheSupport.pointerText(a, RUN, ".varroa-cache/deps/elsewhere.tar", 5, 1);
        saveRefused(saveArgs("own", badArtifact));
        saveRefused(with(saveArgs("miss", ""), "pointer", 5));
    }

    @Test
    public void readGlobsRules() throws Exception {
        assertEquals(List.of("**/*.lock"), VarroaCacheSupport.readGlobs(Map.of("globs", List.of("**/*.lock"))));
        for (Object bad : List.<Object>of(List.of(), List.of("../x"), List.of("/x"), List.of("a\\b"), List.of("a\tb"),
                List.of(""), List.of("x".repeat(513)), "a.txt")) {
            AbortException e = assertThrows(AbortException.class,
                    () -> VarroaCacheSupport.readGlobs(Map.of("globs", bad)));
            assertTrue(e.getMessage(), e.getMessage().startsWith("varroa.hashFiles: "));
        }
        List<String> many = new ArrayList<>();
        for (int i = 0; i < 21; i++) {
            many.add("g" + i);
        }
        assertThrows(AbortException.class, () -> VarroaCacheSupport.readGlobs(Map.of("globs", many)));
        AbortException e = assertThrows(AbortException.class,
                () -> VarroaCacheSupport.readGlobs(Map.of("glob", List.of("a"))));
        assertEquals("varroa.hashFiles: unknown argument glob", e.getMessage());
    }

    private static VarroaCrossTenantReply reply(String body) {
        return VarroaCrossTenantReply.parse(new MiteLoopbackClient.Response(200, body, null));
    }

    @Test
    public void eachReplyClass() {
        assertEquals(VarroaCacheSupport.ReplyClass.OK, VarroaCacheSupport.classify(reply("{\"run_id\":\"x\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.GONE,
                VarroaCacheSupport.classify(reply("{\"code\":\"NOT_FOUND\",\"error\":\"no run\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.UNAVAILABLE,
                VarroaCacheSupport.classify(reply("{\"code\":\"UNAVAILABLE\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.UNAVAILABLE,
                VarroaCacheSupport.classify(reply("{\"code\":\"INTERNAL\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.UNAVAILABLE, VarroaCacheSupport.classify(
                VarroaCrossTenantReply.parse(new MiteLoopbackClient.Response(0, null, "timeout"))));
        assertEquals(VarroaCacheSupport.ReplyClass.UNAVAILABLE,
                VarroaCacheSupport.classify(reply("{\"reason_code\":\"NOT_READY\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.UNAVAILABLE,
                VarroaCacheSupport.classify(reply("{\"reason_code\":\"THROTTLED\"}")));
        assertEquals(VarroaCacheSupport.ReplyClass.DENIED,
                VarroaCacheSupport.classify(reply("{\"reason_code\":\"CROSS_TENANT\"}")));
    }

    @Test
    public void theLogTexts() {
        assertEquals("varroa.cache[deps]: ", VarroaCacheSupport.prefix("deps"));
        assertEquals(0, VarroaCacheSupport.mib(0));
        assertEquals(1, VarroaCacheSupport.mib(1));
        assertEquals(1, VarroaCacheSupport.mib(1048576));
        assertEquals(6, VarroaCacheSupport.mib(5L * 1048576 + 1));
        assertEquals("IOException: boom", VarroaCacheSupport.faultText(new IOException("boom")));
        assertEquals("IOException", VarroaCacheSupport.faultText(new IOException()));
        assertEquals(200, VarroaCacheSupport.faultText(new IOException("x".repeat(500))).length());
    }
}
