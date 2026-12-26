package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;

import hudson.PluginWrapper;
import hudson.model.Item;
import hudson.model.Run;
import hudson.util.Secret;

import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.function.Predicate;
import java.util.logging.Logger;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/**
 * Makes the Jenkins credential of a declaration. Two of the six kinds have a type of an optional
 * plugin. Their classes have a holder each, so Jenkins loads such a class only when the plugin of the
 * kind is active.
 */
final class EngineKinds {

    private static final Logger LOGGER = Logger.getLogger(EngineKinds.class.getName());

    static final String GITHUB_APP = "githubApp";
    private static final String SSH_PRIVATE_KEY = "sshPrivateKey";

    /** The kinds whose missing plugin is in the log already. */
    private static final Set<String> WARNED = ConcurrentHashMap.newKeySet();

    private static volatile Predicate<String> activeOverride;

    private EngineKinds() {
    }

    private static final class SshKeys {
        static Class<?> type() {
            return EngineSshKey.class;
        }

        static StandardCredentials make(Declaration d, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
            return new EngineSshKey(d, item, run, requirements);
        }
    }

    private static final class GitHubApps {
        static Class<?> type() {
            return EngineGitHubApp.class;
        }

        static StandardCredentials make(Declaration d, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
            return new EngineGitHubApp(d, item, run, requirements);
        }

        static Map<String, Secret> newToken(Run<?, ?> run, EngineReference.Read read, Map<String, Secret> values) {
            Declaration d = new Declaration(read.credential, GITHUB_APP, "", "", "");
            EngineGitHubApp app = new EngineGitHubApp(EngineCredential.Source.ofRead(d, run, read.host, values));
            return EngineCredential.Source.tokenTexts(app.getAppID(), app.newToken(run));
        }
    }

    /** The class of a kind, or null for a kind that this Jenkins cannot serve. */
    static Class<?> typeOf(String kind) {
        if (!isServed(kind)) {
            return null;
        }
        switch (kind) {
            case "usernamePassword":
                return EngineUsernamePassword.class;
            case "secretText":
                return EngineSecretText.class;
            case "secretFile":
                return EngineSecretFile.class;
            case "certificate":
                return EngineCertificate.class;
            case SSH_PRIVATE_KEY:
                return SshKeys.type();
            case GITHUB_APP:
                return GitHubApps.type();
            default:
                return null;
        }
    }

    /** The credential of a declaration. The kind has a class: see {@link #typeOf}. */
    static StandardCredentials make(Declaration d, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        switch (d.kind()) {
            case "usernamePassword":
                return new EngineUsernamePassword(d, item, run, requirements);
            case "secretText":
                return new EngineSecretText(d, item, run, requirements);
            case "secretFile":
                return new EngineSecretFile(d, item, run, requirements);
            case "certificate":
                return new EngineCertificate(d, item, run, requirements);
            case SSH_PRIVATE_KEY:
                return SshKeys.make(d, item, run, requirements);
            case GITHUB_APP:
                return GitHubApps.make(d, item, run, requirements);
            default:
                throw new IllegalArgumentException("The kind " + d.kind() + " is not known.");
        }
    }

    /** Gets a new installation token with the values of a read, for a block that continues. */
    static Map<String, Secret> newInstallationToken(Run<?, ?> run, EngineReference.Read read, Map<String, Secret> values) {
        if (typeOf(GITHUB_APP) == null) {
            throw new IllegalStateException(
                    "The credential " + read.credential + " needs the plugin " + pluginOf(GITHUB_APP) + ".");
        }
        return GitHubApps.newToken(run, read, values);
    }

    /** The plugin that has the type of a kind, or null when Varroa needs no other plugin for it. */
    private static String pluginOf(String kind) {
        switch (kind) {
            case SSH_PRIVATE_KEY:
                return "ssh-credentials";
            case GITHUB_APP:
                return "github-branch-source";
            default:
                return null;
        }
    }

    private static boolean isServed(String kind) {
        String plugin = pluginOf(kind);
        if (plugin == null) {
            return true;
        }
        Predicate<String> active = activeOverride;
        if (active != null) {
            return active.test(plugin);
        }
        PluginWrapper wrapper = Jenkins.get().getPluginManager().getPlugin(plugin);
        return wrapper != null && wrapper.isActive();
    }

    /** Names the missing plugin of a kind in the log of the cell, one time. */
    static void warnWithoutPlugin(String kind) {
        if (!isServed(kind) && WARNED.add(kind)) {
            LOGGER.warning(() -> "A tenant declares a credential of the kind " + kind + ". Jenkins cannot give it,"
                    + " because the plugin " + pluginOf(kind) + " is not active.");
        }
    }

    /** Package-private for testing: says which plugin is active, or null for the plugins of Jenkins. */
    static void setActiveForTesting(Predicate<String> active) {
        activeOverride = active;
        WARNED.clear();
    }
}
