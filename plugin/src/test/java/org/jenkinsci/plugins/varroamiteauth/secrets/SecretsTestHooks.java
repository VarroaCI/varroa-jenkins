package org.jenkinsci.plugins.varroamiteauth.secrets;

import org.jenkinsci.plugins.varroamiteauth.MiteLoopbackClient;

/** The package-private test hooks that a test of the package above needs. */
public final class SecretsTestHooks {

    private SecretsTestHooks() {
    }

    /** Points the reads and the list at a stub, or at the mite again for null. The list is empty after that. */
    public static void setClient(MiteLoopbackClient client) {
        SecretsReader.setClientForTesting(client);
        SecretsDeclarations.get().resetForTesting();
    }
}
