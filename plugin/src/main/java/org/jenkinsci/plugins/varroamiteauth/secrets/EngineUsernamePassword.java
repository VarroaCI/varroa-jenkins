package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.common.StandardUsernamePasswordCredentials;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;
import com.cloudbees.plugins.credentials.impl.UsernamePasswordCredentialsImpl;

import hudson.model.Item;
import hudson.model.Run;
import hudson.util.Secret;

import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/** The kind {@code usernamePassword}. */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineUsernamePassword extends EngineCredential implements StandardUsernamePasswordCredentials {

    private static final long serialVersionUID = 1L;

    private final String username;

    EngineUsernamePassword(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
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
    public Secret getPassword() {
        return needed("password");
    }

    @Override
    Class<? extends Credentials> standardType() {
        return UsernamePasswordCredentialsImpl.class;
    }
}
