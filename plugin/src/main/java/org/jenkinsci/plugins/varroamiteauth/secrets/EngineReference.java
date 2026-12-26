package org.jenkinsci.plugins.varroamiteauth.secrets;

import java.io.Serializable;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;

/**
 * Names one value of the secrets engine: the read that gives it, and its path and field in
 * that read. The saved program of a build holds it in place of the value.
 *
 * <p>All values of one block are one read, so each reference holds the whole read. A resume then
 * reads one time for a block, and not one time for each value.
 */
public final class EngineReference implements Serializable {

    private static final long serialVersionUID = 1L;

    /** The plugin does not know the path of a declaration. */
    static final String NO_PATH = "";

    /** One read of one block, or of one declared credential. Two blocks with equal references have two reads. */
    static final class Read implements Serializable {

        private static final long serialVersionUID = 1L;

        final String id;
        /** Null for the read of a declaration. */
        final String engine;
        final String role;
        /** The id of a declaration, or null for a read that names a role. */
        final String credential;
        /** The literal user name of the declaration, or empty. */
        final String username;
        final String host;
        final boolean namesRun;
        private final LinkedHashMap<String, ArrayList<String>> fieldsByPath;

        Read(String engine, String role, Map<String, List<String>> fieldsByPath) {
            this(engine, role, null, "", "", false, fieldsByPath);
        }

        /**
         * The read of a declaration, for the host of its lookup. {@code namesRun} is the mark of the
         * first read, so a read after a restart gets the same host rule.
         */
        Read(String credential, String username, String host, boolean namesRun, List<String> fields) {
            this(null, null, credential, username, host, namesRun, Map.of(NO_PATH, fields));
        }

        private Read(String engine, String role, String credential, String username, String host,
                boolean namesRun, Map<String, List<String>> fieldsByPath) {
            this.id = UUID.randomUUID().toString();
            this.engine = engine;
            this.role = role;
            this.credential = credential;
            this.username = username;
            this.host = host;
            this.namesRun = namesRun;
            this.fieldsByPath = new LinkedHashMap<>();
            fieldsByPath.forEach((path, fields) -> this.fieldsByPath.put(path, new ArrayList<>(fields)));
        }

        Map<String, List<String>> fieldsByPath() {
            return new LinkedHashMap<>(fieldsByPath);
        }

        EngineReference reference(String path, String field) {
            return new EngineReference(this, path, field);
        }

        /** The reference of a field of a declaration. */
        EngineReference reference(String field) {
            return reference(NO_PATH, field);
        }

        /** Who asks, for the text of a refusal and of a wait. */
        String reader() {
            return credential == null ? SecretsReader.role(role) : SecretsReader.credential(credential);
        }
    }

    final Read read;
    final String path;
    final String field;

    private EngineReference(Read read, String path, String field) {
        this.read = read;
        this.path = path;
        this.field = field;
    }

    /** Names the read without its path, so a log line shows no path of the engine. */
    @Override
    public String toString() {
        return "EngineReference[" + (read.credential == null ? read.engine + "," + read.role : read.credential) + "]";
    }
}
