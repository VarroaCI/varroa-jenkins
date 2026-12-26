package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.google.common.collect.MapMaker;
import com.google.common.util.concurrent.ListenableFuture;

import hudson.Extension;
import hudson.model.Computer;
import hudson.model.Run;
import hudson.model.TaskListener;
import hudson.util.Secret;

import java.io.IOException;
import java.lang.reflect.Field;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.ConcurrentMap;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Future;
import java.util.logging.Level;
import java.util.logging.Logger;

import org.jenkinsci.plugins.credentialsbinding.masking.SecretPatterns;
import org.jenkinsci.plugins.workflow.cps.CpsFlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionOwner;
import org.jenkinsci.plugins.workflow.pickles.Pickle;
import org.jenkinsci.plugins.workflow.pickles.PickleFactory;
import org.jenkinsci.plugins.workflow.support.pickles.TryRepeatedly;

/**
 * Writes a reference in the saved program in place of each {@link Secret} that holds an engine
 * value, or a log mask of engine values. A resume reads the engine again.
 *
 * <p>The ordinal is above the factory of Jenkins, which writes the encrypted value. Varroa stores the
 * saved program and holds the key, so the encrypted value is a stored value too.
 */
@Extension(ordinal = 1000)
public final class EnginePickleFactory extends PickleFactory {

    private static final Logger LOGGER = Logger.getLogger(EnginePickleFactory.class.getName());

    /** The end of one part of a mask pattern, and the start of the next one. Each part is a quoted text. */
    private static final String PART_BORDER = "\\E|\\Q";

    @Override
    public Pickle writeReplace(Object object) {
        if (!(object instanceof Secret)) {
            return null;
        }
        Secret secret = (Secret) object;
        Optional<EngineReference> reference = EngineValues.referenceOf(secret);
        if (reference.isPresent()) {
            return new EngineSecretPickle(List.of(reference.get()), null);
        }
        Optional<List<EngineReference>> mask = EngineValues.maskOf(secret);
        if (mask.isPresent()) {
            return new EngineSecretPickle(mask.get(), Secret.fromString("").getEncryptedValue());
        }
        return pickleOfAnotherStep(secret);
    }

    /** A Secret that another step made: the value of its variable, or its mask with values of many sources. */
    private static Pickle pickleOfAnotherStep(Secret secret) {
        Run<?, ?> run = savingRun();
        // Without the run, a value of any live run gets a reference. A null here lets Jenkins write the
        // encrypted value into a file that Varroa stores.
        Map<String, EngineReference> references =
                run == null ? EngineValues.referencesOfAll() : EngineValues.referencesOf(run);
        String text = secret.getPlainText();
        EngineReference whole = references.get(text);
        if (whole != null) {
            return new EngineSecretPickle(List.of(whole), null);
        }
        if (references.isEmpty() || !text.startsWith("\\Q")) {
            return null;
        }
        Set<String> parts = new LinkedHashSet<>(split(text));
        Set<String> rest = new LinkedHashSet<>(parts);
        List<EngineReference> found = new ArrayList<>();
        references.forEach((value, reference) -> {
            List<String> forms = alternatives(value);
            if (!forms.isEmpty() && parts.containsAll(forms)) {
                found.add(reference);
                rest.removeAll(split(SecretPatterns
                        .getAggregateSecretPattern(VarroaWithSecretsStep.maskedTexts(value)).pattern()));
            }
        });
        return found.isEmpty() ? null
                : new EngineSecretPickle(found, Secret.fromString(String.join("|", rest)).getEncryptedValue());
    }

    /** The parts of the mask pattern of one value. */
    static List<String> alternatives(String value) {
        return split(SecretPatterns.getAggregateSecretPattern(List.of(value)).pattern());
    }

    /**
     * Splits a mask pattern into its quoted parts. A quoted text writes its own {@code \E} as
     * {@code \E\\E\Q}, so the border is never a part of a value.
     */
    private static List<String> split(String pattern) {
        List<String> parts = new ArrayList<>();
        int from = 0;
        for (int at = pattern.indexOf(PART_BORDER); at >= 0; at = pattern.indexOf(PART_BORDER, from)) {
            parts.add(pattern.substring(from, at + 2));
            from = at + 3;
        }
        if (from < pattern.length()) {
            parts.add(pattern.substring(from));
        }
        return parts;
    }

    /**
     * The run whose program this thread saves, or null. Jenkins gives a factory only the object, so
     * this reads the private marker of the save.
     */
    static Run<?, ?> savingRun() {
        try {
            Field field = CpsFlowExecution.class.getDeclaredField("PROGRAM_STATE_SERIALIZATION");
            field.setAccessible(true);
            Object execution = ((ThreadLocal<?>) field.get(null)).get();
            return execution instanceof FlowExecution ? runOf(((FlowExecution) execution).getOwner()) : null;
        } catch (ReflectiveOperationException | IOException | RuntimeException e) {
            LOGGER.log(Level.FINE, "EnginePickleFactory: the run of the saved program is not known", e);
            return null;
        }
    }

    private static Run<?, ?> runOf(FlowExecutionOwner owner) throws IOException {
        Object executable = owner.getExecutable();
        return executable instanceof Run ? (Run<?, ?>) executable : null;
    }

    /** What the saved program holds: the references, and the encrypted other parts of a mask. */
    static final class EngineSecretPickle extends Pickle {

        private static final long serialVersionUID = 1L;

        private final ArrayList<EngineReference> references;
        /** Null for a value. The empty text, encrypted, for a mask with no other part. */
        private final String encryptedRest;

        EngineSecretPickle(Collection<EngineReference> references, String encryptedRest) {
            this.references = new ArrayList<>(references);
            this.encryptedRest = encryptedRest;
        }

        @Override
        public ListenableFuture<?> rehydrate(FlowExecutionOwner owner) {
            return new Wait(owner, references, encryptedRest);
        }
    }

    /** Waits until each read of its references has an answer. Jenkins calls it on a timer thread. */
    private static final class Wait extends TryRepeatedly<Secret> {

        private final FlowExecutionOwner owner;
        private final String encryptedRest;
        private final Map<EngineReference, ResumedRead> reads = new LinkedHashMap<>();

        Wait(FlowExecutionOwner owner, List<EngineReference> references, String encryptedRest) {
            super(1);
            this.owner = owner;
            this.encryptedRest = encryptedRest;
            references.forEach(reference -> reads.put(reference, ResumedRead.of(owner, reference.read)));
        }

        @Override
        protected Secret tryResolve() throws Exception {
            boolean ready = true;
            for (ResumedRead read : reads.values()) {
                ready &= read.poll();
            }
            if (!ready) {
                return null;
            }
            Map<EngineReference, Secret> values = new LinkedHashMap<>();
            reads.forEach((reference, read) -> values.put(reference, read.value(reference)));
            if (encryptedRest == null) {
                return values.values().iterator().next();
            }
            return VarroaWithSecretsStep.maskOf(values, Secret.fromString(encryptedRest).getPlainText());
        }

        @Override
        protected FlowExecutionOwner getOwner() {
            return owner;
        }

        /** Jenkins calls this after each try with no result, and it makes the tries less frequent. */
        @Override
        protected void printWaitingMessage(TaskListener listener) {
            for (ResumedRead read : new LinkedHashSet<>(reads.values())) {
                String why = read.takeWhy(this);
                if (why != null) {
                    listener.getLogger().println(read.waitsText() + " waits, and Varroa tries again. " + why);
                }
            }
        }

        @Override
        public String toString() {
            return "Reading the secrets engine again";
        }
    }

    /**
     * One read of a resumed block. All values and the mask of the block share it, so a block has one
     * read at a time.
     */
    private static final class ResumedRead {

        /** The reads that a {@link Wait} holds, by the build and the id of the read. */
        private static final ConcurrentMap<String, ResumedRead> OPEN = new MapMaker().weakValues().makeMap();

        private final FlowExecutionOwner owner;
        private final EngineReference.Read read;
        private Future<Map<String, Map<String, Secret>>> started;
        private Map<String, Map<String, Secret>> values;
        private SecretsException failed;
        /** The one Wait that writes to the build log, so a block writes each line one time. */
        private Object writer;

        private ResumedRead(FlowExecutionOwner owner, EngineReference.Read read) {
            this.owner = owner;
            this.read = read;
        }

        static ResumedRead of(FlowExecutionOwner owner, EngineReference.Read read) {
            return OPEN.computeIfAbsent(System.identityHashCode(owner) + "/" + read.id, id -> new ResumedRead(owner, read));
        }

        /**
         * Looks at the read and starts the next one when it is due. It never waits: the read runs on a
         * pool. It answers true when the values are here, and it throws for a reason that cannot pass.
         */
        synchronized boolean poll() throws Exception {
            if (values != null) {
                return true;
            }
            if (failed != null && !failed.isRetry()) {
                throw failed;
            }
            if (started != null) {
                if (!started.isDone()) {
                    return false;
                }
                try {
                    values = started.get();
                    return true;
                } catch (ExecutionException e) {
                    if (!(e.getCause() instanceof SecretsException)) {
                        throw e.getCause() instanceof Exception ? (Exception) e.getCause() : e;
                    }
                    failed = (SecretsException) e.getCause();
                    if (!failed.isRetry()) {
                        owner.getListener().getLogger().println(failed.getMessage());
                        throw failed;
                    }
                }
            }
            started = Computer.threadPoolForRemoting.submit(this::readAgain);
            return false;
        }

        private Map<String, Map<String, Secret>> readAgain() throws Exception {
            Run<?, ?> run = runOf(owner);
            if (run == null) {
                throw new IOException("the build of the block is not known");
            }
            if (read.credential != null) {
                return Map.of(EngineReference.NO_PATH, readDeclarationAgain(run));
            }
            Map<String, Map<String, Secret>> got =
                    SecretsReader.get().readDirect(BuildFacts.of(run, true), read.engine, read.role, read.fieldsByPath());
            Map<EngineReference, Secret> noted = new LinkedHashMap<>();
            got.forEach((path, fields) -> fields.forEach((field, value) -> noted.put(read.reference(path, field), value)));
            VarroaWithSecretsStep.note(run, noted);
            return got;
        }

        /** Answers the texts of the read, which can include an installation token that GitHub gives again. */
        private Map<String, Secret> readDeclarationAgain(Run<?, ?> run) throws Exception {
            Map<String, Secret> values = SecretsReader.get()
                    .readDeclared(BuildFacts.of(run, true), read.credential, read.host, read.namesRun);
            List<String> fields = read.fieldsByPath().get(EngineReference.NO_PATH);
            Map<String, Secret> texts = fields.contains(EngineCredential.Source.TOKEN)
                    ? EngineKinds.newInstallationToken(run, read, values)
                    : EngineCredential.Source.secretTexts(values, read.username);
            Map<EngineReference, Secret> noted = new LinkedHashMap<>();
            for (String field : fields) {
                if (!texts.containsKey(field)) {
                    throw new SecretsException(read.reader(), SecretsException.INVALID_REFERENCE, "",
                            "The declaration gives no field " + field + " any more.", false);
                }
            }
            texts.forEach((field, text) -> noted.put(read.reference(field), text));
            VarroaWithSecretsStep.note(run, noted);
            return texts;
        }

        String waitsText() {
            return read.credential == null ? "The block of varroa.withSecrets"
                    : "The block with the credential " + read.credential;
        }

        synchronized Secret value(EngineReference reference) {
            return values.get(reference.path).get(reference.field);
        }

        /** The reason of the last failure, for the first caller alone. */
        synchronized String takeWhy(Object caller) {
            if (failed == null || (writer != null && writer != caller)) {
                return null;
            }
            writer = caller;
            return failed.getMessage();
        }
    }
}
