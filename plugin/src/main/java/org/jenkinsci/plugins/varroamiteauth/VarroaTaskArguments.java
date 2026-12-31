package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;

import java.nio.charset.StandardCharsets;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;
import java.util.UUID;
import java.util.regex.Pattern;

/**
 * The argument rules of the agent task step. The step takes no repository, ref, commit, credential,
 * or caller, so a script cannot choose any of them. A task name can have the tenant of the task before
 * a {@code /}, and the export of that tenant decides if this build can start the task.
 *
 * <p>{@link #checkNames} runs at the two doors, before Jenkins can discard an unknown argument. A
 * door can see a {@code GString}, so it compares only names. The step checks the values.
 */
final class VarroaTaskArguments {

    static final int MAX_INPUT_KEYS = 16;
    static final int MAX_INPUT_BYTES = 4096;
    private static final int MAX_TASK_BYTES = 253;
    /** The name of a Kubernetes object, which the recorder also requires on each side of a qualified name. */
    private static final Pattern OBJECT_NAME =
            Pattern.compile("[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*");

    private static final String JOIN = "join";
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

    /**
     * Checks the names at the door of the registered step, which also takes {@code join}. That argument takes
     * no other one with it: the handle names the task run, and a join always fails on a failed task run.
     */
    static void checkStepNames(Map<?, ?> arguments) throws AbortException {
        if (!arguments.containsKey(JOIN)) {
            checkNames(arguments);
        } else if (arguments.size() > 1) {
            throw refused("the argument `join` takes no other argument. Call `join()` of the handle");
        }
    }

    /**
     * The step id and the attempt of the handle in {@code raw}. A script can construct a handle, so the
     * recorder decides if this build started that task run.
     */
    static Map.Entry<String, Integer> join(Object raw) throws AbortException {
        if (raw instanceof Map && ((Map<?, ?>) raw).size() == 2) {
            Object stepId = ((Map<?, ?>) raw).get("stepId");
            Object attempt = ((Map<?, ?>) raw).get("attempt");
            if (stepId instanceof CharSequence && isUuid(stepId.toString())
                    && attempt instanceof Integer && (Integer) attempt > 0) {
                return Map.entry(stepId.toString(), (Integer) attempt);
            }
        }
        throw refused("the argument `join` does not name a started task run."
                + " Call `join()` of a handle that this build got");
    }

    private static boolean isUuid(String text) {
        try {
            return UUID.fromString(text).toString().equals(text);
        } catch (IllegalArgumentException e) {
            return false;
        }
    }

    /** Checks the name of the task: {@code <task>} of this tenant, or {@code <tenant>/<task>}. */
    static void checkTask(String task) throws AbortException {
        if (task == null || task.isBlank()) {
            throw refused("the argument `task` is required. Give the name of an agent task");
        }
        checkText("the argument `task`", task);
        if (isQualified(task)) {
            int slash = task.indexOf('/');
            if (!isObjectName(task.substring(0, slash)) || !isObjectName(task.substring(slash + 1))) {
                throw refused("the argument `task` is not a valid name. Give `<task>` for a task of this tenant,"
                        + " or `<tenant>/<task>` for a task that another tenant exports");
            }
            return;
        }
        if (utf8Length(task) > MAX_TASK_BYTES) {
            throw refused("the argument `task` has more than " + MAX_TASK_BYTES + " bytes");
        }
    }

    /** Whether {@code task} names the tenant of the task. */
    static boolean isQualified(String task) {
        return task.indexOf('/') >= 0;
    }

    private static boolean isObjectName(String name) {
        return name.length() <= MAX_TASK_BYTES && OBJECT_NAME.matcher(name).matches();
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
