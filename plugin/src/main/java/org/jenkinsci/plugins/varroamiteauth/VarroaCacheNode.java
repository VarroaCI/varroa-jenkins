package org.jenkinsci.plugins.varroamiteauth;

import hudson.FilePath;
import hudson.remoting.VirtualChannel;
import hudson.util.DirScanner;
import hudson.util.FileVisitor;
import hudson.util.io.ArchiverFactory;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.File;
import java.io.FilterInputStream;
import java.io.FilterOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.io.Serializable;
import java.net.URI;
import java.net.URLConnection;
import java.nio.charset.StandardCharsets;
import java.nio.file.FileVisitResult;
import java.nio.file.Files;
import java.nio.file.InvalidPathException;
import java.nio.file.LinkOption;
import java.nio.file.NoSuchFileException;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.SimpleFileVisitor;
import java.nio.file.attribute.BasicFileAttributes;
import java.nio.file.attribute.FileTime;
import java.nio.file.attribute.PosixFilePermission;
import java.security.MessageDigest;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Deque;
import java.util.EnumSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import java.util.TreeSet;
import java.util.zip.GZIPInputStream;

import org.apache.tools.ant.DirectoryScanner;
import org.apache.tools.tar.TarConstants;
import org.apache.tools.tar.TarEntry;
import org.apache.tools.tar.TarInputStream;

import jenkins.MasterToSlaveFileCallable;

/**
 * The work of the pipeline build cache that runs on the node of the block:
 * the directory check, the download, the pack, the extract, and the hash.
 * The controller sends each callable its arguments and gets a small
 * result, so the bytes of a tarball never pass through the controller.
 * No callable starts a process.
 *
 * <p>Each loop tests the interrupt flag of its thread, so an abort stops
 * the work on a large file. {@link Stopped} marks an interrupt.
 * {@link java.io.InterruptedIOException} is not used for it, because a
 * socket timeout is one, and a timeout is not an abort.
 */
final class VarroaCacheNode {

    static final String NOT_IN_WORKSPACE = "the current directory is not in the workspace";

    /** Connect timeout of a download, read on the controller when the callable is made. */
    static volatile int connectMillis = 30_000;

    /** Read timeout of a download, read on the controller when the callable is made. */
    static volatile int readMillis = 120_000;

    /** A test hook that the pack calls after its directory check; {@code null} outside a test. */
    private static volatile Runnable packEnteredForTesting;

    private static final LinkOption NOFOLLOW = LinkOption.NOFOLLOW_LINKS;
    private static final String TMP_SUFFIX = "@tmp";

    /**
     * The exclude of the hash scan. It needs one segment below the
     * {@code @tmp} directory, so a regular file whose own name ends with
     * {@code @tmp} is a normal file.
     */
    static final String HASH_EXCLUDE = "**/*" + TMP_SUFFIX + "/*/**";
    private static final int BUFFER = 1 << 16;
    private static final int MAX_HASH_FILES = 20_000;

    private VarroaCacheNode() {
    }

    /** Sets the hook that the pack calls after its directory check. A test sets it and clears it with {@code null}. */
    static void setPackHookForTesting(Runnable hook) {
        packEnteredForTesting = hook;
    }

    // ---- Directory check ----

    /** The refusal of the directory check. */
    static final class NotInWorkspace extends IOException {
        private static final long serialVersionUID = 1L;

        NotInWorkspace() {
            super(NOT_IN_WORKSPACE);
        }
    }

    /** The marker of an interrupt in the node code. */
    static final class Stopped extends IOException {
        private static final long serialVersionUID = 1L;

        Stopped() {
            super("interrupted");
        }
    }

    /** The marker of a tarball above its byte limit. */
    static final class TooLarge extends IOException {
        private static final long serialVersionUID = 1L;

        TooLarge() {
            super("the tarball is above the limit");
        }
    }

    /**
     * The real path of the nearest ancestor of {@code p} that exists, the
     * path itself included, plus the segments that do not exist yet. An
     * ancestor that exists and is not a directory is a refusal.
     */
    static Path resolved(Path p) throws IOException {
        Path q = p.toAbsolutePath().normalize();
        Deque<Path> tail = new ArrayDeque<>();
        while (!Files.exists(q, NOFOLLOW)) {
            Path name = q.getFileName();
            Path parent = q.getParent();
            if (name == null || parent == null) {
                throw new NotInWorkspace();
            }
            tail.addFirst(name);
            q = parent;
        }
        // Files.isDirectory follows a link here on purpose: the real path
        // of a link to a directory is the directory.
        if (!Files.isDirectory(q)) {
            throw new NotInWorkspace();
        }
        Path r = q.toRealPath();
        for (Path t : tail) {
            r = r.resolve(t.toString());
        }
        return r;
    }

    /**
     * Refuses a current directory whose resolved form is not the resolved
     * workspace or a path below it, and one with a segment below the
     * workspace that ends with {@code @tmp}.
     */
    static void checkDir(File dir, String workspace) throws IOException {
        Path w;
        Path d;
        try {
            w = resolved(Paths.get(workspace));
            d = resolved(dir.toPath());
        } catch (InvalidPathException e) {
            throw new NotInWorkspace();
        }
        if (!d.startsWith(w)) {
            throw new NotInWorkspace();
        }
        for (Path seg : w.relativize(d)) {
            if (tmpName(seg.toString())) {
                throw new NotInWorkspace();
            }
        }
    }

    /**
     * Reports whether {@code t} or one of its causes is the refusal of the
     * directory check. A remote call can wrap the exception of a callable,
     * so a caller never tests the top exception alone.
     */
    static boolean isRefusal(Throwable t) {
        for (Throwable c = t; c != null; c = c.getCause()) {
            if (c instanceof NotInWorkspace) {
                return true;
            }
            if (c.getCause() == c) {
                break;
            }
        }
        return false;
    }

    /** {@code true} when a name ends with {@code @tmp} in any letter case, because a file system can ignore case. */
    static boolean tmpName(String name) {
        return name.toLowerCase(Locale.ROOT).endsWith(TMP_SUFFIX);
    }

    /**
     * The direct child {@code seg} of {@code parent}. A segment that the file
     * system reads in another way, for example a drive prefix such as
     * {@code D:x} on Windows, resolves to another place, so it is refused.
     */
    static Path child(Path parent, String seg) throws IOException {
        Path c;
        try {
            c = parent.resolve(seg);
        } catch (InvalidPathException e) {
            throw new IOException("a name segment is not valid", e);
        }
        Path name = c.getFileName();
        if (!parent.equals(c.getParent()) || name == null || !name.toString().equals(seg)) {
            throw new IOException("a name segment is not valid");
        }
        return c;
    }

    /**
     * {@code true} only for a directory that is not a symbolic link and not
     * a reparse point of another kind, such as an NTFS junction. A missing
     * file gives {@code false}.
     */
    static boolean plainDirectory(Path p) throws IOException {
        BasicFileAttributes a;
        try {
            a = Files.readAttributes(p, BasicFileAttributes.class, NOFOLLOW);
        } catch (NoSuchFileException e) {
            return false;
        }
        return a.isDirectory() && !a.isSymbolicLink() && !a.isOther();
    }

    static void checkInterrupt() throws Stopped {
        if (Thread.currentThread().isInterrupted()) {
            throw new Stopped();
        }
    }

    /**
     * Turns an {@link IOException} of an interrupted callable into an
     * {@link InterruptedException}, and clears the interrupt flag. Returns
     * {@code null} for each other fault.
     */
    static InterruptedException stopped(IOException e) {
        boolean marked = false;
        for (Throwable c = e; c != null; c = c.getCause()) {
            if (c instanceof Stopped) {
                marked = true;
                break;
            }
            if (c.getCause() == c) {
                break;
            }
        }
        if (marked || Thread.currentThread().isInterrupted()) {
            Thread.interrupted();
            InterruptedException x = new InterruptedException("the cache work was interrupted");
            x.initCause(e);
            return x;
        }
        return null;
    }

    private static boolean causedBy(Throwable t, Class<? extends Throwable> type) {
        for (Throwable c = t; c != null; c = c.getCause()) {
            if (type.isInstance(c)) {
                return true;
            }
            if (c.getCause() == c) {
                break;
            }
        }
        return false;
    }

    private static void deleteQuietly(File f) {
        try {
            Files.deleteIfExists(f.toPath());
        } catch (IOException | InvalidPathException e) {
            // The staging directory goes away with the step; a file that
            // stays here is removed with it.
        }
    }

    /** Runs the directory check on the node. */
    static final class CheckDir extends MasterToSlaveFileCallable<Void> {
        private static final long serialVersionUID = 1L;

        private final String workspace;

        CheckDir(String workspace) {
            this.workspace = workspace;
        }

        @Override
        public Void invoke(File dir, VirtualChannel channel) throws IOException {
            checkDir(dir, workspace);
            return null;
        }
    }

    // ---- Download ----

    /**
     * Downloads a URL to the file of the callable and returns its length.
     * A body above the limit deletes the file and fails: the download never
     * cuts a body short and keeps it.
     */
    static final class Download extends MasterToSlaveFileCallable<Long> {
        private static final long serialVersionUID = 1L;

        private final String url;
        private final long limit;
        private final int connectTimeout;
        private final int readTimeout;

        Download(String url, long limit) {
            this(url, limit, connectMillis, readMillis);
        }

        Download(String url, long limit, int connectTimeout, int readTimeout) {
            this.url = url;
            this.limit = limit;
            this.connectTimeout = connectTimeout;
            this.readTimeout = readTimeout;
        }

        @Override
        public Long invoke(File f, VirtualChannel channel) throws IOException, InterruptedException {
            try {
                checkInterrupt();
                File parent = f.getParentFile();
                if (parent != null) {
                    Files.createDirectories(parent.toPath());
                }
                URI uri;
                try {
                    uri = URI.create(url);
                } catch (IllegalArgumentException e) {
                    throw new IOException("the URL is not valid", e);
                }
                String scheme = uri.getScheme();
                if (scheme == null || !("http".equalsIgnoreCase(scheme) || "https".equalsIgnoreCase(scheme))) {
                    throw new IOException("the URL is not valid");
                }
                URLConnection conn = uri.toURL().openConnection();
                conn.setConnectTimeout(connectTimeout);
                conn.setReadTimeout(readTimeout);
                long count = 0;
                byte[] buf = new byte[BUFFER];
                try (InputStream in = conn.getInputStream();
                        OutputStream out = Files.newOutputStream(f.toPath())) {
                    int n;
                    while ((n = in.read(buf)) >= 0) {
                        checkInterrupt();
                        count += n;
                        if (count > limit) {
                            throw new IOException("the body is above the limit of " + limit + " bytes");
                        }
                        out.write(buf, 0, n);
                    }
                }
                return count;
            } catch (IOException e) {
                deleteQuietly(f);
                InterruptedException s = stopped(e);
                if (s != null) {
                    throw s;
                }
                throw e;
            }
        }
    }

    // ---- Pack ----

    /** Counts the bytes of the tarball and fails above the limit. */
    static final class Limit extends FilterOutputStream {
        private final long max;
        private long count;
        private boolean exceeded;

        Limit(OutputStream out, long max) {
            super(out);
            this.max = max;
        }

        @Override
        public void write(int b) throws IOException {
            checkInterrupt();
            add(1);
            out.write(b);
        }

        @Override
        public void write(byte[] b, int off, int len) throws IOException {
            checkInterrupt();
            add(len);
            out.write(b, off, len);
        }

        private void add(long n) throws TooLarge {
            count += n;
            if (count > max) {
                exceeded = true;
                throw new TooLarge();
            }
        }

        /**
         * {@code true} after a write went above the limit. The tar archiver
         * closes its entry in a {@code finally} block, and that close can
         * replace the {@link TooLarge} exception, so the pack reads this
         * flag and not only the exception.
         */
        boolean exceeded() {
            return exceeded;
        }
    }

    /**
     * Walks the walk names below the current directory. A name is a
     * literal name, never a pattern. The walk does not follow a symbolic
     * link, stores each link, and leaves out each directory whose name
     * ends with {@code @tmp}.
     */
    static final class Walk extends DirScanner {
        private static final long serialVersionUID = 1L;

        private final ArrayList<String> names;

        Walk(List<String> names) {
            this.names = new ArrayList<>(names);
        }

        @Override
        public void scan(File dir, FileVisitor visitor) throws IOException {
            Path base = dir.toPath();
            for (String name : names) {
                checkInterrupt();
                Path start = existing(base, name);
                if (start != null) {
                    Files.walkFileTree(start, new TreeVisitor(base, visitor));
                }
            }
        }

        /**
         * The path of a name, or {@code null} when the name does not exist. A
         * segment that is not a direct child of its parent, a parent that is
         * not a plain directory, and a segment whose name on the disk ends with
         * {@code @tmp} make a name that does not exist.
         */
        private static Path existing(Path base, String name) {
            String[] segs = name.split("/", -1);
            for (String s : segs) {
                if (tmpName(s)) {
                    return null;
                }
            }
            Path p = base;
            try {
                for (int i = 0; i < segs.length - 1; i++) {
                    p = child(p, segs[i]);
                    if (!plainDirectory(p) || reportedTmpName(p)) {
                        return null;
                    }
                }
                p = child(p, segs[segs.length - 1]);
                if (!Files.exists(p, NOFOLLOW) || reportedTmpName(p)) {
                    return null;
                }
            } catch (IOException e) {
                return null;
            }
            return p;
        }

        /**
         * {@code true} on Windows when the name that the file system reports
         * for an existing path ends with {@code @tmp}. A short name (an 8.3
         * alias) of a temporary directory reports its long name here. On
         * another platform the answer is {@code false} at once: a no-follow
         * real path can list the parent directories, and it fails below a
         * directory that the agent user can search and cannot list. The case
         * rule of {@link #tmpName} covers a file system that only ignores case.
         */
        private static boolean reportedTmpName(Path p) throws IOException {
            if (File.separatorChar != '\\') {
                return false;
            }
            Path name = p.toRealPath(NOFOLLOW).getFileName();
            return name != null && tmpName(name.toString());
        }
    }

    private static final class TreeVisitor extends SimpleFileVisitor<Path> {
        private final Path base;
        private final FileVisitor visitor;

        TreeVisitor(Path base, FileVisitor visitor) {
            this.base = base;
            this.visitor = visitor;
        }

        @Override
        public FileVisitResult preVisitDirectory(Path d, BasicFileAttributes attrs) throws IOException {
            checkInterrupt();
            if (attrs.isOther()) {
                // A reparse point that is not a symbolic link, such as an
                // NTFS junction, is not stored and not walked.
                return FileVisitResult.SKIP_SUBTREE;
            }
            Path name = d.getFileName();
            if (name != null && tmpName(name.toString())) {
                return FileVisitResult.SKIP_SUBTREE;
            }
            visitor.visit(d.toFile(), rel(d));
            return FileVisitResult.CONTINUE;
        }

        @Override
        public FileVisitResult visitFile(Path f, BasicFileAttributes attrs) throws IOException {
            checkInterrupt();
            if (attrs.isSymbolicLink()) {
                visitor.visitSymlink(f.toFile(), Files.readSymbolicLink(f).toString(), rel(f));
            } else if (attrs.isRegularFile()) {
                visitor.visit(f.toFile(), rel(f));
            }
            return FileVisitResult.CONTINUE;
        }

        @Override
        public FileVisitResult visitFileFailed(Path f, IOException e) throws IOException {
            // The walk opens a directory before preVisitDirectory, so a reparse
            // point that it cannot open, such as a junction with no target,
            // arrives here. Such a path is not stored. Each other fault ends
            // the pack.
            BasicFileAttributes attrs;
            try {
                attrs = Files.readAttributes(f, BasicFileAttributes.class, NOFOLLOW);
            } catch (IOException second) {
                throw e;
            }
            if (attrs.isOther()) {
                return FileVisitResult.CONTINUE;
            }
            throw e;
        }

        private String rel(Path p) {
            return base.relativize(p).toString().replace(File.separatorChar, '/');
        }
    }

    /** The result of a pack. */
    static final class PackResult implements Serializable {
        private static final long serialVersionUID = 1L;

        static final String PACKED = "packed";
        static final String NONE = "none";
        static final String LARGE = "large";

        final String status;
        final long size;
        final int entries;

        PackResult(String status, long size, int entries) {
            this.status = status;
            this.size = size;
            this.entries = entries;
        }
    }

    /** Packs the walk names of the current directory into the staged tarball with the tar archiver of core. */
    static final class Pack extends MasterToSlaveFileCallable<PackResult> {
        private static final long serialVersionUID = 1L;

        private final String workspace;
        private final ArrayList<String> names;
        private final boolean gzip;
        private final long maxBytes;
        private final String tarPath;

        Pack(String workspace, List<String> names, boolean gzip, long maxBytes, String tarPath) {
            this.workspace = workspace;
            this.names = new ArrayList<>(names);
            this.gzip = gzip;
            this.maxBytes = maxBytes;
            this.tarPath = tarPath;
        }

        @Override
        public PackResult invoke(File dir, VirtualChannel channel) throws IOException, InterruptedException {
            File tar = new File(tarPath);
            Limit limit = null;
            try {
                checkDir(dir, workspace);
                Runnable hook = packEnteredForTesting;
                if (hook != null) {
                    hook.run();
                }
                if (!dir.isDirectory()) {
                    return new PackResult(PackResult.NONE, 0, 0);
                }
                File parent = tar.getParentFile();
                if (parent != null) {
                    Files.createDirectories(parent.toPath());
                }
                int entries;
                try (Limit out = new Limit(new BufferedOutputStream(Files.newOutputStream(tar.toPath()), BUFFER),
                        maxBytes)) {
                    limit = out;
                    entries = new FilePath(dir).archive(gzip ? ArchiverFactory.TARGZ : ArchiverFactory.TAR,
                            out, new Walk(names));
                }
                if (entries == 0) {
                    deleteQuietly(tar);
                    return new PackResult(PackResult.NONE, 0, 0);
                }
                return new PackResult(PackResult.PACKED, tar.length(), entries);
            } catch (IOException e) {
                deleteQuietly(tar);
                InterruptedException s = stopped(e);
                if (s != null) {
                    throw s;
                }
                if ((limit != null && limit.exceeded()) || causedBy(e, TooLarge.class)) {
                    return new PackResult(PackResult.LARGE, 0, 0);
                }
                throw e;
            } catch (InterruptedException e) {
                deleteQuietly(tar);
                throw e;
            }
        }
    }

    // ---- Extract ----

    /**
     * Counts the bytes of tar data that the tar stream reads, and the
     * position after the last byte that is not zero.
     */
    static final class Tail extends FilterInputStream {
        private long count;
        private long lastNonZeroEnd;

        Tail(InputStream in) {
            super(in);
        }

        @Override
        public int read() throws IOException {
            checkInterrupt();
            int v = in.read();
            if (v >= 0) {
                if (v != 0) {
                    lastNonZeroEnd = count + 1;
                }
                count++;
            }
            return v;
        }

        @Override
        public int read(byte[] b, int off, int len) throws IOException {
            checkInterrupt();
            int n = in.read(b, off, len);
            if (n > 0) {
                for (int i = n - 1; i >= 0; i--) {
                    if (b[off + i] != 0) {
                        lastNonZeroEnd = count + i + 1;
                        break;
                    }
                }
                count += n;
            }
            return n;
        }

        @Override
        public long skip(long n) throws IOException {
            byte[] buf = new byte[(int) Math.min(Math.max(n, 1), BUFFER)];
            long left = n;
            while (left > 0) {
                int r = read(buf, 0, (int) Math.min(left, buf.length));
                if (r < 0) {
                    break;
                }
                left -= r;
            }
            return n - left;
        }

        @Override
        public boolean markSupported() {
            return false;
        }

        long count() {
            return count;
        }

        long lastNonZeroEnd() {
            return lastNonZeroEnd;
        }
    }

    private enum Kind { DIR, LINK, FILE }

    /**
     * Extracts the staged tarball into the current directory with its own
     * code. {@code FilePath.untar} writes through a symbolic link that is in
     * the destination, so it is not used. Each refusal is an
     * {@link IOException}.
     */
    static final class Unpack extends MasterToSlaveFileCallable<Void> {
        private static final long serialVersionUID = 1L;

        private final String workspace;
        private final String tarPath;
        private final boolean gzip;
        private final int entries;

        Unpack(String workspace, String tarPath, boolean gzip, int entries) {
            this.workspace = workspace;
            this.tarPath = tarPath;
            this.gzip = gzip;
            this.entries = entries;
        }

        @Override
        public Void invoke(File dir, VirtualChannel channel) throws IOException, InterruptedException {
            try {
                checkDir(dir, workspace);
                Path base = dir.toPath();
                Files.createDirectories(base);
                boolean posix = base.getFileSystem().supportedFileAttributeViews().contains("posix");
                try (InputStream raw = new BufferedInputStream(Files.newInputStream(Paths.get(tarPath)), BUFFER);
                        Tail tail = new Tail(gzip ? new GZIPInputStream(raw, BUFFER) : raw);
                        TarInputStream tar = new TarInputStream(tail, 512, 512)) {
                    int seen = 0;
                    long mark = 0;
                    byte[] buf = new byte[BUFFER];
                    TarEntry e;
                    while ((e = tar.getNextEntry()) != null) {
                        checkInterrupt();
                        if (seen >= entries) {
                            throw new IOException("the tarball has more entries than the pointer records");
                        }
                        seen++;
                        extractOne(base, tar, e, posix);
                        while (tar.read(buf, 0, buf.length) >= 0) {
                            checkInterrupt();
                        }
                        mark = tail.count();
                    }
                    if (seen != entries) {
                        throw new IOException("the tarball has " + seen + " entries, the pointer records " + entries);
                    }
                    while (tail.read(buf, 0, buf.length) >= 0) {
                        // Reads the end of the tar data, which must be zero bytes.
                    }
                    if (tail.count() - mark < 1024 || tail.lastNonZeroEnd() > mark || tail.count() % 512 != 0) {
                        throw new IOException("the tarball has no complete end marker");
                    }
                }
                return null;
            } catch (InvalidPathException e) {
                throw new IOException("a tarball entry has a name that is not valid", e);
            } catch (IOException e) {
                InterruptedException s = stopped(e);
                if (s != null) {
                    throw s;
                }
                throw e;
            }
        }

        private static void extractOne(Path base, TarInputStream tar, TarEntry e, boolean posix) throws IOException {
            String name = e.getName();
            if (name == null || name.isEmpty() || name.startsWith("/") || name.indexOf('\\') >= 0
                    || name.indexOf('\0') >= 0) {
                throw new IOException("a tarball entry has a name that is not valid");
            }
            boolean trailing = name.endsWith("/");
            while (name.endsWith("/")) {
                name = name.substring(0, name.length() - 1);
            }
            if (name.isEmpty()) {
                throw new IOException("a tarball entry has a name that is not valid");
            }
            String[] segs = name.split("/", -1);
            for (String s : segs) {
                if (s.isEmpty() || ".".equals(s) || "..".equals(s)) {
                    throw new IOException("a tarball entry has a name that is not valid");
                }
            }
            byte flag = e.getLinkFlag();
            Kind kind;
            if (flag == TarConstants.LF_DIR) {
                kind = Kind.DIR;
            } else if (flag == TarConstants.LF_SYMLINK) {
                kind = Kind.LINK;
            } else if (flag == TarConstants.LF_NORMAL || flag == TarConstants.LF_OLDNORM) {
                kind = Kind.FILE;
            } else {
                throw new IOException("a tarball entry has a kind that is not a directory, a file, or a link");
            }
            if (trailing && kind != Kind.DIR) {
                throw new IOException("a tarball entry has a name that is not valid");
            }
            Path p = base;
            for (int i = 0; i < segs.length - 1; i++) {
                p = child(p, segs[i]);
                if (Files.isSymbolicLink(p)) {
                    throw new IOException("a tarball entry is below a symbolic link");
                }
                if (!Files.exists(p, NOFOLLOW)) {
                    Files.createDirectory(p);
                } else if (!plainDirectory(p)) {
                    throw new IOException("a tarball entry is below a file that is not a directory");
                }
            }
            Path t = child(p, segs[segs.length - 1]);
            boolean there = Files.exists(t, NOFOLLOW);
            boolean isDir = there && plainDirectory(t);
            switch (kind) {
                case DIR:
                    if (there && !isDir) {
                        throw new IOException("a tarball directory entry meets a file that is not a directory");
                    }
                    if (!there) {
                        Files.createDirectory(t);
                    }
                    break;
                case LINK:
                    if (isDir) {
                        throw new IOException("a tarball link entry meets a directory");
                    }
                    if (there) {
                        Files.delete(t);
                    }
                    Files.createSymbolicLink(t, Paths.get(e.getLinkName()));
                    break;
                default:
                    if (isDir) {
                        throw new IOException("a tarball file entry meets a directory");
                    }
                    if (there) {
                        Files.delete(t);
                    }
                    Files.copy(tar, t);
                    Files.setLastModifiedTime(t, FileTime.fromMillis(e.getModTime().getTime()));
                    if (posix) {
                        Files.setPosixFilePermissions(t, permissions(e.getMode() & 0777));
                    }
                    break;
            }
        }
    }

    /** The POSIX permission set of the nine permission bits. */
    static Set<PosixFilePermission> permissions(int mode) {
        Set<PosixFilePermission> s = EnumSet.noneOf(PosixFilePermission.class);
        PosixFilePermission[] order = {
            PosixFilePermission.OTHERS_EXECUTE, PosixFilePermission.OTHERS_WRITE, PosixFilePermission.OTHERS_READ,
            PosixFilePermission.GROUP_EXECUTE, PosixFilePermission.GROUP_WRITE, PosixFilePermission.GROUP_READ,
            PosixFilePermission.OWNER_EXECUTE, PosixFilePermission.OWNER_WRITE, PosixFilePermission.OWNER_READ,
        };
        for (int i = 0; i < order.length; i++) {
            if ((mode & (1 << i)) != 0) {
                s.add(order[i]);
            }
        }
        return s;
    }

    // ---- Hash ----

    /**
     * Hashes the files that the globs match below the current directory.
     * The match is case sensitive, has no default excludes, does not go
     * through a symbolic link, and leaves out each {@code @tmp} directory.
     */
    static final class Hash extends MasterToSlaveFileCallable<String> {
        private static final long serialVersionUID = 1L;

        private final String workspace;
        private final ArrayList<String> globs;

        Hash(String workspace, List<String> globs) {
            this.workspace = workspace;
            this.globs = new ArrayList<>(globs);
        }

        @Override
        public String invoke(File dir, VirtualChannel channel) throws IOException, InterruptedException {
            try {
                checkDir(dir, workspace);
                MessageDigest md = VarroaCacheSupport.sha256();
                if (!dir.isDirectory()) {
                    return VarroaCacheSupport.hex(md.digest());
                }
                // The real path keeps a current directory that is a link
                // inside the workspace from becoming no base directory.
                File basedir = dir.toPath().toRealPath().toFile();
                DirectoryScanner ds = new DirectoryScanner();
                ds.setBasedir(basedir);
                ds.setIncludes(globs.toArray(new String[0]));
                ds.setExcludes(new String[] {HASH_EXCLUDE});
                ds.setCaseSensitive(true);
                ds.setFollowSymlinks(false);
                ds.scan();
                checkInterrupt();
                TreeSet<String> paths = new TreeSet<>(VarroaCacheNode::compareUtf8);
                for (String f : ds.getIncludedFiles()) {
                    String path = f.replace(File.separatorChar, '/');
                    // The exclude pattern matches with case. A directory that
                    // ends with @tmp in another letter case is left out here.
                    // The scanner reports a directory that it cannot list as a
                    // file, so such an @tmp directory is left out here too.
                    if (!belowTmpDirectory(path) && !tmpDirectory(basedir.toPath(), path)) {
                        paths.add(path);
                    }
                }
                if (paths.size() > MAX_HASH_FILES) {
                    throw new IOException("the globs match more than " + MAX_HASH_FILES + " files");
                }
                byte[] buf = new byte[BUFFER];
                for (String p : paths) {
                    checkInterrupt();
                    Path f = basedir.toPath().resolve(p);
                    long length = Files.size(f);
                    md.update(p.getBytes(StandardCharsets.UTF_8));
                    md.update((byte) 0);
                    for (int i = 7; i >= 0; i--) {
                        md.update((byte) (length >>> (i * 8)));
                    }
                    long read = 0;
                    try (InputStream in = Files.newInputStream(f, NOFOLLOW)) {
                        int n;
                        while ((n = in.read(buf)) >= 0) {
                            checkInterrupt();
                            md.update(buf, 0, n);
                            read += n;
                        }
                    }
                    if (read != length) {
                        throw new IOException("the file " + p + " changed while the step read it");
                    }
                }
                return VarroaCacheSupport.hex(md.digest());
            } catch (IOException e) {
                InterruptedException s = stopped(e);
                if (s != null) {
                    throw s;
                }
                throw e;
            }
        }
    }

    /** {@code true} when a parent segment of a relative path ends with {@code @tmp} in any letter case. */
    static boolean belowTmpDirectory(String path) {
        String[] segs = path.split("/", -1);
        for (int i = 0; i < segs.length - 1; i++) {
            if (tmpName(segs[i])) {
                return true;
            }
        }
        return false;
    }

    /**
     * {@code true} when the last segment of a matched path ends with
     * {@code @tmp} in any letter case and the path is a directory, read with
     * no link followed. A regular file with that name gives {@code false}. A
     * failed attribute read gives {@code false}, so the read of the hash
     * reports the error.
     */
    static boolean tmpDirectory(Path base, String path) {
        int slash = path.lastIndexOf('/');
        if (!tmpName(slash < 0 ? path : path.substring(slash + 1))) {
            return false;
        }
        try {
            return Files.readAttributes(base.resolve(path), BasicFileAttributes.class, NOFOLLOW).isDirectory();
        } catch (IOException | InvalidPathException e) {
            return false;
        }
    }

    /** Compares two texts by their UTF-8 bytes, unsigned. */
    static int compareUtf8(String a, String b) {
        byte[] x = a.getBytes(StandardCharsets.UTF_8);
        byte[] y = b.getBytes(StandardCharsets.UTF_8);
        int n = Math.min(x.length, y.length);
        for (int i = 0; i < n; i++) {
            int c = Integer.compare(x[i] & 0xff, y[i] & 0xff);
            if (c != 0) {
                return c;
            }
        }
        return Integer.compare(x.length, y.length);
    }
}
