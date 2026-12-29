package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.InvisibleAction;

import jenkins.scm.api.SCMRevision;

/**
 * Keeps the head commit that a template definition fetched before the flow
 * of its build started.
 *
 * <p>It is no {@code SCMRevisionAction}. {@code checkout scm} reads the
 * first action of that class, and {@link VarroaPinnedRevisionAction} counts
 * them, so one more would change the commit of a build.
 */
public final class VarroaSourceTipAction extends InvisibleAction {

    private final String commit;

    public VarroaSourceTipAction(String commit) {
        this.commit = commit;
    }

    /** Makes the action of a fetched head, with the commit that the forge knows for it. */
    public static VarroaSourceTipAction of(SCMRevision head) {
        return new VarroaSourceTipAction(VarroaRunRecorder.revisionHash(head));
    }

    /** Answers the head commit, or an empty string for a revision that names none. */
    public String getCommit() {
        return commit == null ? "" : commit;
    }
}
