package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Run;
import hudson.util.Secret;

import com.thoughtworks.xstream.XStreamException;

import java.io.ByteArrayOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collection;
import java.util.List;
import java.util.function.Predicate;

import jenkins.model.Jenkins;

/**
 * Searches a file of a run for the engine values of the run. A copy in one of these files means
 * that a script put the value into its own state, and Varroa then stores no state of the build.
 *
 * <p>The search finds the forms in which Jenkins writes a text: modified UTF-8 and UTF-16 of a Java
 * object, UTF-8, and UTF-8 with the escapes of XML. It does not find a value that a script encoded,
 * cut, or changed, and it ignores a value with fewer than {@value #MIN_LENGTH} characters.
 */
public final class RunStateSearch {

    /** The shortest value that the search uses. A shorter one is in almost each file. */
    static final int MIN_LENGTH = 8;

    private RunStateSearch() {
    }

    /**
     * Whether {@code content} holds an engine value of {@code run}. The caller reads the file first.
     * The run notes a value before a script gets it, so a file with a copy is newer than the note.
     */
    public static boolean stops(Run<?, ?> run, byte[] content) {
        Table table = EngineValues.tableOf(run);
        return table != null && table.isIn(content);
    }

    /**
     * The same test as {@link #stops}, which works after the run ended and its values are gone. It is
     * null for a run with nothing to search, so the caller reads no file for the search.
     */
    public static Predicate<byte[]> snapshot(Run<?, ?> run) {
        Table table = EngineValues.tableOf(run);
        return table == null || table.empty ? null : table::isIn;
    }

    /** Each form of one value, without the white space at both ends. A short value has none. */
    static List<byte[]> formsOf(String value) {
        String text = value.strip().trim();
        List<byte[]> forms = new ArrayList<>();
        if (text.length() < MIN_LENGTH) {
            return forms;
        }
        addForm(forms, modifiedUtf8(text));
        addForm(forms, text.getBytes(StandardCharsets.UTF_8));
        addForm(forms, text.getBytes(StandardCharsets.UTF_16BE));
        String xml = xmlText(text);
        if (xml != null) {
            addForm(forms, xml.getBytes(StandardCharsets.UTF_8));
            // An attribute also escapes these two characters.
            addForm(forms, xml.replace("\t", "&#x9;").replace("\n", "&#xa;").getBytes(StandardCharsets.UTF_8));
        }
        return forms;
    }

    private static void addForm(List<byte[]> forms, byte[] form) {
        for (byte[] known : forms) {
            if (Arrays.equals(known, form)) {
                return;
            }
        }
        forms.add(form);
    }

    /** The form of {@code DataOutput.writeUTF}, without its length. */
    private static byte[] modifiedUtf8(String text) {
        ByteArrayOutputStream out = new ByteArrayOutputStream(text.length() + 16);
        for (int i = 0; i < text.length(); i++) {
            char c = text.charAt(i);
            if (c >= 0x01 && c <= 0x7f) {
                out.write(c);
            } else if (c <= 0x7ff) {
                out.write(0xc0 | c >> 6);
                out.write(0x80 | c & 0x3f);
            } else {
                out.write(0xe0 | c >> 12);
                out.write(0x80 | c >> 6 & 0x3f);
                out.write(0x80 | c & 0x3f);
            }
        }
        return out.toByteArray();
    }

    /**
     * The text as the XML writer of Jenkins writes it. It is null for a text that this writer refuses,
     * such as one with the character 0, because no XML file of a build can then hold it.
     */
    private static String xmlText(String text) {
        try {
            String element = Jenkins.XSTREAM2.toXML(text);
            return element.substring(element.indexOf('>') + 1, element.lastIndexOf('<'));
        } catch (XStreamException e) {
            return null;
        }
    }

    /** The forms of many values, by their first two bytes, so one pass finds all of them. */
    static final class Table {

        private final byte[][][] byStart = new byte[1 << 16][][];
        private final boolean empty;

        Table(Collection<Secret> values) {
            boolean none = true;
            for (Secret value : values) {
                for (byte[] form : formsOf(value.getPlainText())) {
                    none = false;
                    int start = (form[0] & 0xff) << 8 | form[1] & 0xff;
                    byte[][] row = byStart[start];
                    row = row == null ? new byte[1][] : Arrays.copyOf(row, row.length + 1);
                    row[row.length - 1] = form;
                    byStart[start] = row;
                }
            }
            this.empty = none;
        }

        boolean isIn(byte[] content) {
            if (empty || content.length < 2) {
                return false;
            }
            int start = content[0] & 0xff;
            for (int i = 1; i < content.length; i++) {
                start = (start << 8 | content[i] & 0xff) & 0xffff;
                byte[][] row = byStart[start];
                if (row != null) {
                    for (byte[] form : row) {
                        int from = i - 1;
                        if (form.length <= content.length - from
                                && Arrays.equals(content, from, from + form.length, form, 0, form.length)) {
                            return true;
                        }
                    }
                }
            }
            return false;
        }
    }
}
