package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;

import java.nio.charset.StandardCharsets;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;

/**
 * The argument rules of the agent task step. The step takes no repository, ref, commit, credential,
 * tenant, or caller, so a script cannot choose any of them.
 *
 * <p>{@link #checkNames} runs at the two doors, before Jenkins can discard an unknown argument. A
 * door can see a {@code GString}, so it compares only names. The step checks the values.
 */
final class VarroaTaskArguments {

    static final int MAX_INPUT_KEYS = 16;
    static final int MAX_INPUT_BYTES = 4096;
    private static final int MAX_TASK_BYTES = 253;

    private static final Set<String> ALLOWED = Set.of("task", "inputs", "wait", "propagate");

    private VarroaTaskArguments() {
    }

    /** Refuses each argument that the step does not take, also with a null value. */
    static void checkNames(Map<?, ?> arguments) throws AbortException {
        for (Object name : arguments.keySet()) {
            if (!ALLOWED.contains(String.valueOf(name))) {
                throw refused("the argument `" + name + "` is not allowed. "
                        + "The step takes `task`, `inputs`, `wait`, and `propagate`");
            }
        }
    }

    /** Checks the name of the task. */
    static void checkTask(String task) throws AbortException {
        if (task == null || task.isBlank()) {
            throw refused("the argument `task` is required. Give the name of an agent task of this tenant");
        }
        if (task.indexOf('/') >= 0) {
            throw refused("the argument `task` holds a `/`. Give the name of an agent task of this tenant");
        }
        checkText("the argument `task`", task);
        if (utf8Length(task) > MAX_TASK_BYTES) {
            throw refused("the argument `task` has more than " + MAX_TASK_BYTES + " bytes");
        }
    }

    /**
     * Answers the inputs as text. A number and a boolean become their text, as for the parameters of
     * {@code varroa.build}. A message names the key and the type, never the value.
     */
    static Map<String, String> inputs(Object raw) throws AbortException {
        Map<String, String> inputs = new LinkedHashMap<>();
        if (raw == null) {
            return inputs;
        }
        if (!(raw instanceof Map)) {
            throw refused("the argument `inputs` is not a map of text");
        }
        long bytes = 0;
        for (Map.Entry<?, ?> input : ((Map<?, ?>) raw).entrySet()) {
            String name = String.valueOf(input.getKey());
            checkText("a name in the argument `inputs`", name);
            Object value = input.getValue();
            if (!(value instanceof CharSequence || value instanceof Number || value instanceof Boolean)) {
                throw refused("the input `" + name + "` is "
                        + (value == null ? "null" : "of the type " + value.getClass().getSimpleName())
                        + ". An input takes text, a number, or a boolean");
            }
            String text = value.toString();
            checkText("the input `" + name + "`", text);
            bytes += utf8Length(name) + utf8Length(text);
            inputs.put(name, text);
        }
        if (inputs.size() > MAX_INPUT_KEYS) {
            throw refused("the argument `inputs` has more than " + MAX_INPUT_KEYS + " keys");
        }
        if (bytes > MAX_INPUT_BYTES) {
            throw refused("the argument `inputs` has more than " + MAX_INPUT_BYTES + " bytes of names and values");
        }
        return inputs;
    }

    /**
     * Refuses the text that the recorder cannot store as it is. PostgreSQL takes no NUL, and the JSON
     * decoder of the recorder replaces half of a surrogate pair, which also changes the size.
     */
    private static void checkText(String what, String text) throws AbortException {
        if (text.indexOf('\0') >= 0) {
            throw refused(what + " holds a NUL character");
        }
        if (!StandardCharsets.UTF_8.newEncoder().canEncode(text)) {
            throw refused(what + " holds text that is not valid Unicode");
        }
    }

    private static int utf8Length(String text) {
        return text.getBytes(StandardCharsets.UTF_8).length;
    }

    static AbortException refused(String text) {
        return new AbortException("varroaAgentTask: " + text + ".");
    }
}
