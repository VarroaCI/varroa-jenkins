package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.CredentialsDescriptor;
import com.cloudbees.plugins.credentials.CredentialsScope;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.common.StandardUsernamePasswordCredentials;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;
import com.cloudbees.plugins.credentials.impl.BaseStandardCredentials;

import hudson.model.Item;
import hudson.model.Run;
import hudson.remoting.Channel;
import hudson.util.Secret;

import java.util.List;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.github_branch_source.GitHubAppCredentials;
import org.jenkinsci.plugins.github_branch_source.app_credentials.AccessSpecifiedRepositories;
import org.jenkinsci.plugins.github_branch_source.app_credentials.RepositoryAccessStrategy;
import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/**
 * The kind {@code githubApp}. The type of the GitHub plugin is a class with private copies, so this
 * class cannot extend {@link EngineCredential}. Only {@link EngineKinds} names it, because its type is
 * optional.
 */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineGitHubApp extends GitHubAppCredentials {

    private static final long serialVersionUID = 1L;

    /** Fills the fields of the super class. Each getter of this class replaces them. */
    private static final Secret NO_KEY = Secret.fromString("");

    private final transient EngineCredential.Source source;

    EngineGitHubApp(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        this(new EngineCredential.Source(declaration, item, run, requirements));
    }

    EngineGitHubApp(EngineCredential.Source source) {
        super(CredentialsScope.GLOBAL, source.declaration.id(), source.declaration.description(), "", NO_KEY);
        this.source = source;
    }

    private String text(String name) {
        if (source == null) {
            throw EngineCredential.Source.failure(
                    "The credential " + getId() + " is not usable after a restart. Look it up again.", null);
        }
        Secret value = source.values().get(name);
        return value == null ? null : EngineCredential.Source.textOf(value).getPlainText();
    }

    private String needed(String name) {
        String value = text(name);
        if (value == null) {
            throw EngineCredential.Source.failure("The credential " + getId() + " has no field " + name + ".", null);
        }
        return value;
    }

    @Override
    public String getAppID() {
        return needed("appID");
    }

    @Override
    public Secret getPrivateKey() {
        return Secret.fromString(needed("privateKey"));
    }

    @Override
    public String getApiUri() {
        return text("apiUri");
    }

    @Override
    public RepositoryAccessStrategy getRepositoryAccessStrategy() {
        return new AccessSpecifiedRepositories(text("owner"), List.of());
    }

    @Override
    public CredentialsDescriptor getDescriptor() {
        return (CredentialsDescriptor) Jenkins.get().getDescriptorOrDie(GitHubAppCredentials.class);
    }

    /** A library step gets the token here, because it does not give its run. */
    @Override
    public Secret getPassword() {
        Secret made = super.getPassword();
        source.noteToken(getAppID(), made);
        return made;
    }

    /** A run gets the installation token alone, so the saved program can hold a reference in its place. */
    @Override
    public Credentials forRun(Run<?, ?> run) {
        return source == null ? this : new Token(new EngineGitHubApp(source.forRun(run)), run);
    }

    /** Lets the GitHub plugin make a token for the repository of {@code run}. */
    Secret newToken(Run<?, ?> run) {
        return ((StandardUsernamePasswordCredentials) super.forRun(run)).getPassword();
    }

    /** The installation token of a run, with the App as the user. GitHub ends it after one hour. */
    @NameWith(value = EngineCredentialName.class, priority = 100)
    static final class Token extends BaseStandardCredentials implements StandardUsernamePasswordCredentials {

        private static final long serialVersionUID = 1L;

        private final transient EngineGitHubApp app;
        private final transient Run<?, ?> run;
        /** The token after the first use. Jenkins must not write it to a file of the controller. */
        private transient Secret made;
        /** The user and the token of a copy for an agent. They are null on the controller. */
        private final String username;
        private final Secret token;

        Token(EngineGitHubApp app, Run<?, ?> run) {
            super(CredentialsScope.GLOBAL, app.getId(), app.getDescription());
            this.app = app;
            this.run = run;
            this.username = null;
            this.token = null;
        }

        private Token(Token original) {
            super(CredentialsScope.GLOBAL, original.getId(), original.getDescription());
            this.app = null;
            this.run = null;
            this.username = original.getUsername();
            this.token = original.getPassword();
        }

        @Override
        public String getUsername() {
            return app == null ? username : app.getAppID();
        }

        @Override
        public boolean isUsernameSecret() {
            return false;
        }

        @Override
        public synchronized Secret getPassword() {
            if (app == null) {
                if (token == null) {
                    throw EngineCredential.Source.failure(
                            "The credential " + getId() + " is not usable after a restart. Look it up again.", null);
                }
                return token;
            }
            if (made == null) {
                Secret next = app.newToken(run);
                app.source.noteToken(getUsername(), next);
                made = next;
            }
            return made;
        }

        @Override
        public CredentialsDescriptor getDescriptor() {
            return (CredentialsDescriptor) Jenkins.get().getDescriptorOrDie(GitHubAppCredentials.class);
        }

        private Object writeReplace() {
            return Channel.current() == null || app == null ? this : new Token(this);
        }
    }
}
