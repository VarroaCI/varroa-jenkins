package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.NameWith;
import com.cloudbees.plugins.credentials.common.StandardCertificateCredentials;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;
import com.cloudbees.plugins.credentials.impl.CertificateCredentialsImpl;

import hudson.model.Item;
import hudson.model.Run;
import hudson.util.Secret;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.security.GeneralSecurityException;
import java.security.KeyStore;
import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;

/** The kind {@code certificate}: a PKCS#12 keystore and its password. */
@NameWith(value = EngineCredentialName.class, priority = 100)
public final class EngineCertificate extends EngineCredential implements StandardCertificateCredentials {

    private static final long serialVersionUID = 1L;

    EngineCertificate(Declaration declaration, Item item, Run<?, ?> run, List<DomainRequirement> requirements) {
        super(declaration, item, run, requirements);
    }

    @Override
    public Secret getPassword() {
        Secret password = field("password");
        return password == null ? Secret.fromString("") : password;
    }

    @Override
    public KeyStore getKeyStore() {
        try {
            KeyStore store = KeyStore.getInstance("PKCS12");
            store.load(new ByteArrayInputStream(bytes("keystore")), getPassword().getPlainText().toCharArray());
            return store;
        } catch (GeneralSecurityException | IOException e) {
            throw Source.failure("The keystore of the credential " + getId()
                    + " is not a PKCS#12 file that its password opens.", null);
        }
    }

    @Override
    Class<? extends Credentials> standardType() {
        return CertificateCredentialsImpl.class;
    }
}
