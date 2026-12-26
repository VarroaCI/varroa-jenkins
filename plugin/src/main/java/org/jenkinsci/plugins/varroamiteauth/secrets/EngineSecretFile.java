package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;

import hudson.model.Item;
import hudson.model.Run;

import java.io.ByteArrayInputStream;
import java.io.InputStream;
import java.util.List;

import org.jenkinsci.plugins.plaincredentials.FileCredentials;
import org.jenkinsci.plugins.plaincredentials.impl.FileCredentialsImpl;
import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/** The kind {@code secretFile}. */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineSecretFile extends EngineCredential implements FileCredentials {

    private static final long serialVersionUID = 1L;

    private final String filename;

    EngineSecretFile(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        super(declaration, item, run, requirements);
        this.filename = declaration.filename().isEmpty() ? declaration.id() : declaration.filename();
    }

    @Override
    public String getFileName() {
        return filename;
    }

    @Override
    public InputStream getContent() {
        return new ByteArrayInputStream(bytes("file"));
    }

    @Override
    Class<? extends Credentials> standardType() {
        return FileCredentialsImpl.class;
    }
}
