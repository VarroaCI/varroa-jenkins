package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.jenkins.plugins.sshcredentials.SSHUserPrivateKey;
import com.cloudbees.jenkins.plugins.sshcredentials.impl.BasicSSHUserPrivateKey;
import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;

import hudson.model.Item;
import hudson.model.Run;
import hudson.util.Secret;

import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/** The kind {@code sshPrivateKey}. Only {@link EngineKinds} names this class, because its type is optional. */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineSshKey extends EngineCredential implements SSHUserPrivateKey {

    private static final long serialVersionUID = 1L;

    private final String username;

    EngineSshKey(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        super(declaration, item, run, requirements);
        this.username = declaration.username();
    }

    @Override
    public String getUsername() {
        return usernameOr(username);
    }

    @Override
    public boolean isUsernameSecret() {
        return false;
    }

    @Override
    public Secret getPassphrase() {
        return field("passphrase");
    }

    /** OpenSSH refuses a key with no line end after its last line. */
    @Override
    public List<String> getPrivateKeys() {
        String key = needed("privateKey").getPlainText();
        return List.of(key.endsWith("\n") ? key : key + "\n");
    }

    @Override
    Class<? extends Credentials> standardType() {
        return BasicSSHUserPrivateKey.class;
    }
}
