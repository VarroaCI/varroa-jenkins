package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.plugins.credentials.CredentialsNameProvider;
import com.cloudbees.plugins.credentials.common.StandardCredentials;

/**
 * Names a declared credential by its id and its description. The provider of Jenkins reads the user
 * name, so a list of credentials would read the engine.
 */
public final class EngineCredentialName extends CredentialsNameProvider<StandardCredentials> {

    @Override
    public String getName(StandardCredentials credential) {
        String description = credential.getDescription();
        return description.isEmpty() ? credential.getId() : credential.getId() + " (" + description + ")";
    }
}
