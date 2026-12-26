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

    /** One read of one block. Two blocks with equal references have two reads. */
    static final class Read implements Serializable {

        private static final long serialVersionUID = 1L;

        final String id;
        final String engine;
        final String role;
        private final LinkedHashMap<String, ArrayList<String>> fieldsByPath;

        Read(String engine, String role, Map<String, List<String>> fieldsByPath) {
            this.id = UUID.randomUUID().toString();
            this.engine = engine;
            this.role = role;
            this.fieldsByPath = new LinkedHashMap<>();
            fieldsByPath.forEach((path, fields) -> this.fieldsByPath.put(path, new ArrayList<>(fields)));
        }

        Map<String, List<String>> fieldsByPath() {
            return new LinkedHashMap<>(fieldsByPath);
        }

        EngineReference reference(String path, String field) {
            return new EngineReference(this, path, field);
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
        return "EngineReference[" + read.engine + "," + read.role + "]";
    }
}
