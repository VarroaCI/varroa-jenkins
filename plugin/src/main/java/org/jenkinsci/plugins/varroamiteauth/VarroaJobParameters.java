package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.BooleanParameterDefinition;
import hudson.model.ChoiceParameterDefinition;
import hudson.model.FileParameterDefinition;
import hudson.model.Job;
import hudson.model.ParameterDefinition;
import hudson.model.ParameterValue;
import hudson.model.ParametersDefinitionProperty;
import hudson.model.PasswordParameterDefinition;
import hudson.model.StringParameterDefinition;
import hudson.model.TextParameterDefinition;
import hudson.util.Secret;

import net.sf.json.JSONArray;
import net.sf.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.logging.Level;
import java.util.logging.Logger;

/**
 * Reads the parameter definitions of a job for the {@code COMPLETED} event,
 * and rebuilds recorded definitions for a start request.
 *
 * <p>A Jenkinsfile declares its parameters while its build runs, and Jenkins
 * keeps them on the job. The home of a cell is disposable, so a new cell pod
 * does not hold them before the first build. The record of the last runs then
 * is the only source, and the start request carries the recorded definitions
 * back.
 *
 * <p>No recorded definition, event, or record holds the default value of a password parameter.
 * A forward of a queued build carries the bound values of the item, a password default included, in the messages of the start only: the loopback request of the mite, the ledger action, and the start command. No row and no log line holds them.
 */
final class VarroaJobParameters {

    private static final Logger LOGGER = Logger.getLogger(VarroaJobParameters.class.getName());

    /** Cap on the definitions one event carries. The first definitions stay. */
    static final int MAX_DEFINITIONS = 100;
    /** Cap on the choices one definition carries. The first choices stay. */
    static final int MAX_CHOICES = 500;
    /** Cap on a name. A cut name would name another parameter, so a longer one stays out. */
    static final int MAX_NAME_BYTES = 256;
    /** Cap on one choice. A cut choice is not a valid value, so a longer one stays out. */
    static final int MAX_CHOICE_BYTES = 512;
    /** Cap on a description. A longer one is cut. */
    static final int MAX_DESCRIPTION_BYTES = 512;
    /** Cap on a default value. A longer one stays out, because a cut value is a wrong value. */
    static final int MAX_DEFAULT_BYTES = 8 * 1024;
    /** Cap on the JSON text of every definition together. */
    static final int MAX_TOTAL_BYTES = 64 * 1024;

    private static final String TYPE_STRING = "StringParameterDefinition";
    private static final String TYPE_TEXT = "TextParameterDefinition";
    private static final String TYPE_BOOLEAN = "BooleanParameterDefinition";
    private static final String TYPE_CHOICE = "ChoiceParameterDefinition";
    private static final String TYPE_PASSWORD = "PasswordParameterDefinition";
    private static final String TYPE_FILE = "FileParameterDefinition";

    private VarroaJobParameters() {
    }

    /**
     * Returns the parameter definitions the job holds now, capped, in the
     * order of the job. The list is empty for a job that declares none.
     */
    static List<BuildInputParameter> definitionsOf(Job<?, ?> job) {
        ParametersDefinitionProperty property = job.getProperty(ParametersDefinitionProperty.class);
        if (property == null) {
            return List.of();
        }
        List<BuildInputParameter> definitions = new ArrayList<>();
        int total = 0;
        for (ParameterDefinition definition : property.getParameterDefinitions()) {
            if (definitions.size() == MAX_DEFINITIONS) {
                break;
            }
            String name = definition.getName();
            if (name == null || name.isEmpty() || utf8Length(name) > MAX_NAME_BYTES) {
                continue;
            }
            BuildInputParameter value = valueOf(definition);
            int size = utf8Length(value.toJson().toString());
            if (total + size > MAX_TOTAL_BYTES) {
                continue;
            }
            total += size;
            definitions.add(value);
        }
        return definitions;
    }

    private static BuildInputParameter valueOf(ParameterDefinition definition) {
        return BuildInputParameter.builder()
                .name(definition.getName())
                .type(typeOf(definition))
                .description(VarroaRunRecorder.truncateUtf8Bytes(
                        definition.getDescription() != null ? definition.getDescription() : "",
                        MAX_DESCRIPTION_BYTES))
                .defaultValue(defaultOf(definition))
                .choices(choicesOf(definition))
                .build();
    }

    /**
     * Returns the type name the event carries. A definition of another
     * plugin whose class name says that it holds a secret counts as a
     * password, so no reader shows its value as text.
     */
    private static String typeOf(ParameterDefinition definition) {
        if (definition instanceof PasswordParameterDefinition) {
            return TYPE_PASSWORD;
        }
        if (definition instanceof TextParameterDefinition) {
            return TYPE_TEXT;
        }
        if (definition instanceof StringParameterDefinition) {
            return TYPE_STRING;
        }
        if (definition instanceof BooleanParameterDefinition) {
            return TYPE_BOOLEAN;
        }
        if (definition instanceof ChoiceParameterDefinition) {
            return TYPE_CHOICE;
        }
        if (definition instanceof FileParameterDefinition) {
            return TYPE_FILE;
        }
        String simpleName = definition.getClass().getSimpleName();
        String lower = simpleName.toLowerCase(Locale.ROOT);
        if (lower.contains("password") || lower.contains("secret")) {
            return TYPE_PASSWORD;
        }
        return simpleName;
    }

    /**
     * Returns the default value of a string, a text, a boolean, or a choice
     * definition, and the empty string for every other one. Another plugin
     * can compute its default value with a script or a remote call, so this
     * read never asks it.
     */
    private static String defaultOf(ParameterDefinition definition) {
        if (!(definition instanceof StringParameterDefinition)
                && !(definition instanceof BooleanParameterDefinition)
                && !(definition instanceof ChoiceParameterDefinition)) {
            return "";
        }
        try {
            ParameterValue value = definition.getDefaultParameterValue();
            if (value == null || value.isSensitive() || value.getValue() == null) {
                return "";
            }
            String text = String.valueOf(value.getValue());
            return utf8Length(text) > MAX_DEFAULT_BYTES ? "" : text;
        } catch (RuntimeException e) {
            LOGGER.log(Level.FINE, "VarroaJobParameters: no default value for " + definition.getName(), e);
            return "";
        }
    }

    private static List<String> choicesOf(ParameterDefinition definition) {
        List<String> choices = new ArrayList<>();
        if (!(definition instanceof ChoiceParameterDefinition)) {
            return choices;
        }
        for (String choice : ((ChoiceParameterDefinition) definition).getChoices()) {
            if (choices.size() == MAX_CHOICES) {
                break;
            }
            if (choice != null && utf8Length(choice) <= MAX_CHOICE_BYTES) {
                choices.add(choice);
            }
        }
        return choices;
    }

    /**
     * Rebuilds the recorded definitions of a start request, keyed by name.
     * Each one binds a supplied value the way the definition of the job
     * does, so a choice outside the list is refused and a password stays
     * sensitive. A file definition stays out, because no start request
     * carries a file. A type this class does not know binds as a string.
     */
    static Map<String, ParameterDefinition> rebuild(JSONArray recorded) {
        Map<String, ParameterDefinition> definitions = new LinkedHashMap<>();
        if (recorded == null) {
            return definitions;
        }
        for (Object element : recorded) {
            if (!(element instanceof JSONObject)) {
                continue;
            }
            JSONObject row = (JSONObject) element;
            String name = row.optString("name", "");
            String type = row.optString("type", "");
            if (name.isEmpty() || TYPE_FILE.equals(type)) {
                continue;
            }
            definitions.put(name, rebuildOne(name, type, row.optJSONArray("choices")));
        }
        return definitions;
    }

    private static ParameterDefinition rebuildOne(String name, String type, JSONArray choices) {
        switch (type) {
            case TYPE_BOOLEAN:
                return new BooleanParameterDefinition(name, false, "");
            case TYPE_TEXT:
                return new TextParameterDefinition(name, "", "");
            case TYPE_PASSWORD:
                return new PasswordParameterDefinition(name, Secret.fromString(""), "");
            case TYPE_CHOICE:
                if (choices != null && !choices.isEmpty()) {
                    String[] values = new String[choices.size()];
                    for (int i = 0; i < values.length; i++) {
                        values[i] = choices.getString(i);
                    }
                    return new ChoiceParameterDefinition(name, values, "");
                }
                return new StringParameterDefinition(name, "", "");
            default:
                return new StringParameterDefinition(name, "", "");
        }
    }

    private static int utf8Length(String s) {
        return s.getBytes(StandardCharsets.UTF_8).length;
    }
}
