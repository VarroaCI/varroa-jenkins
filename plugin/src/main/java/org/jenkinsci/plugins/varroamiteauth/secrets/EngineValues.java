package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.google.common.collect.MapMaker;

import hudson.model.Run;
import hudson.util.Secret;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collection;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.ConcurrentMap;

/**
 * The values of the secrets engine that the live runs of this process got. They are in memory
 * only. A run keeps each value until its end, also after the block closed, because the state of
 * the run can hold a copy until then.
 *
 * <p>{@link RunStateSearch} searches the state of a run for these values, and
 * {@link EnginePickleFactory} writes a reference in their place.
 */
public final class EngineValues {

    /** The values of one run, by their external id. */
    private static final ConcurrentMap<String, Held> RUNS = new ConcurrentHashMap<>();

    /** Finds the reference of a Secret object. The keys are weak and compare by identity. */
    private static final ConcurrentMap<Secret, EngineReference> REFERENCES = new MapMaker().weakKeys().makeMap();

    /** Finds the references of the mask of a block, by the identity of its pattern. */
    private static final ConcurrentMap<Secret, List<EngineReference>> MASKS = new MapMaker().weakKeys().makeMap();

    private EngineValues() {
    }

    /** What one run got. The object is its own lock. */
    private static final class Held {
        /** By text, so a loop that reads one value again adds nothing. */
        private final Map<String, Secret> values = new LinkedHashMap<>();
        private final Map<String, EngineReference> references = new LinkedHashMap<>();
        private final Set<String> warned = new HashSet<>();
        private RunStateSearch.Table table;
    }

    private static Held heldOf(Run<?, ?> run) {
        return RUNS.computeIfAbsent(run.getExternalizableId(), id -> new Held());
    }

    /**
     * Notes a value of {@code run} before a consumer gets it. The first value of the run saves the
     * mark of the run first. When the save fails, the method throws, it notes nothing, and the
     * caller must not use the value.
     */
    public static void add(Run<?, ?> run, EngineReference reference, Secret value) throws IOException {
        Held held = heldOf(run);
        synchronized (held) {
            VarroaSecretsMark.saveRead(run);
            String text = value.getPlainText();
            if (held.values.putIfAbsent(text, value) == null) {
                held.table = null;
            }
            held.references.put(text, reference);
        }
        REFERENCES.put(value, reference);
    }

    /** Notes that {@code pattern} is a mask that holds only values of {@code references}. */
    static void addMask(Secret pattern, Collection<EngineReference> references) {
        MASKS.put(pattern, List.copyOf(references));
    }

    /** The reference of this Secret object, when it is a value that {@link #add} noted. */
    public static Optional<EngineReference> referenceOf(Secret value) {
        return Optional.ofNullable(REFERENCES.get(value));
    }

    /** The references of this Secret object, when it is a mask that {@link #addMask} noted. */
    static Optional<List<EngineReference>> maskOf(Secret pattern) {
        return Optional.ofNullable(MASKS.get(pattern));
    }

    /** Each value that {@code run} got in this process. */
    public static Collection<Secret> of(Run<?, ?> run) {
        Held held = RUNS.get(run.getExternalizableId());
        if (held == null) {
            return List.of();
        }
        synchronized (held) {
            return new ArrayList<>(held.values.values());
        }
    }

    /** The newest reference of each value of {@code run}, by the text of the value. */
    static Map<String, EngineReference> referencesOf(Run<?, ?> run) {
        Held held = RUNS.get(run.getExternalizableId());
        if (held == null) {
            return Map.of();
        }
        synchronized (held) {
            return new LinkedHashMap<>(held.references);
        }
    }

    /** The references of each live run, by the text of the value. */
    static Map<String, EngineReference> referencesOfAll() {
        Map<String, EngineReference> all = new LinkedHashMap<>();
        for (Held held : RUNS.values()) {
            synchronized (held) {
                all.putAll(held.references);
            }
        }
        return all;
    }

    /**
     * Whether {@code role} is a value that {@code run} got. A role that already gave a value to the run
     * is a name that the script had before, so it does not count. A short text does not count too.
     */
    static boolean isValue(Run<?, ?> run, String role) {
        String text = role.strip();
        Map<String, EngineReference> references = referencesOf(run);
        return text.length() >= RunStateSearch.MIN_LENGTH
                && references.keySet().stream().anyMatch(value -> value.strip().equals(text))
                && references.values().stream().noneMatch(reference -> reference.read.role.equals(role));
    }

    /** The search table of the values of {@code run}, or null when the run got no value. */
    static RunStateSearch.Table tableOf(Run<?, ?> run) {
        Held held = RUNS.get(run.getExternalizableId());
        if (held == null) {
            return null;
        }
        synchronized (held) {
            if (held.table == null) {
                held.table = new RunStateSearch.Table(held.values.values());
            }
            return held.table;
        }
    }

    /** Whether the run did not get a warning about the short value {@code name} yet. */
    static boolean warnOnce(Run<?, ?> run, String name) {
        Held held = heldOf(run);
        synchronized (held) {
            return held.warned.add(name);
        }
    }

    /** Removes the values of a run that ended from the memory. */
    public static void forget(Run<?, ?> run) {
        RUNS.remove(run.getExternalizableId());
    }

    /** Removes everything, as the end of the process does. Package-private for testing. */
    static void resetForTesting() {
        RUNS.clear();
        REFERENCES.clear();
        MASKS.clear();
    }
}
