package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.cloudbees.plugins.credentials.CredentialsMatchers;
import com.cloudbees.plugins.credentials.CredentialsProvider;
import com.cloudbees.plugins.credentials.CredentialsStoreAction;
import com.cloudbees.plugins.credentials.common.IdCredentials;
import com.cloudbees.plugins.credentials.common.StandardCertificateCredentials;
import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.common.StandardUsernamePasswordCredentials;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;
import com.cloudbees.plugins.credentials.domains.URIRequirementBuilder;

import hudson.model.Items;
import hudson.security.ACL;
import hudson.util.ListBoxModel;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.ObjectInputStream;
import java.io.ObjectOutputStream;
import java.nio.charset.StandardCharsets;
import java.security.KeyStore;
import java.util.List;

import jenkins.security.MasterToSlaveCallable;

import org.jenkinsci.plugins.plaincredentials.FileCredentials;
import org.jenkinsci.plugins.plaincredentials.StringCredentials;
import org.jenkinsci.plugins.varroamiteauth.StubLoopback;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

public class EngineCredentialsTest {

    private static final List<DomainRequirement> HOST =
            URIRequirementBuilder.fromUri("https://git.example.org:8443/acme/app.git").build();
    private static final byte[] BINARY = {0, 1, (byte) 0xff, (byte) 0xc3, 10, 13};

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    private Folder tenant;
    private WorkflowJob job;
    private byte[] keystore;

    /** A PKCS#12 file with no entry. The password protects it. */
    static byte[] keystore(String password) throws Exception {
        KeyStore store = KeyStore.getInstance("PKCS12");
        store.load(null, null);
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        store.store(out, password.toCharArray());
        return out.toByteArray();
    }

    @Before
    public void declare() throws Exception {
        tenant = j.jenkins.createProject(Folder.class, "alpha");
        job = tenant.createProject(WorkflowJob.class, "deploy");
        keystore = keystore(SecretsHarness.TOKEN);
        engine.stub.declare("alpha", "a-user", "usernamePassword").hosts("git.example.org")
                .literal("description", "The deploy user").field("username", "deploy").field("password", SecretsHarness.TOKEN);
        engine.stub.declare("alpha", "a-literal", "usernamePassword").hosts("git.example.org")
                .literal("username", "literal").field("password", SecretsHarness.TOKEN);
        engine.stub.declare("alpha", "a-text", "secretText").hosts("git.example.org").field("secret", SecretsHarness.TOKEN);
        engine.stub.declare("alpha", "a-file", "secretFile").hosts("git.example.org")
                .literal("filename", "kubeconfig").field("file", BINARY);
        engine.stub.declare("alpha", "a-cert", "certificate").hosts("git.example.org")
                .field("keystore", keystore).field("password", SecretsHarness.TOKEN);
        engine.refresh();
    }

    private <C extends IdCredentials> C find(Class<C> type, String id) {
        C found = CredentialsProvider.findCredentialByIdInItem(id, type, job, ACL.SYSTEM2, HOST);
        assertNotNull(id, found);
        return found;
    }

    @Test
    public void eachKindReadsItsFields() throws Exception {
        StandardUsernamePasswordCredentials user = find(StandardUsernamePasswordCredentials.class, "a-user");
        assertEquals(0, engine.declaredReads().size());
        assertEquals("deploy", user.getUsername());
        assertEquals(SecretsHarness.TOKEN, user.getPassword().getPlainText());
        assertFalse(user.isUsernameSecret());
        assertEquals("one lookup reads one time", 1, engine.declaredReads().size());
        engine.assertLastRead("item", "", "git.example.org", false);

        StandardUsernamePasswordCredentials literal = find(StandardUsernamePasswordCredentials.class, "a-literal");
        assertEquals("literal", literal.getUsername());
        assertEquals("a literal needs no read", 1, engine.declaredReads().size());

        assertEquals(SecretsHarness.TOKEN, find(StringCredentials.class, "a-text").getSecret().getPlainText());
        FileCredentials file = find(FileCredentials.class, "a-file");
        assertEquals("kubeconfig", file.getFileName());
        assertEquals("each byte arrives", new String(BINARY, StandardCharsets.ISO_8859_1),
                new String(file.getContent().readAllBytes(), StandardCharsets.ISO_8859_1));
        StandardCertificateCredentials certificate = find(StandardCertificateCredentials.class, "a-cert");
        assertEquals(0, certificate.getKeyStore().size());
        assertEquals(SecretsHarness.TOKEN, certificate.getPassword().getPlainText());

        engine.stub.declare("alpha", "a-cert", "certificate").hosts("git.example.org")
                .field("keystore", keystore).field("password", "stub-other-password");
        IllegalStateException wrong = assertThrows(IllegalStateException.class,
                find(StandardCertificateCredentials.class, "a-cert")::getKeyStore);
        assertEquals("The keystore of the credential a-cert is not a PKCS#12 file that its password opens.", wrong.getMessage());
    }

    @Test
    public void aRefusedReadGivesTheReason() {
        engine.stub.refuseSecrets("LoginRefused", "purpose", "The engine refuses the claim purpose of this build.", false);
        IllegalStateException refused = assertThrows(IllegalStateException.class,
                find(StringCredentials.class, "a-text")::getSecret);
        assertEquals("The credential a-text got no secret. The engine refuses the claim purpose of this build. (LoginRefused)",
                refused.getMessage());
        engine.stub.setSecretsReply(new StubLoopback.Reply(200, "{\"values\":[{\"field\":\"password\",\"value\":\"\"}]}"));
        assertEquals("The credential a-text has no field secret.", assertThrows(IllegalStateException.class,
                find(StringCredentials.class, "a-text")::getSecret).getMessage());
    }

    @Test
    public void listReadsNothing() throws Exception {
        ListBoxModel ids = CredentialsProvider.listCredentialsInItem(
                StandardCredentials.class, job, ACL.SYSTEM2, List.of(), CredentialsMatchers.always());
        assertTrue(ids.toString(), ids.stream().anyMatch(o -> o.name.equals("a-user (The deploy user)")));
        assertTrue(ids.stream().anyMatch(o -> o.name.equals("a-text") && o.value.equals("a-text")));

        JenkinsRule.WebClient web = j.createWebClient();
        String page = web.getPage(tenant, "credentials").getWebResponse().getContentAsString();
        String store = "credentials/store/" + CredentialsProvider.lookupStores(tenant).iterator().next()
                .getStoreAction().getUrlName();
        page += web.getPage(tenant, store + "/domain/_/").getWebResponse().getContentAsString();
        for (String id : List.of("a-user", "a-text", "a-file", "a-cert")) {
            assertTrue(id, page.contains(id));
            page += web.getPage(tenant, store + "/domain/_/credential/" + id + "/").getWebResponse().getContentAsString();
        }
        page += web.goTo("job/alpha/" + store + "/domain/_/api/json?depth=3", "application/json")
                .getWebResponse().getContentAsString();
        assertTrue(page.contains("The deploy user"));
        assertFalse("no page has a link to change a credential", page.contains("/update"));
        assertEquals("no page reads the engine", 0, engine.declaredReads().size());
        assertFalse(new StoredValueSearch(SecretsHarness.TOKEN).isIn(page.getBytes(StandardCharsets.UTF_8)));
    }

    /** Jenkins writes a credential as XML for its fingerprint, and a script can write one as an object. */
    @Test
    public void noFormOfTheObjectHoldsAValue() throws Exception {
        StoredValueSearch search = new StoredValueSearch(SecretsHarness.TOKEN);
        for (String id : List.of("a-user", "a-text", "a-file", "a-cert")) {
            StandardCredentials credential = find(StandardCredentials.class, id);
            ((EngineCredential) credential).field("any");
            ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            try (ObjectOutputStream out = new ObjectOutputStream(bytes)) {
                out.writeObject(credential);
            }
            String fingerprint = CredentialsStoreAction.FINGERPRINT_XML.toXML(credential);
            assertFalse(search.isIn((credential + Items.XSTREAM2.toXML(credential) + fingerprint)
                    .getBytes(StandardCharsets.UTF_8)));
            assertFalse(search.isIn(bytes.toByteArray()));
            assertEquals("each lookup has the same fingerprint", fingerprint,
                    CredentialsStoreAction.FINGERPRINT_XML.toXML(find(StandardCredentials.class, id)));
            EngineCredential back = (EngineCredential) new ObjectInputStream(
                    new ByteArrayInputStream(bytes.toByteArray())).readObject();
            assertTrue(assertThrows(IllegalStateException.class, () -> back.field("any"))
                    .getMessage().contains("Look it up again."));
        }
    }

    /** Uses each kind on an agent, which cannot ask the mite. */
    private static final class UseOnAgent extends MasterToSlaveCallable<String, Exception> {
        private static final long serialVersionUID = 1L;
        private final StandardUsernamePasswordCredentials user;
        private final StringCredentials text;
        private final FileCredentials file;
        private final StandardCertificateCredentials certificate;

        UseOnAgent(StandardUsernamePasswordCredentials user, StringCredentials text, FileCredentials file,
                StandardCertificateCredentials certificate) {
            this.user = user;
            this.text = text;
            this.file = file;
            this.certificate = certificate;
        }

        @Override
        public String call() throws Exception {
            return user.getUsername() + "|" + user.getPassword().getPlainText() + "|" + text.getSecret().getPlainText() + "|"
                    + new String(file.getContent().readAllBytes(), StandardCharsets.ISO_8859_1) + "|"
                    + certificate.getKeyStore().size();
        }
    }

    @Test
    public void agentGetsACopy() throws Exception {
        String got = j.createOnlineSlave().getChannel().call(new UseOnAgent(
                find(StandardUsernamePasswordCredentials.class, "a-user"), find(StringCredentials.class, "a-text"),
                find(FileCredentials.class, "a-file"), find(StandardCertificateCredentials.class, "a-cert")));
        assertEquals("deploy|" + SecretsHarness.TOKEN + "|" + SecretsHarness.TOKEN + "|"
                + new String(BINARY, StandardCharsets.ISO_8859_1) + "|0", got);
        assertEquals("one read for each credential", 4, engine.declaredReads().size());
    }
}
