package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.Folder;
import com.cloudbees.jenkins.plugins.sshcredentials.SSHUserPrivateKey;
import com.cloudbees.plugins.credentials.CredentialsProvider;
import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.common.StandardUsernamePasswordCredentials;
import com.cloudbees.plugins.credentials.domains.URIRequirementBuilder;
import com.sun.net.httpserver.HttpServer;

import hudson.remoting.Channel;
import hudson.security.ACL;

import java.io.IOException;
import java.io.InputStream;
import java.net.InetSocketAddress;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPairGenerator;
import java.util.Enumeration;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.logging.Level;
import java.util.stream.Stream;

import jenkins.security.MasterToSlaveCallable;

import org.jenkinsci.plugins.gitclient.GitHostKeyVerificationConfiguration;
import org.jenkinsci.plugins.gitclient.verifier.NoHostKeyVerificationStrategy;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.jvnet.hudson.test.LoggerRule;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

public class EngineOptionalKindsTest {

    private static final String PASSPHRASE = "stub-passphrase-" + SecretsHarness.TOKEN;

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public SecretsHarness engine = new SecretsHarness();

    @Rule
    public GitStub git = new GitStub();

    @Rule
    public LoggerRule logs = new LoggerRule().record(EngineKinds.class, Level.WARNING).capture(100);

    private static void acceptEachHostKey() {
        GitHostKeyVerificationConfiguration.get().setSshHostKeyVerificationStrategy(new NoHostKeyVerificationStrategy());
    }

    // ---- SSH ----

    @Test
    public void sshKeyChecksOut() throws Throwable {
        git.startSsh();
        // The engine can hold a key with no line end after its last line.
        engine.stub.declare("alpha", "a-key", "sshPrivateKey").literal("username", GitStub.USER)
                .field("privateKey", GitStub.pem(git.key).strip()).hosts(GitStub.HOST);
        sessions.then(j -> {
            engine.refresh();
            acceptEachHostKey();
            WorkflowRun run = SecretsHarness.start(j, "node { checkout([$class: 'GitSCM', branches: [[name: 'main']],"
                    + " userRemoteConfigs: [[url: '" + git.sshUrl() + "', credentialsId: 'a-key']]])\n"
                    + "echo \"file ${fileExists('Jenkinsfile')}\" }");
            SecretsHarness.assertSuccess(j, run);
            j.assertLogContains("file true", run);
            engine.assertLastRead("run", SecretsHarness.RUN_ID, GitStub.HOST, true);
            assertTrue(git.sshLogins.get() > 0);
            StoredValueSearch search = new StoredValueSearch(GitStub.pem(git.key));
            assertEquals(List.of(), search.filesIn(run.getRootDir().toPath()));
        });
    }

    @Test
    public void sshKeyStateHoldsNoValue() throws Throwable {
        KeyPairGenerator generator = KeyPairGenerator.getInstance("RSA");
        generator.initialize(2048);
        String key = GitStub.pem(generator.generateKeyPair());
        engine.stub.declare("alpha", "a-key", "sshPrivateKey")
                .field("username", GitStub.USER).field("privateKey", key).field("passphrase", PASSPHRASE);
        StoredValueSearch search = new StoredValueSearch(key, PASSPHRASE);
        sessions.then(j -> {
            engine.refresh();
            WorkflowRun run = SecretsHarness.start(j, "node { withCredentials([sshUserPrivateKey(credentialsId: 'a-key',"
                    + " keyFileVariable: 'KEY_FILE', passphraseVariable: 'PASSPHRASE', usernameVariable: 'NAME')]) {\n"
                    + "  input 'go'\n  echo \"${env.NAME} ${env.PASSPHRASE.length()} <${env.PASSPHRASE}> ${fileExists(env.KEY_FILE)}\"\n} }");
            SecretsHarness.awaitInput(run);
            engine.assertLastRead("run", SecretsHarness.RUN_ID, "", true);
            Path program = run.getRootDir().toPath().resolve("program.dat");
            SecretsHarness.await("the program holds the reference", () -> {
                try {
                    return Files.readString(program, StandardCharsets.ISO_8859_1).contains("a-key");
                } catch (IOException e) {
                    return false;
                }
            });
            assertEquals(List.of(), search.filesIn(run.getRootDir().toPath()));
        });
        SecretsHarness.newProcess();
        sessions.then(j -> {
            WorkflowRun run = SecretsHarness.run(j);
            SecretsHarness.proceed(run);
            SecretsHarness.assertSuccess(j, run);
            j.assertLogContains(GitStub.USER + " " + PASSPHRASE.length() + " <****> true", run);
            assertFalse(search.isIn(JenkinsRule.getLog(run).getBytes(StandardCharsets.UTF_8)));
        });
    }

    private static final class KeyOnAgent extends MasterToSlaveCallable<String, Exception> {
        private static final long serialVersionUID = 1L;
        private final SSHUserPrivateKey key;

        KeyOnAgent(SSHUserPrivateKey key) {
            this.key = key;
        }

        @Override
        public String call() {
            return key.getUsername() + key.getPrivateKeys().get(0) + key.getPassphrase().getPlainText();
        }
    }

    @Test
    public void agentGetsAKeyThatWorks() throws Throwable {
        engine.stub.declare("alpha", "a-key", "sshPrivateKey").literal("username", GitStub.USER)
                .field("privateKey", "stub key line\n").field("passphrase", PASSPHRASE).hosts(GitStub.HOST);
        sessions.then(j -> {
            engine.refresh();
            WorkflowJob job = SecretsHarness.job(j, "echo 'x'");
            SSHUserPrivateKey key = CredentialsProvider.findCredentialByIdInItem("a-key", SSHUserPrivateKey.class, job,
                    ACL.SYSTEM2, URIRequirementBuilder.fromUri("ssh://" + GitStub.HOST + "/a.git").build());
            Channel agent = (Channel) j.createOnlineSlave().getChannel();
            assertEquals(GitStub.USER + "stub key line\n" + PASSPHRASE, agent.call(new KeyOnAgent(key)));
        });
    }

    // ---- GitHub App ----

    /** The part of the GitHub API that makes an installation token. Each token is another text. */
    private static HttpServer gitHub(AtomicInteger tokens) throws IOException {
        HttpServer server = HttpServer.create(new InetSocketAddress(GitStub.HOST, 0), 0);
        server.createContext("/", exchange -> {
            String path = exchange.getRequestURI().getPath();
            String installation = "{\"id\":1,\"account\":{\"login\":\"acme\",\"id\":2},\"permissions\":{\"contents\":\"read\"}}";
            String answer = switch (path) {
                case "/app" -> "{\"id\":1,\"name\":\"stub\",\"owner\":{\"login\":\"acme\",\"id\":2}}";
                case "/app/installations" -> "[" + installation + "]";
                case "/app/installations/1/access_tokens" -> "{\"token\":\"" + token(tokens.incrementAndGet())
                        + "\",\"expires_at\":\"2099-01-01T00:00:00Z\",\"permissions\":{\"contents\":\"read\"}}";
                default -> "{}";
            };
            byte[] bytes = answer.getBytes(StandardCharsets.UTF_8);
            try (exchange) {
                exchange.getRequestBody().readAllBytes();
                exchange.getResponseHeaders().set("Content-Type", "application/json");
                exchange.sendResponseHeaders(path.endsWith("access_tokens") ? 201 : 200, bytes.length);
                exchange.getResponseBody().write(bytes);
            }
        });
        server.start();
        return server;
    }

    private static String token(int number) {
        return "stub-installation-token-" + number + "-5f1c0a7e93";
    }

    @Test
    public void installationTokenIsAReference() throws Throwable {
        AtomicInteger tokens = new AtomicInteger();
        HttpServer gitHub = gitHub(tokens);
        try {
            KeyPairGenerator generator = KeyPairGenerator.getInstance("RSA");
            generator.initialize(2048);
            String key = GitStub.pem(generator.generateKeyPair());
            engine.stub.declare("alpha", "an-app", "githubApp").field("appID", "1234").field("privateKey", key)
                    .field("apiUri", "http://" + GitStub.HOST + ":" + gitHub.getAddress().getPort())
                    .hosts("api.git.example.org");
            sessions.then(j -> {
                engine.refresh();
                WorkflowRun run = SecretsHarness.start(j, "withCredentials([usernamePassword(credentialsId: 'an-app',"
                        + " usernameVariable: 'NAME', passwordVariable: 'TOKEN')]) {\n  echo \"one <${env.TOKEN}>\"\n  input 'go'\n"
                        + "  echo \"${env.NAME} ends with ${env.TOKEN.length()} <${env.TOKEN}>\"\n}");
                SecretsHarness.awaitInput(run);
                assertEquals(1, tokens.get());
                j.assertLogContains("one <****>", run);
                Path program = run.getRootDir().toPath().resolve("program.dat");
                SecretsHarness.await("the program holds the reference", () -> {
                    try {
                        return Files.readString(program, StandardCharsets.ISO_8859_1).contains("an-app");
                    } catch (IOException e) {
                        return false;
                    }
                });
                assertEquals(List.of(), new StoredValueSearch(key, token(1)).filesIn(run.getRootDir().toPath()));
            });
            SecretsHarness.newProcess();
            sessions.then(j -> {
                WorkflowRun run = SecretsHarness.run(j);
                SecretsHarness.proceed(run);
                SecretsHarness.assertSuccess(j, run);
                assertEquals("the block gets a new token", 2, tokens.get());
                j.assertLogContains("1234 ends with " + token(2).length() + " <****>", run);
                assertFalse(new StoredValueSearch(key, token(1), token(2))
                        .isIn(JenkinsRule.getLog(run).getBytes(StandardCharsets.UTF_8)));

                // An item lookup, as a scan makes one, gives the token too.
                engine.refresh();
                StandardUsernamePasswordCredentials scan = CredentialsProvider.findCredentialByIdInItem("an-app",
                        StandardUsernamePasswordCredentials.class, run.getParent(), ACL.SYSTEM2,
                        URIRequirementBuilder.fromUri("https://api.git.example.org").build());
                assertEquals("1234", scan.getUsername());
                assertEquals(token(3), scan.getPassword().getPlainText());
            });
        } finally {
            gitHub.stop(0);
        }
    }

    // ---- No optional plugin ----

    @Test
    public void missingPluginIsNamed() throws Throwable {
        engine.stub.declare("alpha", "a-key", "sshPrivateKey").field("privateKey", "stub");
        engine.stub.declare("alpha", "an-app", "githubApp").field("privateKey", "stub");
        engine.stub.declare("alpha", "a-text", "secretText").field("secret", SecretsHarness.TOKEN);
        EngineKinds.setActiveForTesting(plugin -> false);
        sessions.then(j -> {
            engine.refresh();
            engine.refresh();
            assertEquals(List.of(
                    "A tenant declares a credential of the kind githubApp. Jenkins cannot give it, because the plugin"
                            + " github-branch-source is not active.",
                    "A tenant declares a credential of the kind sshPrivateKey. Jenkins cannot give it, because the plugin"
                            + " ssh-credentials is not active."), logs.getMessages().stream().sorted().toList());
            Folder tenant = j.jenkins.createProject(Folder.class, "alpha");
            assertEquals(List.of("a-text"), CredentialsProvider.lookupCredentialsInItem(
                    StandardCredentials.class, tenant, ACL.SYSTEM2).stream().map(StandardCredentials::getId).toList());
            assertNull(EngineKinds.typeOf("sshPrivateKey"));
            assertNull(EngineKinds.typeOf("another kind"));
        });
    }

    /** Has its own copy of each class of this package, and no class of the two optional plugins. */
    private static final class WithoutPlugins extends ClassLoader {

        private static final String PACKAGE = EngineKinds.class.getPackageName() + ".";

        WithoutPlugins() {
            super(EngineKinds.class.getClassLoader());
        }

        @Override
        protected Class<?> loadClass(String name, boolean resolve) throws ClassNotFoundException {
            if (name.startsWith("com.cloudbees.jenkins.plugins.sshcredentials.")
                    || name.startsWith("org.jenkinsci.plugins.github_branch_source.")) {
                throw new ClassNotFoundException(name);
            }
            if (!name.startsWith(PACKAGE)) {
                return super.loadClass(name, resolve);
            }
            synchronized (getClassLoadingLock(name)) {
                Class<?> loaded = findLoadedClass(name);
                if (loaded != null) {
                    return loaded;
                }
                try (InputStream in = getParent().getResourceAsStream(name.replace('.', '/') + ".class")) {
                    byte[] bytes = in.readAllBytes();
                    return defineClass(name, bytes, 0, bytes.length);
                } catch (IOException e) {
                    throw new ClassNotFoundException(name, e);
                }
            }
        }
    }

    /**
     * Jenkins reads each member of an extension at its start. This test links each class of the package
     * in the same way, with neither of the two plugins on the class path.
     */
    @Test
    public void eachOtherClassLinksWithoutThePlugins() throws Exception {
        ClassLoader loader = new WithoutPlugins();
        Path classes = Path.of(EngineKinds.class.getProtectionDomain().getCodeSource().getLocation().toURI())
                .resolve(EngineKinds.class.getPackageName().replace('.', '/'));
        int linked = 0;
        try (Stream<Path> files = Files.list(classes)) {
            for (String file : files.map(f -> f.getFileName().toString()).filter(f -> f.endsWith(".class")).toList()) {
                String name = EngineKinds.class.getPackageName() + "." + file.substring(0, file.length() - 6);
                if (name.contains(".EngineSshKey") || name.contains(".EngineGitHubApp") || name.contains("$SshKeys")
                        || name.contains("$GitHubApps")) {
                    continue;
                }
                Class<?> type = Class.forName(name, true, loader);
                assertEquals(loader, type.getClassLoader());
                assertNotNull(type.getDeclaredMethods());
                assertNotNull(type.getDeclaredConstructors());
                assertNotNull(type.getDeclaredFields());
                linked++;
            }
        }
        assertTrue("the test saw the package", linked > 20);

        boolean provider = false;
        Enumeration<URL> indexes = EngineKinds.class.getClassLoader().getResources("META-INF/annotations/hudson.Extension");
        while (indexes.hasMoreElements()) {
            try (InputStream in = indexes.nextElement().openStream()) {
                String index = new String(in.readAllBytes(), StandardCharsets.ISO_8859_1);
                provider |= index.contains("EngineCredentialsProvider");
                assertFalse(index.contains("EngineSshKey") || index.contains("EngineGitHubApp"));
            }
        }
        assertTrue("the test saw the extensions of Varroa", provider);
    }
}
