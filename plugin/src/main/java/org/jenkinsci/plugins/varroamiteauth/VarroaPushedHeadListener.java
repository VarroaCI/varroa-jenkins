package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import java.lang.reflect.Method;
import java.util.Locale;
import java.util.Set;
import java.util.logging.Level;
import java.util.logging.Logger;
import jenkins.scm.api.SCMEvent;
import jenkins.scm.api.SCMEventListener;
import jenkins.scm.api.SCMHeadEvent;

/**
 * Records each create or update head event in {@link PushedHeadRegistry}.
 * An event whose payload action only edits pull request metadata names a head
 * with no new commit, so it is not recorded.
 *
 * <p>Jenkins calls the listeners with the highest ordinal first. The ordinal
 * must stay above the ordinal of the branch-api listeners, so that a push is
 * recorded before branch-api indexes the new branch job.
 */
@Extension(ordinal = 1000)
public class VarroaPushedHeadListener extends SCMEventListener {

    private static final Logger LOGGER = Logger.getLogger(VarroaPushedHeadListener.class.getName());

    /**
     * Pull request actions that change metadata only. The forge plugins
     * report them with the same head event type as a push.
     */
    static final Set<String> METADATA_ACTIONS = Set.of("edited", "ready_for_review", "converted_to_draft");

    @Override
    public void onSCMHeadEvent(SCMHeadEvent<?> event) {
        SCMEvent.Type type = event.getType();
        if ((type == SCMEvent.Type.CREATED || type == SCMEvent.Type.UPDATED)
                && !metadataOnly(event.getPayload())) {
            PushedHeadRegistry.get().record(event);
        }
    }

    /**
     * Reports whether a payload names a metadata-only pull request action.
     *
     * <p>The read is reflective because no forge plugin is a compile
     * dependency. A payload without a readable action is not metadata-only.
     */
    static boolean metadataOnly(Object payload) {
        if (payload == null) {
            return false;
        }
        try {
            Method getAction = payload.getClass().getMethod("getAction");
            Object action = getAction.invoke(payload);
            return METADATA_ACTIONS.contains(String.valueOf(action).toLowerCase(Locale.ROOT));
        } catch (Exception e) {
            LOGGER.log(Level.FINE, "no readable action on the head event payload", e);
            return false;
        }
    }
}
