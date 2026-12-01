package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import hudson.util.XStream2;

import org.junit.Test;

/**
 * Proves a restored intent action never holds claim state. XStream2 skips a
 * transient field on write, but it still reads that field when a stored
 * file names it. The restore must clear the grant, the granted number, and
 * the number conflict anyway.
 */
public class VarroaIntentActionRestoreTest {

    /** Inserts {@code elements} as the first children of the root element of {@code xml}. */
    private static String withElements(String xml, String elements) {
        int rootEnd = xml.indexOf('>') + 1;
        return xml.substring(0, rootEnd) + elements + xml.substring(rootEnd);
    }

    @Test
    public void aStoredGrantedElementRestoresWithoutTheGrant() {
        VarroaIntentAction action = new VarroaIntentAction("run-7", "", null, System.currentTimeMillis());
        action.setIntentKey("key-7");
        action.setGranted(true);
        action.setGrantedNumber(7L);

        XStream2 xstream = new XStream2();
        String xml = xstream.toXML(action);
        assertFalse("a granted action writes no granted element", xml.contains("<granted>"));
        assertFalse("a granted action writes no granted number", xml.contains("<grantedNumber>"));

        // Insert the element a queue file holds when the grant was saved.
        String stored = withElements(xml, "<granted>true</granted>");
        assertTrue("the stored file names the granted element", stored.contains("<granted>true</granted>"));

        VarroaIntentAction restored = (VarroaIntentAction) xstream.fromXML(stored);

        assertFalse("a restored action holds no grant", restored.isGranted());
        assertEquals("run-7", restored.getRunId());
        assertEquals("key-7", restored.getIntentKey());
        assertEquals(0L, restored.getGrantedNumber());
    }

    @Test
    public void aStoredNumberConflictRestoresWithoutTheNumbers() {
        VarroaIntentAction action = new VarroaIntentAction("run-8", "", null, System.currentTimeMillis());
        action.setIntentKey("key-8");
        action.setGrantedNumber(4L);
        action.setNumberConflict(3L);

        XStream2 xstream = new XStream2();
        String xml = xstream.toXML(action);
        assertFalse("an action writes no granted number", xml.contains("<grantedNumber>"));
        assertFalse("an action writes no number conflict", xml.contains("<numberConflict>"));

        // Insert the elements a queue file holds when the numbers were saved.
        String stored = withElements(xml, "<grantedNumber>4</grantedNumber><numberConflict>3</numberConflict>");

        VarroaIntentAction restored = (VarroaIntentAction) xstream.fromXML(stored);

        assertEquals("a restored action holds no granted number", 0L, restored.getGrantedNumber());
        assertEquals("a restored action holds no number conflict", 0L, restored.getNumberConflict());
        assertEquals("run-8", restored.getRunId());
        assertEquals("key-8", restored.getIntentKey());
    }
}
