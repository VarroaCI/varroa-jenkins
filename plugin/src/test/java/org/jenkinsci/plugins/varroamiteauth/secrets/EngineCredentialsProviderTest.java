package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.cloudbees.hudson.plugins.folder.properties.FolderCredentialsProvider.FolderCredentialsProperty;
import com.cloudbees.plugins.credentials.CredentialsProvider;
import com.cloudbees.plugins.credentials.CredentialsScope;
import com.cloudbees.plugins.credentials.CredentialsStore;
import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.domains.Domain;
import com.cloudbees.plugins.credentials.domains.DomainCredentials;

import hudson.model.Item;
import hudson.model.Result;
import hudson.security.ACL;
import hudson.util.Secret;

import java.util.ArrayList;
import java.util.List;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.plaincredentials.StringCredentials;
import org.jenkinsci.plugins.plaincredentials.impl.StringCredentialsImpl;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback.Reply;
import org.jenkinsci.plugins.varroamiteauth.template.TemplateTestHooks;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

public class EngineCredentialsProviderTest {

    private static final String OF_THE_FOLDER = "stub-of-the-kubernetes-secret";
    private static final String BLOCK = "withCredentials([string(credentialsId: 'a-text', variable: 'TEXT')]) {\n"
            + "  echo \"length ${env.TEXT.length()} <${env.TEXT}>\"\n}\n";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private void declareText() {
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", SecretsHarness.TOKEN);
        engine.refresh();
    }

    /** Puts a credential in the folder, as the operator does for a Kubernetes Secret. */
    private static void putInFolder(Item job) throws Exception {
        Folder tenant = (Folder) job.getParent();
        tenant.addProperty(new FolderCredentialsProperty(new DomainCredentials[] {new DomainCredentials(Domain.global(),
                new ArrayList<>(List.of(new StringCredentialsImpl(
                        CredentialsScope.GLOBAL, "a-text", null, Secret.fromString(OF_THE_FOLDER)))))}));
    }

    private static StringCredentials byId(Item item) {
        return CredentialsProvider.findCredentialByIdInItem("a-text", StringCredentials.class, item, ACL.SYSTEM2, List.of());
    }

    @Test
    public void providerServesOnlyItsTenantFolder() throws Exception {
        declareText();
        WorkflowJob own = SecretsHarness.job(j, BLOCK);
        assertNotNull(byId(own));
        assertNotNull(byId((Folder) own.getParent()));
        int before = engine.stub.requests.size();

        Folder other = j.jenkins.createProject(Folder.class, "beta");
        Folder sameName = other.createProject(Folder.class, "alpha");
        assertNull("a job of another tenant", byId(other.createProject(WorkflowJob.class, "deploy")));
        assertNull("another tenant with a folder of this name", byId(sameName));
        assertNull("the system", CredentialsProvider.findCredentialByIdInItemGroup(
                "a-text", StringCredentials.class, Jenkins.get(), ACL.SYSTEM2, List.of()));
        assertNull("no item", byId(null));
        assertNull("a person", CredentialsProvider.findCredentialByIdInItem(
                "a-text", StringCredentials.class, own, Jenkins.ANONYMOUS2, List.of()));
        assertEquals("the mite gets no request", before, engine.stub.requests.size());
    }

    @Test
    public void presentPipelineReadsTheEngine() throws Exception {
        declareText();
        WorkflowRun run = SecretsHarness.start(j, BLOCK);
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("length " + SecretsHarness.TOKEN.length() + " <****>", run);
        engine.assertLastRead("run", SecretsHarness.RUN_ID, "", true);
        assertEquals("alpha/deploy", engine.declaredReads().get(0).getString("item_path"));
    }

    @Test
    public void engineWinsForTheSameId() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, BLOCK);
        putInFolder(job);
        assertEquals(OF_THE_FOLDER, byId(job).getSecret().getPlainText());
        declareText();
        assertTrue(byId(job) instanceof EngineSecretText);
        WorkflowRun run = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).get();
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("length " + SecretsHarness.TOKEN.length() + " <****>", run);
        assertEquals("a list has the id one time", 1, CredentialsProvider.listCredentialsInItem(StandardCredentials.class,
                job, ACL.SYSTEM2, List.of(), com.cloudbees.plugins.credentials.CredentialsMatchers.withId("a-text")).size());
    }

    @Test
    public void refusedReadNeverFallsBack() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, BLOCK);
        putInFolder(job);
        declareText();
        engine.stub.refuseSecrets("EngineLocked", "", "The secrets engine is locked.", true);
        WorkflowRun run = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).get();
        j.assertBuildStatus(Result.FAILURE, run);
        j.assertLogContains("The credential a-text got no secret. The secrets engine is locked. (EngineLocked)", run);
        j.assertLogNotContains("length ", run);
    }

    @Test
    public void templateFindsADeclaredId() throws Exception {
        declareText();
        SecretsHarness.job(j, BLOCK);
        assertTrue(TemplateTestHooks.findsCredential("alpha", "a-text"));
        assertFalse(TemplateTestHooks.findsCredential("alpha", "another"));
        assertFalse("a template with no tenant", TemplateTestHooks.findsCredential("", "a-text"));
        assertEquals(0, engine.declaredReads().size());
    }

    @Test
    public void providerWithFeatureOff() throws Exception {
        WorkflowJob job = SecretsHarness.job(j, BLOCK);
        putInFolder(job);
        declareText();
        engine.stub.setDeclarationsReply(new Reply(404, ""));
        engine.refresh();
        int before = engine.stub.requests.size();
        assertEquals("the turn-off gives the Kubernetes Secret back", OF_THE_FOLDER, byId(job).getSecret().getPlainText());
        for (CredentialsStore store : CredentialsProvider.lookupStores(job)) {
            assertFalse(store instanceof EngineCredentialsProvider.Store);
        }
        assertEquals("a lookup makes no call", before, engine.stub.requests.size());
        WorkflowRun run = (WorkflowRun) job.scheduleBuild2(0, StubLoopback.runId(SecretsHarness.RUN_ID)).get();
        SecretsHarness.assertSuccess(j, run);
        j.assertLogContains("length " + OF_THE_FOLDER.length(), run);
        assertNull(run.getAction(VarroaSecretsMark.class));
        assertEquals(0, engine.stub.requestsFor(StubLoopback.SECRETS_READ_PATH).size());
    }

    @Test
    public void noPersonChangesTheStore() throws Exception {
        declareText();
        Folder tenant = (Folder) SecretsHarness.job(j, BLOCK).getParent();
        CredentialsStore store = CredentialsProvider.lookupStores(tenant).iterator().next();
        assertTrue(store instanceof EngineCredentialsProvider.Store);
        assertTrue(store.hasPermission2(ACL.SYSTEM2, CredentialsProvider.VIEW));
        assertFalse(store.hasPermission2(ACL.SYSTEM2, CredentialsProvider.CREATE));
        assertFalse(store.hasPermission2(Jenkins.ANONYMOUS2, CredentialsProvider.VIEW));
        StringCredentialsImpl added = new StringCredentialsImpl(CredentialsScope.GLOBAL, "x", null, Secret.fromString("x"));
        assertThrows(UnsupportedOperationException.class, () -> store.addCredentials(Domain.global(), added));
        assertThrows(UnsupportedOperationException.class, () -> store.removeCredentials(Domain.global(), added));
        assertThrows(UnsupportedOperationException.class, () -> store.updateCredentials(Domain.global(), added, added));
    }
}
