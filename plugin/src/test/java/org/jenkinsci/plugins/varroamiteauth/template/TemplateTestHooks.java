package org.jenkinsci.plugins.varroamiteauth.template;

/** The package-private parts that a test of another package needs. */
public final class TemplateTestHooks {

    private TemplateTestHooks() {
    }

    /** Whether a template of {@code folder} finds the credential. */
    public static boolean findsCredential(String folder, String credentialsId) {
        return TemplateCredentialResolver.resolve(folder, credentialsId).found;
    }
}
