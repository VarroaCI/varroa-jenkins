package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.cloudbees.plugins.credentials.CredentialsProvider;
import com.cloudbees.plugins.credentials.common.StandardCredentials;

import hudson.init.InitMilestone;
import hudson.init.Initializer;
import hudson.security.ACL;

import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;

import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

public class SecretsDeclarationsTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private final SecretsDeclarations list = SecretsDeclarations.get();

    private static List<String> ids(String tenant) {
        return SecretsDeclarations.get().of(tenant).stream().map(Declaration::id).toList();
    }

    private int asks() {
        return engine.stub.requestsFor(StubLoopback.DECLARATIONS_PATH).size();
    }

    @Test
    public void newRevisionChangesTheList() throws Exception {
        Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
        engine.stub.declare("alpha", "one", "secretText").literal("description", "[a]");
        engine.stub.declare("beta", "other", "usernamePassword").literal("username", "null");
        engine.refresh();
        assertEquals(List.of(new Declaration("one", "secretText", "[a]", "", "")), list.of("alpha"));
        assertEquals(List.of(new Declaration("other", "usernamePassword", "", "", "null")), list.of("beta"));
        assertEquals(List.of(), list.of("gamma"));

        engine.stub.declare("alpha", "two", "secretText");
        assertEquals("a list in the memory does not change on its own", List.of("one"), ids("alpha"));
        engine.refresh();
        assertEquals(List.of("one", "two"), ids("alpha"));

        int before = engine.stub.requests.size();
        assertEquals(2, CredentialsProvider.lookupCredentialsInItem(StandardCredentials.class, tenant, ACL.SYSTEM2).size());
        assertEquals("a lookup makes no call", before, engine.stub.requests.size());
    }

    @Test
    public void failedAnswerKeepsTheList() {
        engine.stub.declare("alpha", "one", "secretText");
        engine.refresh();
        for (Reply reply : List.of(new Reply(503, ""), new Reply(500, "x"), new Reply(200, "no list"),
                new Reply(200, "{\"tenants\":[{\"tenant\":\"alpha\"}]}"))) {
            engine.stub.setDeclarationsReply(reply);
            assertFalse(list.refresh());
            assertEquals(List.of("one"), ids("alpha"));
        }
        engine.stub.stop();
        assertFalse(list.refresh());
        assertEquals(List.of("one"), ids("alpha"));
    }

    @Test
    public void turnOffEmptiesTheList() {
        engine.stub.declare("alpha", "one", "secretText");
        engine.refresh();
        engine.stub.setDeclarationsReply(new Reply(404, ""));
        assertTrue(list.refresh());
        assertEquals(List.of(), ids("alpha"));
    }

    /** The mite sends no task declaration. The plugin refuses one too. */
    @Test
    public void aTaskDeclarationIsNotInTheList() {
        engine.stub.setDeclarationsReply(new Reply(200, "{\"revision\":\"r\",\"tenants\":[{\"tenant\":\"alpha\",\"credentials\":["
                + "{\"id\":\"task\",\"kind\":\"secretText\",\"use\":\"agentTask\"}]}]}"));
        engine.refresh();
        assertEquals(List.of(), ids("alpha"));
    }

    /** The start asks again until the first answer that is not 503. A test runs the later tasks itself. */
    @Test
    public void startAsksUntilAnAnswer() {
        engine.stub.declare("alpha", "one", "secretText");
        engine.stub.setDeclarationsReply(new Reply(503, ""));
        List<Runnable> later = java.util.Collections.synchronizedList(new ArrayList<>());
        list.start(60_000L, later::add);
        assertEquals("one question, and one planned", 1, asks());
        assertEquals(1, later.size());
        later.get(0).run();
        assertEquals(2, later.size());
        engine.stub.setDeclarationsReply(null);
        later.get(1).run();
        assertEquals(List.of("one"), ids("alpha"));
        assertEquals("no question is planned after an answer", 2, later.size());
        assertEquals(3, asks());
    }

    /** The answer never comes in this test, so the start ends only by its limit. */
    @Test
    public void startHasALimit() throws Exception {
        java.util.concurrent.CountDownLatch release = new java.util.concurrent.CountDownLatch(1);
        AtomicInteger later = new AtomicInteger();
        Thread holder = new Thread(() -> {
            synchronized (list) {
                try {
                    release.await();
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            }
        });
        holder.start();
        SecretsHarness.await("the list is busy", () -> holder.getState() == Thread.State.WAITING);
        list.start(50L, task -> later.incrementAndGet());
        assertEquals("the start did not wait for the answer", 0, asks());
        release.countDown();
        holder.join();
        SecretsHarness.await("the late answer counts", () -> asks() == 1);
        assertEquals(2_000L, SecretsDeclarations.START_WAIT_MILLIS);
        assertEquals(2_000L, SecretsDeclarations.RETRY_MILLIS);
        assertEquals(30_000L, new SecretsDeclarations.Refresher().getRecurrencePeriod());
    }

    @Test
    public void theListLoadsBeforeAnyJob() throws Exception {
        Initializer when = SecretsDeclarations.class.getMethod("loadBeforeJobs").getAnnotation(Initializer.class);
        assertEquals(InitMilestone.EXTENSIONS_AUGMENTED, when.after());
        assertEquals(InitMilestone.JOB_LOADED, when.before());
        // With no claim gate this controller is no member of a cell, so it asks nothing.
        SecretsDeclarations.loadBeforeJobs();
        assertEquals(0, asks());
        engine.stub.takeRunState();
        engine.stub.declare("alpha", "one", "secretText");
        SecretsDeclarations.loadBeforeJobs();
        assertEquals(List.of("one"), ids("alpha"));
    }
}
