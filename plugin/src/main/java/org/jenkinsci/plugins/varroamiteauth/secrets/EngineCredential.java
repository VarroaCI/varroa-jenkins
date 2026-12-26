package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.CredentialsDescriptor;
import com.cloudbees.plugins.credentials.CredentialsScope;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;
import com.cloudbees.plugins.credentials.domains.HostnameRequirement;
import com.cloudbees.plugins.credentials.impl.BaseStandardCredentials;

import hudson.model.Item;
import hudson.model.Job;
import hudson.model.Run;
import hudson.remoting.Channel;
import hudson.util.Secret;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionOwner;

/**
 * A credential of Jenkins that a tenant declares. It holds no value: it reads the engine when a
 * consumer first asks for a field that is not in the declaration. An object lives for one lookup, so
 * the next lookup reads again.
 */
public abstract class EngineCredential extends BaseStandardCredentials implements Cloneable {

    private static final long serialVersionUID = 1L;

    /** The place of the values. Null in a copy for an agent, and after Jenkins wrote and read the object. */
    private transient Source source;
    /** The values of a copy for an agent, as Base64 text. Null on the controller. */
    private Map<String, Secret> copied;

    EngineCredential(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        super(CredentialsScope.GLOBAL, declaration.id(), declaration.description());
        this.source = new Source(declaration, item, run, requirements);
    }

    /** The text of a field, or null when the declaration does not have it. */
    final Secret field(String name) {
        Secret value = values().get(name);
        return value == null ? null : Source.textOf(value);
    }

    /** The text of a field that every credential of the kind has. */
    final Secret needed(String name) {
        Secret value = field(name);
        if (value == null) {
            throw Source.failure("The credential " + getId() + " has no field " + name + ".", null);
        }
        return value;
    }

    /** The bytes of a field that every credential of the kind has. */
    final byte[] bytes(String name) {
        needed(name);
        return Base64.getDecoder().decode(values().get(name).getPlainText());
    }

    /** The literal of the declaration, or the user name of the engine. */
    final String usernameOr(String literal) {
        if (!literal.isEmpty()) {
            return literal;
        }
        Secret value = field("username");
        return value == null ? "" : value.getPlainText();
    }

    private Map<String, Secret> values() {
        if (copied != null) {
            return copied;
        }
        if (source == null) {
            throw Source.failure("The credential " + getId() + " is not usable after a restart. Look it up again.", null);
        }
        return source.values();
    }

    @Override
    public final Credentials forRun(Run<?, ?> run) {
        return source == null ? this : with(source.forRun(run), null);
    }

    private EngineCredential with(Source source, Map<String, Secret> copied) {
        try {
            EngineCredential copy = (EngineCredential) clone();
            copy.source = source;
            copy.copied = copied;
            return copy;
        } catch (CloneNotSupportedException e) {
            throw new AssertionError(e);
        }
    }

    /** An agent cannot ask the mite, so it gets an object with the values. */
    protected final Object writeReplace() {
        return Channel.current() == null || source == null ? this : with(null, new LinkedHashMap<>(values()));
    }

    /** The descriptor of the standard type, so each page of Jenkins shows a type that a person knows. */
    @Override
    public final CredentialsDescriptor getDescriptor() {
        return (CredentialsDescriptor) Jenkins.get().getDescriptorOrDie(standardType());
    }

    abstract Class<? extends Credentials> standardType();

    /**
     * Who asks, for which declaration and host, and the values after the first read. Each kind reads
     * through this class.
     */
    static final class Source {

        private static final Logger LOGGER = Logger.getLogger(EngineCredential.class.getName());

        /** The fields that are no secret. The search and the saved program do not look for them. */
        private static final Set<String> PUBLIC_FIELDS = Set.of("username", "appID", "owner", "apiUri");

        /** The installation token of a GitHub App. The engine has the key, and GitHub gives the token. */
        static final String TOKEN = "token";
        /** One text with both. {@code usernameColonPassword} binds it, and Jenkins then saves it as one Secret. */
        private static final String USER_AND_PASSWORD = "username:password";

        final Declaration declaration;
        private final Item item;
        private final Run<?, ?> run;
        /** The consumer gave {@link #run} to the lookup. It is false for a run that {@link CallerRun} found. */
        private final boolean namesRun;
        private final String host;
        /** The values, as Base64 text. */
        private Map<String, Secret> values;

        Source(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
            this(declaration, item, run, false, hostOf(requirements), null);
        }

        private Source(Declaration declaration, Item item, Run<?, ?> run, boolean namesRun, String host,
                Map<String, Secret> values) {
            this.declaration = declaration;
            this.item = item;
            this.run = run;
            this.namesRun = namesRun;
            this.host = host;
            this.values = values;
        }

        /** The read that a block made after a restart. */
        static Source ofRead(Declaration declaration, Run<?, ?> run, String host, Map<String, Secret> values) {
            return new Source(declaration, run.getParent(), run, true, host, values);
        }

        /** The same declaration and host for a consumer that gives its run. */
        Source forRun(Run<?, ?> run) {
            return run.getParent() == item ? new Source(declaration, item, run, true, host, null) : this;
        }

        private static String hostOf(List<DomainRequirement> requirements) {
            for (DomainRequirement requirement : requirements) {
                if (requirement instanceof HostnameRequirement host && host.getHostname() != null) {
                    return host.getHostname();
                }
            }
            return "";
        }

        /** The run that reads, or null for a read of the item. */
        private Run<?, ?> liveRun() {
            return run != null && run.isBuilding() ? run : null;
        }

        private BuildFacts facts() {
            if (liveRun() != null) {
                return BuildFacts.of(run, false);
            }
            // A poll gives the last run of the job, which has ended.
            return run != null ? BuildFacts.ofFinished(run) : BuildFacts.of(item);
        }

        synchronized Map<String, Secret> values() {
            if (values == null) {
                Run<?, ?> reader = liveRun();
                try {
                    Map<String, Secret> read =
                            SecretsReader.get().readDeclared(facts(), declaration.id(), host, namesRun && reader != null);
                    if (reader != null) {
                        note(reader, secretTexts(read, declaration.username()));
                    }
                    values = read;
                } catch (IOException e) {
                    throw failure(e.getMessage(), e);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    throw failure("The read of the credential " + declaration.id() + " was interrupted.", null);
                }
            }
            return values;
        }

        /** Notes the installation token that the GitHub plugin made for {@code user} from the key. */
        void noteToken(String user, Secret token) {
            Run<?, ?> reader = liveRun();
            if (reader != null) {
                try {
                    note(reader, tokenTexts(user, token));
                } catch (IOException e) {
                    throw failure(e.getMessage(), e);
                }
            }
        }

        /** Notes each secret text for the search and for the saved program, before a consumer gets one. */
        private void note(Run<?, ?> reader, Map<String, Secret> texts) throws IOException {
            EngineReference.Read read = new EngineReference.Read(declaration.id(), declaration.username(), host,
                    namesRun, List.copyOf(texts.keySet()));
            Map<EngineReference, Secret> noted = new LinkedHashMap<>();
            texts.forEach((field, text) -> noted.put(read.reference(field), text));
            VarroaWithSecretsStep.note(reader, noted);
            for (Secret text : texts.values()) {
                if (text.getPlainText().strip().length() < RunStateSearch.MIN_LENGTH
                        && EngineValues.warnOnce(reader, declaration.id())) {
                    warnShort(reader, declaration.id());
                }
            }
        }

        /**
         * The texts of a read that are a secret, by field. {@code literal} is the user name of the
         * declaration, or empty. An empty field protects nothing, and it is equal to each other empty text.
         */
        static Map<String, Secret> secretTexts(Map<String, Secret> values, String literal) {
            Map<String, Secret> texts = new LinkedHashMap<>();
            values.forEach((field, value) -> {
                Secret text = textOf(value);
                if (!PUBLIC_FIELDS.contains(field) && !text.getPlainText().isEmpty()) {
                    texts.put(field, text);
                }
            });
            if (texts.containsKey("password")) {
                String user = literal.isEmpty() && values.containsKey("username")
                        ? textOf(values.get("username")).getPlainText() : literal;
                texts.put(USER_AND_PASSWORD, joined(user, texts.get("password")));
            }
            return texts;
        }

        /** The texts of an installation token. */
        static Map<String, Secret> tokenTexts(String user, Secret token) {
            Map<String, Secret> texts = new LinkedHashMap<>();
            texts.put(TOKEN, token);
            texts.put(USER_AND_PASSWORD, joined(user, token));
            return texts;
        }

        private static Secret joined(String user, Secret password) {
            return Secret.fromString(user + ":" + password.getPlainText());
        }

        private static void warnShort(Run<?, ?> run, String id) {
            try {
                FlowExecutionOwner owner = run instanceof FlowExecutionOwner.Executable executable
                        ? executable.asFlowExecutionOwner() : null;
                if (owner != null) {
                    owner.getListener().getLogger().println(VarroaWithSecretsStep.shortValue(id));
                }
            } catch (IOException e) {
                LOGGER.log(Level.FINE, "EngineCredential: could not write to the log of a build", e);
            }
        }

        /** The text of the bytes. A file with no text gives the text that a script gets from it. */
        static Secret textOf(Secret base64) {
            return Secret.fromString(new String(Base64.getDecoder().decode(base64.getPlainText()), StandardCharsets.UTF_8));
        }

        /** The getters of a credential declare no exception. The message is for the log of the consumer. */
        static IllegalStateException failure(String message, Throwable cause) {
            return new IllegalStateException(message, cause);
        }
    }

    /** The item of a lookup, when it can be a job with a live run. */
    static Run<?, ?> callerOf(Item item) {
        return item instanceof Job<?, ?> job ? CallerRun.find(job).orElse(null) : null;
    }
}
