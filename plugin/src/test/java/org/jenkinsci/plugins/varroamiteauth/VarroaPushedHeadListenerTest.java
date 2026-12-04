package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import java.util.Collections;
import java.util.Map;
import jenkins.scm.api.SCMEvent;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadEvent;
import jenkins.scm.api.SCMNavigator;
import jenkins.scm.api.SCMRevision;
import jenkins.scm.api.SCMSource;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

/**
 * Tests which head events the listener records. The listener reads the event
 * payload reflectively, so the test payloads are plain Java objects.
 */
public class VarroaPushedHeadListenerTest {

    /** A payload with the getAction method that a forge plugin's event carries. */
    public static final class ActionPayload {
        private final Object action;

        public ActionPayload(Object action) {
            this.action = action;
        }

        public Object getAction() {
            return action;
        }
    }

    private static SCMHeadEvent<ActionPayload> event(SCMEvent.Type type, Object payload) {
        return new SCMHeadEvent<ActionPayload>(type, 0L, (ActionPayload) payload, "test") {
            @Override
            public boolean isMatch(SCMNavigator navigator) {
                return true;
            }

            @Override
            public String getSourceName() {
                return "repo";
            }

            @Override
            public Map<SCMHead, SCMRevision> heads(SCMSource source) {
                return Collections.emptyMap();
            }

            @Override
            public boolean isMatch(hudson.scm.SCM scm) {
                return true;
            }
        };
    }

    private enum Action {
        EDITED
    }

    @Before
    public void resetRegistryBefore() {
        PushedHeadRegistry.get().resetForTesting();
    }

    @After
    public void resetRegistryAfter() {
        PushedHeadRegistry.get().resetForTesting();
    }

    private static void record(SCMEvent.Type type, Object payload) {
        new VarroaPushedHeadListener().onSCMHeadEvent(event(type, new ActionPayload(payload)));
    }

    @Test
    public void recordsAPushEvent() {
        int before = PushedHeadRegistry.get().sizeForTesting();
        new VarroaPushedHeadListener().onSCMHeadEvent(event(SCMEvent.Type.CREATED, new ActionPayload("opened")));
        assertEquals(before + 1, PushedHeadRegistry.get().sizeForTesting());
    }

    @Test
    public void skipsAMetadataOnlyPullRequestEvent() {
        int before = PushedHeadRegistry.get().sizeForTesting();
        record(SCMEvent.Type.UPDATED, "edited");
        record(SCMEvent.Type.UPDATED, "ready_for_review");
        record(SCMEvent.Type.UPDATED, "converted_to_draft");
        record(SCMEvent.Type.UPDATED, Action.EDITED);
        assertEquals(before, PushedHeadRegistry.get().sizeForTesting());
    }

    @Test
    public void recordsASynchronizeEvent() {
        int before = PushedHeadRegistry.get().sizeForTesting();
        record(SCMEvent.Type.UPDATED, "synchronize");
        assertEquals(before + 1, PushedHeadRegistry.get().sizeForTesting());
    }

    @Test
    public void recordsAnEventWhoseActionIsNull() {
        int before = PushedHeadRegistry.get().sizeForTesting();
        record(SCMEvent.Type.CREATED, null);
        assertEquals(before + 1, PushedHeadRegistry.get().sizeForTesting());
    }

    @Test
    public void skipsARemovedEvent() {
        int before = PushedHeadRegistry.get().sizeForTesting();
        new VarroaPushedHeadListener().onSCMHeadEvent(event(SCMEvent.Type.REMOVED, new ActionPayload("closed")));
        assertEquals(before, PushedHeadRegistry.get().sizeForTesting());
    }

    @Test
    public void metadataOnlyIsFalseWithoutAnAction() {
        assertFalse(VarroaPushedHeadListener.metadataOnly("a String payload"));
        assertFalse(VarroaPushedHeadListener.metadataOnly(null));
        assertTrue(VarroaPushedHeadListener.metadataOnly(new ActionPayload("edited")));
        assertTrue(VarroaPushedHeadListener.metadataOnly(new ActionPayload(Action.EDITED)));
    }
}
