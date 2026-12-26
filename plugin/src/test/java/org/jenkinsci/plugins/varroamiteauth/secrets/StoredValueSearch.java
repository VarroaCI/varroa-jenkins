package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.util.Secret;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.FileVisitResult;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.SimpleFileVisitor;
import java.nio.file.attribute.BasicFileAttributes;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import java.util.zip.GZIPInputStream;

/**
 * Searches bytes and directories for known values: the forms of {@link RunStateSearch}, Base64, the
 * encrypted form of Jenkins, and each of them in gzip data.
 */
final class StoredValueSearch {

    private static final Pattern ENCRYPTED = Pattern.compile("\\{[A-Za-z0-9+/]{20,}={0,2}\\}");

    private final List<String> values;
    private final List<byte[]> forms = new ArrayList<>();

    /** Searches each value, and each long line of it. */
    StoredValueSearch(String... values) {
        this.values = new ArrayList<>();
        for (String value : values) {
            this.values.add(value.strip());
            value.lines().filter(line -> line.length() >= RunStateSearch.MIN_LENGTH).forEach(this.values::add);
        }
        for (String value : this.values) {
            forms.addAll(RunStateSearch.formsOf(value));
            forms.add(Base64.getEncoder().withoutPadding().encode(value.getBytes(StandardCharsets.UTF_8)));
            forms.add(value.replace("\n", "\\n").replace("\"", "\\\"").getBytes(StandardCharsets.UTF_8));
        }
        Base64.Encoder encoder = Base64.getEncoder().withoutPadding();
        for (String value : values) {
            forms.add(encoder.encode(value.getBytes(StandardCharsets.UTF_8)));
        }
    }

    boolean isIn(byte[] content) {
        String text = new String(content, StandardCharsets.ISO_8859_1);
        for (byte[] form : forms) {
            if (text.contains(new String(form, StandardCharsets.ISO_8859_1))) {
                return true;
            }
        }
        Matcher encrypted = ENCRYPTED.matcher(text);
        while (encrypted.find()) {
            Secret secret = Secret.decrypt(encrypted.group());
            if (secret != null && values.stream().anyMatch(secret.getPlainText()::contains)) {
                return true;
            }
        }
        if (content.length > 2 && content[0] == 0x1f && (content[1] & 0xff) == 0x8b) {
            byte[] raw = gunzip(content);
            return raw.length > 0 && isIn(raw);
        }
        return false;
    }

    /** What the data holds. A file that a writer still has open can end too early. */
    static byte[] gunzip(byte[] content) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        try (GZIPInputStream in = new GZIPInputStream(new ByteArrayInputStream(content))) {
            byte[] part = new byte[8192];
            for (int n = in.read(part); n >= 0; n = in.read(part)) {
                out.write(part, 0, n);
            }
        } catch (IOException e) {
            // The bytes before the end are searched.
        }
        return out.toByteArray();
    }

    /** The files below {@code root} that hold a value. */
    List<Path> filesIn(Path root) throws IOException {
        List<Path> hits = new ArrayList<>();
        Files.walkFileTree(root, new SimpleFileVisitor<>() {
            @Override
            public FileVisitResult visitFile(Path file, BasicFileAttributes attrs) throws IOException {
                if (attrs.isRegularFile() && isIn(Files.readAllBytes(file))) {
                    hits.add(file);
                }
                return FileVisitResult.CONTINUE;
            }

            @Override
            public FileVisitResult visitFileFailed(Path file, IOException e) {
                return FileVisitResult.CONTINUE;
            }
        });
        return hits;
    }
}
