package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.AbortException;

/**
 * A read of the secrets engine that failed. The message is for the build log. It names the role
 * and the reason, and it holds no value, no path, and no text of the engine.
 */
public final class SecretsException extends AbortException {

    private static final long serialVersionUID = 1L;

    static final String IDENTITY_UNAVAILABLE = "IdentityUnavailable";
    static final String IDENTITY_REFUSED = "IdentityRefused";
    static final String INVALID_REFERENCE = "InvalidReference";
    static final String TOO_LARGE = "TooLarge";

    private final String reason;
    private final String claim;
    private final boolean retry;

    SecretsException(String role, String reason, String claim, String text, boolean retry) {
        super("The role " + role + " got no secret. " + text + " (" + reason + ")");
        this.reason = reason;
        this.claim = claim;
        this.retry = retry;
    }

    /** The reason of the mite, for example {@code LoginRefused}. */
    public String getReason() {
        return reason;
    }

    /** The claim that the engine refused, or the empty string. */
    public String getClaim() {
        return claim;
    }

    /** Whether the same read can work later. */
    public boolean isRetry() {
        return retry;
    }
}
