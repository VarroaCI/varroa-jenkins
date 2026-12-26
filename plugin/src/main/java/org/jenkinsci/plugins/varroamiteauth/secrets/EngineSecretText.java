package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;

import hudson.model.Item;
import hudson.model.Run;
import hudson.util.Secret;

import java.util.List;

import org.jenkinsci.plugins.plaincredentials.StringCredentials;
import org.jenkinsci.plugins.plaincredentials.impl.StringCredentialsImpl;
import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/** The kind {@code secretText}. */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineSecretText extends EngineCredential implements StringCredentials {

    private static final long serialVersionUID = 1L;

    EngineSecretText(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        super(declaration, item, run, requirements);
    }

    @Override
    public Secret getSecret() {
        return needed("secret");
    }

    @Override
    Class<? extends Credentials> standardType() {
        return StringCredentialsImpl.class;
    }
}
