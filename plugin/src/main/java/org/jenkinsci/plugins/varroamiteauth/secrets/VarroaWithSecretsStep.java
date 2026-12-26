package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.AbortException;
import hudson.EnvVars;
import hudson.Extension;
import hudson.console.ConsoleLogFilter;
import hudson.model.AbstractBuild;
import hudson.model.Run;
import hudson.model.TaskListener;
import hudson.util.Secret;

import java.io.IOException;
import java.io.OutputStream;
import java.io.Serializable;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeSet;
import java.util.regex.Pattern;

import org.jenkinsci.plugins.credentialsbinding.masking.SecretPatterns;
import org.jenkinsci.plugins.workflow.steps.BodyExecutionCallback;
import org.jenkinsci.plugins.workflow.steps.BodyInvoker;
import org.jenkinsci.plugins.workflow.steps.EnvironmentExpander;
import org.jenkinsci.plugins.workflow.steps.GeneralNonBlockingStepExecution;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * {@code varroaWithSecrets}, the step behind {@code varroa.withSecrets}. It reads values of the
 * secrets engine as the build, and puts them into the environment and the log mask of its block.
 * All entries are one read, so the block gets each value or does not start.
 *
 * <p>The saved state of the step holds each value as a {@link Secret}, and
 * {@link EnginePickleFactory} writes a reference in its place.
 */
public class VarroaWithSecretsStep extends Step {

    static final String DEFAULT_ENGINE = "main";

    private static final Set<String> KEYS = Set.of("engine", "role", "secrets");
    private static final Set<String> ENTRY_KEYS = Set.of("path", "field", "env");
    private static final Pattern ENV_NAME = Pattern.compile("[A-Za-z_][A-Za-z0-9_]*");

    private final Map<String, Object> raw;

    @DataBoundConstructor
    public VarroaWithSecretsStep() {
        this(Map.of());
    }

    VarroaWithSecretsStep(Map<String, Object> raw) {
        this.raw = new LinkedHashMap<>(raw != null ? raw : Map.of());
    }

    @Override
    public StepExecution start(StepContext context) throws Exception {
        return new Execution(context, Arguments.of(raw));
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaWithSecrets";
        }

        @Override
        public String getDisplayName() {
            return "Bind values of the secrets engine";
        }

        @Override
        public boolean takesImplicitBlockArgument() {
            return true;
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(Run.class, TaskListener.class);
        }

        @Override
        public Step newInstance(Map<String, Object> arguments) {
            return new VarroaWithSecretsStep(arguments);
        }

        @Override
        public Map<String, Object> defineArguments(Step step) {
            return new LinkedHashMap<>(((VarroaWithSecretsStep) step).raw);
        }
    }

    /** One entry of {@code secrets}. */
    private record Entry(String path, String field, String env) {
    }

    /** The checked arguments. */
    private static final class Arguments {
        private final String engine;
        private final String role;
        private final List<Entry> entries;

        private Arguments(String engine, String role, List<Entry> entries) {
            this.engine = engine;
            this.role = role;
            this.entries = entries;
        }

        static Arguments of(Map<String, Object> raw) throws AbortException {
            onlyKeys(raw, KEYS, "varroa.withSecrets");
            String engine = raw.containsKey("engine") ? text(raw, "engine") : DEFAULT_ENGINE;
            String role = text(raw, "role");
            if (!(raw.get("secrets") instanceof Collection<?> list) || list.isEmpty()) {
                throw refused("The argument secrets needs a list with one entry or more.");
            }
            List<Entry> entries = new ArrayList<>();
            Set<String> names = new TreeSet<>();
            for (Object item : list) {
                if (!(item instanceof Map<?, ?> entry)) {
                    throw refused("Each entry of secrets is a map with the keys path, field, and env.");
                }
                onlyKeys(entry, ENTRY_KEYS, "An entry of secrets");
                String env = text(entry, "env");
                if (!ENV_NAME.matcher(env).matches()) {
                    throw refused("The env " + env + " is not a name of an environment variable.");
                }
                if (!names.add(env)) {
                    throw refused("Two entries have the env " + env + ".");
                }
                entries.add(new Entry(text(entry, "path"), text(entry, "field"), env));
            }
            Arguments arguments = new Arguments(engine, role, entries);
            try {
                SecretsReader.checkSize(arguments.fieldsByPath());
            } catch (IllegalArgumentException e) {
                throw refused(e.getMessage());
            }
            return arguments;
        }

        /** The fields of the read. A field that two entries name is in its list two times. */
        Map<String, List<String>> fieldsByPath() {
            Map<String, List<String>> fields = new LinkedHashMap<>();
            for (Entry entry : entries) {
                fields.computeIfAbsent(entry.path(), path -> new ArrayList<>()).add(entry.field());
            }
            return fields;
        }

        private static void onlyKeys(Map<?, ?> map, Set<String> known, String where) throws AbortException {
            for (Object key : map.keySet()) {
                if (!known.contains(String.valueOf(key))) {
                    throw refused(where + " does not know the key " + key + ". The keys are "
                            + String.join(", ", new TreeSet<>(known)) + ".");
                }
            }
        }

        private static String text(Map<?, ?> map, String key) throws AbortException {
            Object value = map.get(key);
            String text = value instanceof CharSequence ? value.toString() : "";
            if (text.isBlank()) {
                throw refused("The key " + key + " needs a text.");
            }
            return text;
        }

        private static AbortException refused(String message) {
            return new AbortException("varroa.withSecrets: " + message);
        }
    }

    static final class Execution extends GeneralNonBlockingStepExecution {

        private static final long serialVersionUID = 1L;

        /** Only {@link #start} uses the arguments. The base class fails a step that a restart stops in its read. */
        private final transient Arguments arguments;

        private Execution(StepContext context, Arguments arguments) {
            super(context);
            this.arguments = arguments;
        }

        @Override
        public boolean start() {
            run(this::readAndStart);
            return false;
        }

        private void readAndStart() throws Exception {
            Run<?, ?> run = getContext().get(Run.class);
            TaskListener listener = getContext().get(TaskListener.class);
            // The role goes into the activity feed and into the text of a refusal.
            if (EngineValues.isValue(run, arguments.role)) {
                throw Arguments.refused("The role is a value that this build got from the secrets engine."
                        + " Varroa does not send it.");
            }
            EngineReference.Read read = new EngineReference.Read(arguments.engine, arguments.role, arguments.fieldsByPath());
            Map<String, Map<String, Secret>> values =
                    SecretsReader.get().readDirect(BuildFacts.of(run, false), read.engine, read.role, read.fieldsByPath());

            Map<String, Secret> byEnv = new LinkedHashMap<>();
            Map<EngineReference, Secret> byReference = new LinkedHashMap<>();
            for (Entry entry : arguments.entries) {
                Secret value = values.get(entry.path()).get(entry.field());
                byEnv.put(entry.env(), value);
                byReference.put(read.reference(entry.path(), entry.field()), value);
            }
            note(run, byReference);
            byEnv.forEach((env, value) -> {
                if (value.getPlainText().strip().length() < RunStateSearch.MIN_LENGTH && EngineValues.warnOnce(run, env)) {
                    listener.getLogger().println(shortValue(env));
                }
            });

            Mask mask = new Mask(maskOf(byReference, ""), run.getCharset().name());
            getContext().newBodyInvoker()
                    .withContexts(
                            EnvironmentExpander.merge(getContext().get(EnvironmentExpander.class), new Expander(byEnv)),
                            BodyInvoker.mergeConsoleLogFilters(getContext().get(ConsoleLogFilter.class), mask))
                    .withCallback(new End())
                    .start();
        }
    }

    /** The line of the build log for a value that is too short for the search. It never has the value. */
    static String shortValue(String name) {
        return "The value of `" + name + "` is short. Varroa cannot protect it well.";
    }

    /** Notes each value for the search and for the saved program, before anything uses it. */
    static void note(Run<?, ?> run, Map<EngineReference, Secret> values) throws AbortException {
        try {
            for (Map.Entry<EngineReference, Secret> e : values.entrySet()) {
                EngineValues.add(run, e.getKey(), e.getValue());
            }
        } catch (IOException e) {
            // The cause can name a path of the controller, so the text of the build log does not.
            AbortException refused = new AbortException(
                    "Varroa cannot save the mark of this build, so the build gets no value of the secrets engine.");
            refused.initCause(e);
            throw refused;
        }
    }

    /**
     * The mask pattern of {@code values}, as a noted {@link Secret}. {@code rest} is a pattern that
     * the mask also has, or the empty string.
     */
    static Secret maskOf(Map<EngineReference, Secret> values, String rest) {
        Set<String> texts = new TreeSet<>();
        for (Secret value : values.values()) {
            texts.addAll(maskedTexts(value.getPlainText()));
        }
        String pattern = SecretPatterns.getAggregateSecretPattern(texts).pattern();
        if (!rest.isEmpty()) {
            pattern = pattern.isEmpty() ? rest : pattern + "|" + rest;
        }
        Secret mask = Secret.fromString(pattern);
        if (rest.isEmpty()) {
            EngineValues.addMask(mask, values.keySet());
        }
        return mask;
    }

    /** What the log must not show of one value: the whole value, and each long line of it. */
    static Set<String> maskedTexts(String value) {
        Set<String> texts = new TreeSet<>(List.of(value, value.strip()));
        value.lines().map(String::strip).filter(line -> line.length() >= RunStateSearch.MIN_LENGTH).forEach(texts::add);
        return texts;
    }

    /** Ends the step with the block. The step returns no value, so a script cannot take one from it. */
    private static final class End extends BodyExecutionCallback {

        private static final long serialVersionUID = 1L;

        @Override
        public void onSuccess(StepContext context, Object result) {
            context.onSuccess(null);
        }

        @Override
        public void onFailure(StepContext context, Throwable t) {
            context.onFailure(t);
        }
    }

    /** Puts the values into the environment of the block. */
    static final class Expander extends EnvironmentExpander {

        private static final long serialVersionUID = 1L;

        private final LinkedHashMap<String, Secret> values;

        Expander(Map<String, Secret> values) {
            this.values = new LinkedHashMap<>(values);
        }

        @Override
        public void expand(EnvVars env) {
            values.forEach((name, value) -> env.override(name, value.getPlainText()));
        }

        /** Jenkins writes {@code ${NAME}} for these variables in the arguments of a step. */
        @Override
        public Set<String> getSensitiveVariables() {
            return Set.copyOf(values.keySet());
        }
    }

    /** Masks the values in the log of the block. */
    static final class Mask extends ConsoleLogFilter implements Serializable {

        private static final long serialVersionUID = 1L;

        private final Secret pattern;
        private final String charset;

        Mask(Secret pattern, String charset) {
            this.pattern = pattern;
            this.charset = charset;
        }

        @SuppressWarnings("rawtypes")
        @Override
        public OutputStream decorateLogger(AbstractBuild build, OutputStream logger) {
            return new SecretPatterns.MaskingOutputStream(logger, () -> Pattern.compile(pattern.getPlainText()), charset);
        }
    }
}
