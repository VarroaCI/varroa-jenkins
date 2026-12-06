package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Result;
import hudson.model.Run;
import jenkins.model.CauseOfInterruption;
import jenkins.model.InterruptedBuildAction;

/**
 * The interruption cause a build carries when a Varroa cancel stops it.
 *
 * <p>The cause holds the Varroa actor of the cancel: a person, an API key
 * owner, a Tenant agent, or a Varroa service. A headless cell holds no
 * Jenkins {@code User} record for that actor, so {@link
 * CauseOfInterruption.UserInterruption} prints {@code Aborted by unknown}
 * for it. This cause names the actor itself, so the build log names the
 * actor and not the mite.
 *
 * <p>The base class prints {@link #getShortDescription()} to the build log,
 * and its view renders the same text on the build page, so the cause needs
 * no view of its own.
 *
 * <p>Two causes with the same actor are equal. {@link hudson.model.Executor}
 * adds a cause only when it holds no equal cause, so a repeated cancel by
 * one actor prints one line.
 */
public final class VarroaUserInterruption extends CauseOfInterruption {

    private static final long serialVersionUID = 1L;

    private final String userId;

    /** Creates a cause for {@code userId}. A null value reads as empty. */
    public VarroaUserInterruption(String userId) {
        this.userId = userId != null ? userId : "";
    }

    /** Answers the Varroa actor of the cancel, or the empty string. */
    public String getUserId() {
        return userId != null ? userId : "";
    }

    @Override
    public String getShortDescription() {
        String actor = getUserId();
        return actor.isEmpty() ? "Aborted through Varroa" : "Aborted by " + actor + " through Varroa";
    }

    /**
     * Answers the actor of the first Varroa cancel that stopped {@code run},
     * or the empty string.
     *
     * <p>It answers an actor only for a run whose result is {@code ABORTED}.
     * A pipeline can catch the interruption and end with another result, and
     * then no cancel stopped the run.
     *
     * @param run the run, possibly null
     * @return the actor, never null
     */
    public static String cancellerOf(Run<?, ?> run) {
        if (run == null || !Result.ABORTED.equals(run.getResult())) {
            return "";
        }
        for (InterruptedBuildAction action : run.getActions(InterruptedBuildAction.class)) {
            for (CauseOfInterruption cause : action.getCauses()) {
                if (cause instanceof VarroaUserInterruption) {
                    String actor = ((VarroaUserInterruption) cause).getUserId();
                    if (!actor.isEmpty()) {
                        return actor;
                    }
                }
            }
        }
        return "";
    }

    @Override
    public boolean equals(Object other) {
        return other instanceof VarroaUserInterruption
                && getUserId().equals(((VarroaUserInterruption) other).getUserId());
    }

    @Override
    public int hashCode() {
        return getUserId().hashCode();
    }
}
