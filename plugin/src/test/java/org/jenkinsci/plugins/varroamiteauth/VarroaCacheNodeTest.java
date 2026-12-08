package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import com.sun.net.httpserver.HttpServer;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.attribute.FileTime;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.zip.GZIPInputStream;

import org.apache.tools.tar.TarConstants;
import org.apache.tools.tar.TarEntry;
import org.apache.tools.tar.TarInputStream;
import org.apache.tools.tar.TarOutputStream;
import org.junit.After;
import org.junit.Assume;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

/** Tests the node code of the build cache: the check, the download, the pack, the extract, and the hash. */
public class VarroaCacheNodeTest {

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private File ws;
    private File stage;
    private File outside;
    private HttpServer server;
    private final CountDownLatch never = new CountDownLatch(1);

    @Before
    public void setUp() throws IOException {
        ws = tmp.newFolder("ws");
        stage = tmp.newFolder("ws@tmp", "stage");
        outside = tmp.newFolder("outside");
    }

    @After
    public void tearDown() {
        never.countDown();
        if (server != null) {
            server.stop(0);
        }
        Thread.interrupted();
    }

    // ---- helpers ----

    private static void write(File f, String text) throws IOException {
        Files.createDirectories(f.getParentFile().toPath());
        Files.writeString(f.toPath(), text);
    }

    private static boolean link(Path at, String target) {
        try {
            Files.createDirectories(at.getParent());
            Files.createSymbolicLink(at, Paths.get(target));
            return true;
        } catch (IOException | UnsupportedOperationException e) {
            return false;
        }
    }

    private static void assumeLink(Path at, String target) {
        Assume.assumeTrue("the file system makes symbolic links", link(at, target));
    }

    private static boolean posix(File f) {
        return f.toPath().getFileSystem().supportedFileAttributeViews().contains("posix");
    }

    private File tarFile() {
        return new File(stage, "cache.tar");
    }

    private VarroaCacheNode.PackResult pack(File dir, List<String> names, boolean gzip, long max) throws Exception {
        return new VarroaCacheNode.Pack(ws.getPath(), names, gzip, max, tarFile().getPath()).invoke(dir, null);
    }

    private void unpack(File dir, File tar, boolean gzip, int entries) throws Exception {
        new VarroaCacheNode.Unpack(ws.getPath(), tar.getPath(), gzip, entries).invoke(dir, null);
    }

    /** Entry names and link flags of a tarball, read with Ant. */
    private static Map<String, Byte> entries(File tar, boolean gzip) throws IOException {
        Map<String, Byte> out = new LinkedHashMap<>();
        try (InputStream raw = Files.newInputStream(tar.toPath());
                InputStream in = gzip ? new GZIPInputStream(raw) : raw;
                TarInputStream t = new TarInputStream(in)) {
            TarEntry e;
            while ((e = t.getNextEntry()) != null) {
                assertTrue("an entry is in the tarball one time: " + e.getName(),
                        out.put(e.getName(), e.getLinkFlag()) == null);
            }
        }
        return out;
    }

    /** A raw ustar header that the test writes itself, so a name keeps a leading {@code /}. */
    private static byte[] header(String name, byte flag, long size, String linkName) {
        byte[] h = new byte[512];
        put(h, 0, 100, name.getBytes(StandardCharsets.UTF_8));
        putOctal(h, 100, 8, 0644);
        putOctal(h, 108, 8, 0);
        putOctal(h, 116, 8, 0);
        putOctal(h, 124, 12, size);
        putOctal(h, 136, 12, 1_700_000_000L);
        h[156] = flag;
        if (linkName != null) {
            put(h, 157, 100, linkName.getBytes(StandardCharsets.UTF_8));
        }
        put(h, 257, 6, "ustar\0".getBytes(StandardCharsets.US_ASCII));
        put(h, 263, 2, "00".getBytes(StandardCharsets.US_ASCII));
        Arrays.fill(h, 148, 156, (byte) ' ');
        long sum = 0;
        for (byte b : h) {
            sum += b & 0xff;
        }
        byte[] chk = String.format("%06o\0 ", sum).getBytes(StandardCharsets.US_ASCII);
        System.arraycopy(chk, 0, h, 148, 8);
        return h;
    }

    private static void put(byte[] h, int off, int len, byte[] v) {
        System.arraycopy(v, 0, h, off, Math.min(len, v.length));
    }

    private static void putOctal(byte[] h, int off, int len, long v) {
        String s = String.format("%0" + (len - 1) + "o", v);
        put(h, off, len - 1, s.getBytes(StandardCharsets.US_ASCII));
        h[off + len - 1] = 0;
    }

    /** Builds a raw tarball from entries; each content is padded to 512 bytes. */
    private static final class RawTar {
        private final ByteArrayOutputStream out = new ByteArrayOutputStream();

        RawTar file(String name, byte[] content) throws IOException {
            return entry(name, TarConstants.LF_NORMAL, content, null);
        }

        RawTar entry(String name, byte flag, byte[] content, String linkName) throws IOException {
            out.write(header(name, flag, content.length, linkName));
            out.write(content);
            int pad = (512 - content.length % 512) % 512;
            out.write(new byte[pad]);
            return this;
        }

        RawTar end() throws IOException {
            out.write(new byte[1024]);
            return this;
        }

        File writeTo(File f) throws IOException {
            Files.write(f.toPath(), out.toByteArray());
            return f;
        }
    }

    // ---- directory check ----

    @Test
    public void aWorkspaceThatDoesNotExistYetPasses() throws Exception {
        File fresh = new File(tmp.getRoot(), "fresh");
        VarroaCacheNode.checkDir(fresh, fresh.getPath());
        VarroaCacheNode.checkDir(new File(fresh, "app/sub"), fresh.getPath());
    }

    @Test
    public void aSubdirectoryThatDoesNotExistYetPasses() throws Exception {
        VarroaCacheNode.checkDir(new File(ws, "app"), ws.getPath());
    }

    @Test
    public void eachRefusalOfTheDirectoryCheck() throws Exception {
        write(new File(ws, "file.txt"), "x");
        assertRefused(new File(ws, "file.txt/below"));
        assertRefused(outside);
        assertRefused(new File(ws, "app@tmp"));
        assertRefused(new File(ws, "a/b@tmp/c"));
        assertRefused(new File(ws.getParentFile(), "ws@tmp"));
        assumeLink(ws.toPath().resolve("out"), outside.getPath());
        assertRefused(new File(ws, "out"));
        assertRefused(new File(ws, "out/deeper"));
    }

    private void assertRefused(File dir) {
        IOException e = assertThrows(IOException.class, () -> VarroaCacheNode.checkDir(dir, ws.getPath()));
        assertTrue(VarroaCacheNode.isRefusal(e));
        assertTrue(VarroaCacheNode.isRefusal(new IOException("wrapped", e)));
    }

    @Test
    public void aLinkInsideTheWorkspacePasses() throws Exception {
        Files.createDirectories(ws.toPath().resolve("real"));
        assumeLink(ws.toPath().resolve("alias"), "real");
        VarroaCacheNode.checkDir(new File(ws, "alias"), ws.getPath());
    }

    @Test
    public void aTmpSegmentInAnyCaseIsRefused() throws Exception {
        assertRefused(new File(ws, "app@TMP"));
        assertRefused(new File(ws, "a/B@Tmp/c"));
        assertTrue(VarroaCacheNode.tmpName("x@TMP"));
        assertFalse(VarroaCacheNode.tmpName("x@tmpdir"));
    }

    @Test
    public void aDirectChildPassesAndAnotherPlaceIsRefused() throws Exception {
        Path base = ws.toPath();
        assertEquals(base.resolve("a.txt"), VarroaCacheNode.child(base, "a.txt"));
        if (File.separatorChar == '\\') {
            // Windows reads D:x as a drive prefix, so the segment is not a direct child.
            assertThrows(IOException.class, () -> VarroaCacheNode.child(base, "D:x"));
        } else {
            // Another file system reads each of these segments as the literal name.
            for (String literal : List.of("D:x", "a:b", "trailing ", "trailing.")) {
                Path c = VarroaCacheNode.child(base, literal);
                assertEquals(base, c.getParent());
                assertEquals(literal, c.getFileName().toString());
            }
        }
        for (String bad : List.of("a/b", "/abs", "")) {
            assertThrows(IOException.class, () -> VarroaCacheNode.child(base, bad));
        }
        assertThrows(IOException.class, () -> VarroaCacheNode.child(base, "a\0b"));
    }

    @Test
    public void onlyAPlainDirectoryIsADirectory() throws Exception {
        write(new File(ws, "d/f.txt"), "f");
        assertTrue(VarroaCacheNode.plainDirectory(ws.toPath().resolve("d")));
        assertFalse(VarroaCacheNode.plainDirectory(ws.toPath().resolve("d/f.txt")));
        assertFalse(VarroaCacheNode.plainDirectory(ws.toPath().resolve("missing")));
        assumeLink(ws.toPath().resolve("alias"), "d");
        assertFalse(VarroaCacheNode.plainDirectory(ws.toPath().resolve("alias")));
    }

    // ---- pack and extract ----

    private void roundTrip(boolean gzip) throws Exception {
        File src = new File(ws, "src");
        write(new File(src, "run.sh"), "#!/bin/true\n");
        write(new File(src, "sub/b.txt"), "bee");
        Files.createDirectories(src.toPath().resolve("empty"));
        boolean posix = posix(src);
        if (posix) {
            Files.setPosixFilePermissions(src.toPath().resolve("run.sh"), PosixFilePermissions.fromString("rwxr-x---"));
        }
        long mtime = 1_600_000_000_000L;
        Files.setLastModifiedTime(src.toPath().resolve("sub/b.txt"), FileTime.fromMillis(mtime));
        assumeLink(src.toPath().resolve("to-file"), "sub/b.txt");
        assumeLink(src.toPath().resolve("to-dir"), "sub");

        VarroaCacheNode.PackResult r = pack(ws, List.of("src"), gzip, 1 << 20);
        assertEquals("packed", r.status);
        assertEquals(tarFile().length(), r.size);
        assertEquals(7, r.entries);
        Map<String, Byte> e = entries(tarFile(), gzip);
        assertEquals(TarConstants.LF_SYMLINK, (byte) e.get("src/to-dir"));
        assertEquals(TarConstants.LF_DIR, (byte) e.get("src/sub/"));

        File dest = tmp.newFolder("dest");
        new VarroaCacheNode.Unpack(dest.getPath(), tarFile().getPath(), gzip, r.entries).invoke(dest, null);
        Path out = dest.toPath().resolve("src");
        assertEquals("#!/bin/true\n", Files.readString(out.resolve("run.sh")));
        assertEquals("bee", Files.readString(out.resolve("sub/b.txt")));
        assertTrue(Files.isDirectory(out.resolve("empty")));
        assertEquals(mtime / 1000, Files.getLastModifiedTime(out.resolve("sub/b.txt")).toMillis() / 1000);
        if (posix) {
            assertEquals("rwxr-x---", PosixFilePermissions.toString(Files.getPosixFilePermissions(out.resolve("run.sh"))));
        }
        assertTrue(Files.isSymbolicLink(out.resolve("to-file")));
        assertEquals("sub/b.txt", Files.readSymbolicLink(out.resolve("to-file")).toString());
        assertTrue(Files.isSymbolicLink(out.resolve("to-dir")));
        assertEquals("sub", Files.readSymbolicLink(out.resolve("to-dir")).toString());
    }

    @Test
    public void aPackAndExtractRoundTripKeepsContentModeTimeAndLinks() throws Exception {
        roundTrip(false);
    }

    @Test
    public void aGzipRoundTrip() throws Exception {
        roundTrip(true);
    }

    @Test
    public void aLinkIsStoredAndNotFollowed() throws Exception {
        write(new File(outside, "secret.txt"), "SECRET-CONTENT");
        write(new File(ws, "src/keep.txt"), "k");
        assumeLink(ws.toPath().resolve("src/leak"), new File(outside, "secret.txt").getPath());
        assumeLink(ws.toPath().resolve("src/leakdir"), outside.getPath());
        VarroaCacheNode.PackResult r = pack(ws, List.of("src"), false, 1 << 20);
        assertEquals("packed", r.status);
        Map<String, Byte> e = entries(tarFile(), false);
        assertEquals(TarConstants.LF_SYMLINK, (byte) e.get("src/leak"));
        assertEquals(TarConstants.LF_SYMLINK, (byte) e.get("src/leakdir"));
        assertFalse(e.containsKey("src/leakdir/secret.txt"));
        String bytes = new String(Files.readAllBytes(tarFile().toPath()), StandardCharsets.ISO_8859_1);
        assertFalse("the tarball holds no linked content", bytes.contains("SECRET-CONTENT"));
    }

    @Test
    public void aTmpDirectoryIsLeftOut() throws Exception {
        write(new File(ws, "src/a.txt"), "a");
        write(new File(ws, "src/secrets@tmp/token"), "t");
        write(new File(ws, "work@tmp/data/x"), "x");
        VarroaCacheNode.PackResult r = pack(ws, List.of("src", "work@tmp/data"), false, 1 << 20);
        assertEquals(List.of("src/", "src/a.txt"), new ArrayList<>(entries(tarFile(), false).keySet()));
        assertEquals(2, r.entries);
    }

    @Test
    public void aNameWithAPatternCharacterIsLiteral() throws Exception {
        write(new File(ws, "build1/x"), "x");
        assertEquals("none", pack(ws, List.of("build*"), false, 1 << 20).status);
        assertFalse(tarFile().exists());
        write(new File(ws, "build*/y"), "y");
        pack(ws, List.of("build*"), false, 1 << 20);
        assertEquals(List.of("build*/", "build*/y"), new ArrayList<>(entries(tarFile(), false).keySet()));
    }

    @Test
    public void aTmpNameInAnyCaseIsLeftOutOfThePack() throws Exception {
        write(new File(ws, "src/a.txt"), "a");
        write(new File(ws, "src/secrets@TMP/token"), "t");
        write(new File(ws, "x@TMP/data/y"), "y");
        assertEquals("none", pack(ws, List.of("x@TMP/data"), false, 1 << 20).status);
        pack(ws, List.of("src"), false, 1 << 20);
        assertEquals(List.of("src/", "src/a.txt"), new ArrayList<>(entries(tarFile(), false).keySet()));
    }

    @Test
    public void aNameBelowALinkedParentDoesNotExist() throws Exception {
        write(new File(ws, "real/x"), "x");
        assumeLink(ws.toPath().resolve("lnk"), "real");
        assertEquals("none", pack(ws, List.of("lnk/x"), false, 1 << 20).status);
    }

    @Test
    public void aMissingNameAmongOthersIsSkipped() throws Exception {
        write(new File(ws, "src/a.txt"), "a");
        VarroaCacheNode.PackResult r = pack(ws, List.of("missing", "src"), false, 1 << 20);
        assertEquals("packed", r.status);
        assertEquals(List.of("src/", "src/a.txt"), new ArrayList<>(entries(tarFile(), false).keySet()));
    }

    @Test
    public void noNameExists() throws Exception {
        assertEquals("none", pack(ws, List.of("a", "b/c"), false, 1 << 20).status);
        assertFalse(tarFile().exists());
        assertEquals("none", pack(new File(ws, "not-yet"), List.of("a"), false, 1 << 20).status);
    }

    @Test
    public void aTarballAboveTheLimitIsNotKept() throws Exception {
        byte[] big = new byte[200_000];
        new java.util.Random(1).nextBytes(big);
        Files.createDirectories(ws.toPath().resolve("src"));
        Files.write(ws.toPath().resolve("src/big.bin"), big);
        assertEquals("large", pack(ws, List.of("src"), false, 50_000).status);
        assertFalse(tarFile().exists());
        assertEquals("large", pack(ws, List.of("src"), true, 50_000).status);
        assertFalse(tarFile().exists());
    }

    @Test
    public void aNameBelowAnotherNameIsPackedOneTime() throws Exception {
        write(new File(ws, ".gradle/caches/c.bin"), "c");
        write(new File(ws, ".gradle/wrapper/w.bin"), "w");
        List<String> walk = VarroaCacheSupport.walkNames(List.of(".gradle", ".gradle/caches"));
        VarroaCacheNode.PackResult r = pack(ws, walk, false, 1 << 20);
        Map<String, Byte> e = entries(tarFile(), false);
        assertEquals(5, e.size());
        assertEquals(5, r.entries);
    }

    @Test
    public void aNameThatIsOnlyAFifoIsNoPath() throws Exception {
        Path fifo = ws.toPath().resolve("pipe");
        boolean made;
        try {
            made = new ProcessBuilder("mkfifo", fifo.toString()).start().waitFor() == 0;
        } catch (IOException e) {
            made = false;
        }
        Assume.assumeTrue("the test machine makes a FIFO", made && Files.exists(fifo, LinkOption.NOFOLLOW_LINKS));
        assertEquals("none", pack(ws, List.of("pipe"), false, 1 << 20).status);
        assertFalse(tarFile().exists());
    }

    @Test
    public void aPackOutsideTheWorkspaceIsRefused() {
        IOException e = assertThrows(IOException.class, () -> pack(outside, List.of("a"), false, 1 << 20));
        assertTrue(VarroaCacheNode.isRefusal(e));
    }

    // ---- extract refusals ----

    private void assertUnpackFails(File tar, int count) {
        assertThrows(IOException.class, () -> unpack(ws, tar, false, count));
    }

    @Test
    public void aDotDotNameIsRefused() throws Exception {
        File tar = new RawTar().file("../evil.txt", "x".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(new File(ws.getParentFile(), "evil.txt").exists());
        File tar2 = new RawTar().file("a/../../evil2.txt", "x".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t2.tar"));
        assertUnpackFails(tar2, 1);
        assertFalse(new File(ws, "a").exists());
    }

    @Test
    public void anAbsoluteNameIsRefused() throws Exception {
        File target = new File(outside, "abs.txt");
        File tar = new RawTar().file(target.getPath(), "x".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(target.exists());
    }

    @Test
    public void anEntryBelowALinkInTheDestinationIsRefused() throws Exception {
        assumeLink(ws.toPath().resolve("deps"), outside.getPath());
        File tar = new RawTar().file("deps/x", "x".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(new File(outside, "x").exists());
    }

    @Test
    public void anEntryBelowALinkThatAnEarlierEntryMadeIsRefused() throws Exception {
        Assume.assumeTrue(link(tmp.getRoot().toPath().resolve("probe-link"), "x"));
        File tar = new RawTar().entry("out", TarConstants.LF_SYMLINK, new byte[0], outside.getPath())
                .file("out/x", "x".getBytes(StandardCharsets.UTF_8)).end().writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 2);
        assertFalse(new File(outside, "x").exists());
        assertTrue(Files.isSymbolicLink(ws.toPath().resolve("out")));
    }

    @Test
    public void aHardLinkEntryIsRefusedBeforeAWrite() throws Exception {
        File tar = new RawTar().entry("h/link", TarConstants.LF_LINK, new byte[0], "/etc/passwd").end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(new File(ws, "h").exists());
    }

    @Test
    public void aDeviceEntryIsRefusedAndMakesNoDirectory() throws Exception {
        File tar = new RawTar().entry("a/b/c", TarConstants.LF_CHR, new byte[0], null).end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(new File(ws, "a").exists());
        File tar2 = new RawTar().entry("d/e/", TarConstants.LF_BLK, new byte[0], null).end()
                .writeTo(new File(stage, "t2.tar"));
        assertUnpackFails(tar2, 1);
        assertFalse(new File(ws, "d").exists());
    }

    @Test
    public void aFileOrLinkWithATrailingSlashIsRefused() throws Exception {
        File tar = new RawTar().entry("f/g/", TarConstants.LF_SYMLINK, new byte[0], "x").end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertFalse(new File(ws, "f").exists());
    }

    @Test
    public void aTarballWithNoEntryIsRefused() throws Exception {
        File tar = new RawTar().end().writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
    }

    @Test
    public void aTarballWithFewerEntriesThanTheCountIsRefused() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8))
                .file("b.txt", "b".getBytes(StandardCharsets.UTF_8)).end().writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 3);
        unpack(ws, tar, false, 2);
        assertEquals("b", Files.readString(ws.toPath().resolve("b.txt")));
    }

    @Test
    public void aTarballWithMoreEntriesThanTheCountWritesNoExtraEntry() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8))
                .file("extra/b.txt", "b".getBytes(StandardCharsets.UTF_8)).end().writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        assertTrue(new File(ws, "a.txt").isFile());
        assertFalse(new File(ws, "extra").exists());
    }

    @Test
    public void aTarballWithNoEndMarkerIsRefused() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
        File half = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).writeTo(new File(stage, "h.tar"));
        Files.write(half.toPath(), new byte[512], java.nio.file.StandardOpenOption.APPEND);
        assertUnpackFails(half, 1);
        File odd = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "o.tar"));
        Files.write(odd.toPath(), new byte[100], java.nio.file.StandardOpenOption.APPEND);
        assertUnpackFails(odd, 1);
    }

    @Test
    public void aLastFileOfZeroBytesWithNoEndMarkerIsRefused() throws Exception {
        File tar = new RawTar().file("zeros.bin", new byte[2048]).writeTo(new File(stage, "t.tar"));
        assertEquals(512 + 2048, tar.length());
        assertUnpackFails(tar, 1);
    }

    @Test
    public void nonZeroBytesAfterTheLastEntryAreRefused() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        byte[] tail = new byte[512];
        tail[10] = 1;
        Files.write(tar.toPath(), tail, java.nio.file.StandardOpenOption.APPEND);
        assertUnpackFails(tar, 1);
    }

    @Test
    public void aFileReplacesAFileAndALink() throws Exception {
        write(new File(ws, "f.txt"), "old");
        write(new File(outside, "kept.txt"), "kept");
        assumeLink(ws.toPath().resolve("g.txt"), new File(outside, "kept.txt").getPath());
        File tar = new RawTar().file("f.txt", "new-f".getBytes(StandardCharsets.UTF_8))
                .file("g.txt", "new-g".getBytes(StandardCharsets.UTF_8)).end().writeTo(new File(stage, "t.tar"));
        unpack(ws, tar, false, 2);
        assertEquals("new-f", Files.readString(ws.toPath().resolve("f.txt")));
        assertFalse(Files.isSymbolicLink(ws.toPath().resolve("g.txt")));
        assertEquals("new-g", Files.readString(ws.toPath().resolve("g.txt")));
        assertEquals("kept", Files.readString(new File(outside, "kept.txt").toPath()));
    }

    @Test
    public void aDirectoryEntryMeetsAFileIsRefused() throws Exception {
        write(new File(ws, "d"), "file");
        File tar = new RawTar().entry("d/", TarConstants.LF_DIR, new byte[0], null).end()
                .writeTo(new File(stage, "t.tar"));
        assertUnpackFails(tar, 1);
    }

    @Test
    public void aSpecialModeBitDoesNotComeBack() throws Exception {
        Assume.assumeTrue(posix(ws));
        File tar = new File(stage, "t.tar");
        try (TarOutputStream out = new TarOutputStream(Files.newOutputStream(tar.toPath()))) {
            TarEntry e = new TarEntry("suid.sh");
            e.setMode(04755);
            byte[] body = "x".getBytes(StandardCharsets.UTF_8);
            e.setSize(body.length);
            out.putNextEntry(e);
            out.write(body);
            out.closeEntry();
        }
        unpack(ws, tar, false, 1);
        assertEquals("rwxr-xr-x", PosixFilePermissions.toString(
                Files.getPosixFilePermissions(ws.toPath().resolve("suid.sh"))));
    }

    @Test
    public void aTarballThatIsNotTarIsRefused() throws Exception {
        File bad = new File(stage, "bad.tar");
        Files.writeString(bad.toPath(), "this is not a tar file".repeat(100));
        assertThrows(IOException.class, () -> unpack(ws, bad, false, 1));
        assertThrows(IOException.class, () -> unpack(ws, bad, true, 1));
    }

    @Test
    public void anUnpackOutsideTheWorkspaceIsRefused() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        IOException e = assertThrows(IOException.class,
                () -> new VarroaCacheNode.Unpack(ws.getPath(), tar.getPath(), false, 1).invoke(outside, null));
        assertTrue(VarroaCacheNode.isRefusal(e));
        assertFalse(new File(outside, "a.txt").exists());
    }

    // ---- download ----

    private String serve(byte[] body, int stallMillis) throws IOException {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/blob", ex -> {
            if (stallMillis > 0) {
                try {
                    never.await(stallMillis, TimeUnit.MILLISECONDS);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            }
            ex.sendResponseHeaders(200, body.length);
            try (OutputStream os = ex.getResponseBody()) {
                os.write(body);
            }
            ex.close();
        });
        server.setExecutor(java.util.concurrent.Executors.newCachedThreadPool());
        server.start();
        return "http://127.0.0.1:" + server.getAddress().getPort() + "/blob";
    }

    @Test
    public void aDownloadWithinItsLimitKeepsTheFile() throws Exception {
        String url = serve("hello".getBytes(StandardCharsets.UTF_8), 0);
        File f = new File(stage, "d/p.ref");
        assertEquals(5L, (long) new VarroaCacheNode.Download(url, 5).invoke(f, null));
        assertEquals("hello", Files.readString(f.toPath()));
    }

    @Test
    public void aDownloadRefusesAUrlThatIsNotHttpOrHttps() throws Exception {
        File secret = new File(outside, "secret.txt");
        write(secret, "secret");
        File f = new File(stage, "p.ref");
        for (String url : List.of(secret.toURI().toString(), "ftp://127.0.0.1/x", "jar:file:/x.jar!/y", "no-scheme")) {
            IOException e = assertThrows(IOException.class, () -> new VarroaCacheNode.Download(url, 4096).invoke(f, null));
            assertEquals("the URL is not valid", e.getMessage());
            assertFalse(f.exists());
        }
        String upper = serve("ok".getBytes(StandardCharsets.UTF_8), 0).replace("http://", "HTTP://");
        assertEquals(2L, (long) new VarroaCacheNode.Download(upper, 10).invoke(f, null));
    }

    @Test
    public void aDownloadAboveItsLimitLeavesNoFile() throws Exception {
        String url = serve(new byte[5000], 0);
        File f = new File(stage, "p.ref");
        IOException e = assertThrows(IOException.class, () -> new VarroaCacheNode.Download(url, 4096).invoke(f, null));
        assertFalse(e instanceof java.io.InterruptedIOException);
        assertFalse(f.exists());
    }

    @Test
    public void aDownloadThatStallsEndsWithTheReadTimeout() throws Exception {
        String url = serve("late".getBytes(StandardCharsets.UTF_8), 10_000);
        File f = new File(stage, "p.ref");
        long start = System.nanoTime();
        IOException e = assertThrows(IOException.class,
                () -> new VarroaCacheNode.Download(url, 4096, 2000, 500).invoke(f, null));
        assertNotNull(e);
        assertTrue("the read timeout ends the download", System.nanoTime() - start < TimeUnit.SECONDS.toNanos(8));
        assertFalse(f.exists());
        assertFalse(Thread.currentThread().isInterrupted());
    }

    // ---- interrupts ----

    private static void assertStopped(ThrowingCall call) throws Exception {
        Thread.currentThread().interrupt();
        try {
            call.run();
            fail("the interrupted call must throw");
        } catch (InterruptedException e) {
            assertFalse("the interrupt flag is clear", Thread.currentThread().isInterrupted());
        } finally {
            Thread.interrupted();
        }
    }

    private interface ThrowingCall {
        void run() throws Exception;
    }

    @Test
    public void anInterruptStopsAPackAndLeavesNoFile() throws Exception {
        write(new File(ws, "src/a.txt"), "a");
        assertStopped(() -> pack(ws, List.of("src"), false, 1 << 20));
        assertFalse(tarFile().exists());
    }

    @Test
    public void anInterruptStopsAnUnpack() throws Exception {
        File tar = new RawTar().file("a.txt", "a".getBytes(StandardCharsets.UTF_8)).end()
                .writeTo(new File(stage, "t.tar"));
        assertStopped(() -> unpack(ws, tar, false, 1));
    }

    @Test
    public void anInterruptStopsADownloadAndLeavesNoFile() throws Exception {
        String url = serve("hello".getBytes(StandardCharsets.UTF_8), 0);
        File f = new File(stage, "p.ref");
        assertStopped(() -> new VarroaCacheNode.Download(url, 4096).invoke(f, null));
        assertFalse(f.exists());
    }

    @Test
    public void anInterruptStopsAHash() throws Exception {
        write(new File(ws, "a.txt"), "hello\n");
        assertStopped(() -> hash(ws, "a.txt"));
    }

    // ---- hash ----

    private String hash(File dir, String... globs) throws Exception {
        return new VarroaCacheNode.Hash(ws.getPath(), List.of(globs)).invoke(dir, null);
    }

    @Test
    public void theFixedDigests() throws Exception {
        write(new File(ws, "a.txt"), "hello\n");
        assertEquals("92d36e47e600a4fd4718f6227a7460d07ae29106d06f5fb198e551f73e111933", hash(ws, "a.txt"));
        write(new File(ws, "b/c.txt"), "x");
        assertEquals("4a676c313d2d859b373cbf5a4dfee4a764e071aa36f277c6b68837e0c01c3f6c", hash(ws, "**/*.txt"));
        assertEquals("4a676c313d2d859b373cbf5a4dfee4a764e071aa36f277c6b68837e0c01c3f6c",
                hash(ws, "b/c.txt", "a.txt", "*.txt"));
        assertEquals("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", hash(ws, "*.lock"));
        assertEquals("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
                hash(new File(ws, "not-yet"), "*.txt"));
    }

    @Test
    public void aTmpDirectoryInAnyCaseIsLeftOutOfTheHash() throws Exception {
        write(new File(ws, "a.txt"), "hello\n");
        write(new File(ws, "cache@TMP/s.txt"), "secret");
        write(new File(ws, "b/Cache@Tmp/c/t.txt"), "deep");
        assertEquals("92d36e47e600a4fd4718f6227a7460d07ae29106d06f5fb198e551f73e111933", hash(ws, "**/*.txt"));
        assertTrue(VarroaCacheNode.belowTmpDirectory("b/Cache@Tmp/c/t.txt"));
        assertFalse(VarroaCacheNode.belowTmpDirectory("b/file@TMP"));
    }

    @Test
    public void theHashExcludeLeavesOutEachFileBelowATmpDirectoryOnly() throws Exception {
        write(new File(ws, "d@tmp/s.txt"), "s");
        write(new File(ws, "d@tmp/c/t.txt"), "t");
        write(new File(ws, "a/file@tmp"), "f");
        write(new File(ws, "keep.txt"), "k");
        org.apache.tools.ant.DirectoryScanner ds = new org.apache.tools.ant.DirectoryScanner();
        ds.setBasedir(ws);
        ds.setIncludes(new String[] {"**/*"});
        ds.setExcludes(new String[] {VarroaCacheNode.HASH_EXCLUDE});
        ds.setCaseSensitive(true);
        ds.setFollowSymlinks(false);
        ds.scan();
        List<String> included = new ArrayList<>();
        for (String f : ds.getIncludedFiles()) {
            included.add(f.replace(File.separatorChar, '/'));
        }
        included.sort(null);
        assertEquals(List.of("a/file@tmp", "keep.txt"), included);
    }

    @Test
    public void aRegularFileWhoseNameEndsWithTmpIsANormalFileInEachCase() throws Exception {
        write(new File(ws, "one/file@tmp"), "one");
        write(new File(ws, "two/file@TMP"), "two");
        write(new File(ws, "d@tmp/s"), "left out");
        Map<String, String> both = new LinkedHashMap<>();
        both.put("one/file@tmp", "one");
        both.put("two/file@TMP", "two");
        assertEquals(digest(both), hash(ws, "**/*"));
        write(new File(ws, "one/file@tmp"), "changed");
        both.put("one/file@tmp", "changed");
        assertEquals(digest(both), hash(ws, "**/*"));
    }

    @Test
    public void aTmpDirectoryThatTheUserCannotListIsLeftOutOfTheHash() throws Exception {
        Assume.assumeTrue("the file system has POSIX permissions", posix(ws));
        write(new File(ws, "a.txt"), "hello\n");
        write(new File(ws, "locked@tmp/secret.txt"), "secret");
        Path locked = ws.toPath().resolve("locked@tmp");
        Set<java.nio.file.attribute.PosixFilePermission> before = Files.getPosixFilePermissions(locked);
        Files.setPosixFilePermissions(locked, java.util.EnumSet.noneOf(java.nio.file.attribute.PosixFilePermission.class));
        try {
            Assume.assumeTrue("the test user cannot list the directory", locked.toFile().list() == null);
            assertEquals("92d36e47e600a4fd4718f6227a7460d07ae29106d06f5fb198e551f73e111933", hash(ws, "**/*"));
        } finally {
            Files.setPosixFilePermissions(locked, before);
        }
    }

    /** The digest of the hash step for files in UTF-8 byte order of their paths. */
    private static String digest(Map<String, String> files) {
        List<String> paths = new ArrayList<>(files.keySet());
        paths.sort(VarroaCacheNode::compareUtf8);
        java.security.MessageDigest md = VarroaCacheSupport.sha256();
        for (String p : paths) {
            byte[] content = files.get(p).getBytes(StandardCharsets.UTF_8);
            md.update(p.getBytes(StandardCharsets.UTF_8));
            md.update((byte) 0);
            md.update(java.nio.ByteBuffer.allocate(8).putLong(content.length).array());
            md.update(content);
        }
        return VarroaCacheSupport.hex(md.digest());
    }

    @Test
    public void aHashIsCaseSensitive() throws Exception {
        write(new File(ws, "A.TXT"), "x");
        assertEquals("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", hash(ws, "*.txt"));
    }

    @Test
    public void aLinkAndATmpDirectoryAreNotRead() throws Exception {
        write(new File(ws, "a.txt"), "hello\n");
        write(new File(ws, "x@tmp/s.txt"), "secret");
        write(new File(outside, "o.txt"), "outside");
        assumeLink(ws.toPath().resolve("linked"), outside.getPath());
        assumeLink(ws.toPath().resolve("l.txt"), "a.txt");
        assertEquals("92d36e47e600a4fd4718f6227a7460d07ae29106d06f5fb198e551f73e111933", hash(ws, "**/*.txt"));
    }

    @Test
    public void aHashOutsideTheWorkspaceIsRefused() {
        IOException e = assertThrows(IOException.class, () -> hash(outside, "*"));
        assertTrue(VarroaCacheNode.isRefusal(e));
    }

    @Test
    public void tooManyFilesFailTheHash() throws Exception {
        Path many = ws.toPath().resolve("many");
        Files.createDirectories(many);
        for (int i = 0; i <= 20_000; i++) {
            Files.write(many.resolve("f" + i), new byte[0]);
        }
        IOException e = assertThrows(IOException.class, () -> hash(ws, "many/*"));
        assertTrue(e.getMessage(), e.getMessage().contains("20000"));
    }

    @Test
    public void theUtf8OrderIsByteOrder() {
        List<String> names = new ArrayList<>(List.of("b", "a/z", "é", "a", "Z"));
        names.sort(VarroaCacheNode::compareUtf8);
        assertEquals(List.of("Z", "a", "a/z", "b", "é"), names);
    }
}
