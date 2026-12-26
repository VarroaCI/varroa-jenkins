package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.sun.net.httpserver.HttpServer;

import hudson.Util;
import hudson.plugins.git.GitSCM;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;

import org.apache.sshd.common.config.keys.KeyUtils;
import org.apache.sshd.server.SshServer;
import org.apache.sshd.server.keyprovider.SimpleGeneratorHostKeyProvider;
import org.apache.sshd.server.shell.InvertedShellWrapper;
import org.apache.sshd.server.shell.ProcessShell;
import org.junit.rules.ExternalResource;

import static org.junit.Assert.assertEquals;

/**
 * A private Git repository of this test process. HTTP needs {@link #USER} and {@link #password}, and
 * SSH needs {@link #key}. Its branch {@code main} has a Jenkinsfile and a library.
 */
final class GitStub extends ExternalResource {

    static final String HOST = "127.0.0.1";
    static final String USER = "stub-git";
    static final String LIBRARY_LINE = "the stub library";

    final String password = "stub-git-password-" + Util.getDigestOf(Long.toString(System.nanoTime()));
    final AtomicInteger accepted = new AtomicInteger();
    final AtomicInteger sshLogins = new AtomicInteger();
    KeyPair key;

    private Path root;
    private HttpServer http;
    private SshServer ssh;

    @Override
    protected void before() throws Exception {
        root = Files.createTempDirectory("git-stub");
        Path work = Files.createDirectories(root.resolve("work"));
        git(work, "init", "-q", "-b", "main");
        write("Jenkinsfile", "echo 'from the repository'");
        write("vars/stubLibrary.groovy", "def call() { echo '" + LIBRARY_LINE + "' }");
        git(root, "clone", "-q", "--bare", "work", "app.git");
        publish();

        String expected = "Basic " + Base64.getEncoder().encodeToString((USER + ":" + password).getBytes(StandardCharsets.UTF_8));
        http = HttpServer.create(new InetSocketAddress(HOST, 0), 0);
        http.createContext("/", exchange -> {
            try (exchange) {
                if (!expected.equals(exchange.getRequestHeaders().getFirst("Authorization"))) {
                    exchange.getResponseHeaders().set("WWW-Authenticate", "Basic realm=\"stub\"");
                    exchange.sendResponseHeaders(401, -1);
                    return;
                }
                accepted.incrementAndGet();
                Path file = root.resolve(URLDecoder.decode(exchange.getRequestURI().getPath(), StandardCharsets.UTF_8)
                        .substring(1)).normalize();
                if (!file.startsWith(root) || !Files.isRegularFile(file)) {
                    exchange.sendResponseHeaders(404, -1);
                    return;
                }
                byte[] content = Files.readAllBytes(file);
                exchange.sendResponseHeaders(200, content.length == 0 ? -1 : content.length);
                exchange.getResponseBody().write(content);
            }
        });
        http.start();
    }

    /** Starts the SSH server with a new key. */
    void startSsh() throws Exception {
        KeyPairGenerator generator = KeyPairGenerator.getInstance("RSA");
        generator.initialize(2048);
        key = generator.generateKeyPair();
        ssh = SshServer.setUpDefaultServer();
        ssh.setHost(HOST);
        ssh.setPort(0);
        ssh.setKeyPairProvider(new SimpleGeneratorHostKeyProvider());
        ssh.setPublickeyAuthenticator((user, offered, session) -> {
            boolean known = USER.equals(user) && KeyUtils.compareKeys(key.getPublic(), offered);
            if (known) {
                sshLogins.incrementAndGet();
            }
            return known;
        });
        ssh.setCommandFactory((channel, command) -> {
            if (!command.equals("git-upload-pack '/app.git'")) {
                throw new IOException("the stub serves no " + command);
            }
            return new InvertedShellWrapper(new ProcessShell("git", "upload-pack", root.resolve("app.git").toString()));
        });
        ssh.start();
    }

    /** The private key as a PKCS#8 text. */
    static String pem(KeyPair pair) {
        return "-----BEGIN PRIVATE KEY-----\n" + Base64.getMimeEncoder(64, new byte[] {'\n'})
                .encodeToString(pair.getPrivate().getEncoded()) + "\n-----END PRIVATE KEY-----\n";
    }

    String url() {
        return "http://" + HOST + ":" + http.getAddress().getPort() + "/app.git";
    }

    String sshUrl() {
        return "ssh://" + USER + "@" + HOST + ":" + ssh.getPort() + "/app.git";
    }

    GitSCM scm(String url, String credentialsId) {
        return new GitSCM(GitSCM.createRepoList(url, credentialsId),
                List.of(new hudson.plugins.git.BranchSpec("*/main")), null, null, List.of());
    }

    /** A {@code library} step for the library of this repository. */
    String libraryStep(String credentialsId) {
        return "library identifier: 'stub@main', retriever: modernSCM([$class: 'GitSCMSource', remote: '" + url()
                + "', credentialsId: '" + credentialsId + "'])";
    }

    /** Commits a file to {@code main} and serves it. */
    void commit(String path, String content) throws Exception {
        write(path, content);
        git(root.resolve("work"), "push", "-q", root.resolve("app.git").toString(), "main");
        publish();
    }

    private void write(String path, String content) throws Exception {
        Path work = root.resolve("work");
        Files.createDirectories(work.resolve(path).getParent());
        Files.writeString(work.resolve(path), content);
        git(work, "add", path);
        git(work, "-c", "user.name=stub", "-c", "user.email=stub@example.org", "commit", "-q", "-m", "Add " + path);
    }

    /** The HTTP server gives files only, so the list of the branches must be a file. */
    private void publish() throws Exception {
        git(root.resolve("app.git"), "update-server-info");
    }

    private static void git(Path directory, String... args) throws Exception {
        List<String> command = new ArrayList<>(List.of("git"));
        command.addAll(Arrays.asList(args));
        Process process = new ProcessBuilder(command).directory(directory.toFile()).redirectErrorStream(true).start();
        String out = new String(process.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
        assertEquals("git " + command + ": " + out, 0, process.waitFor());
    }

    @Override
    protected void after() {
        http.stop(0);
        try {
            if (ssh != null) {
                ssh.stop(true);
            }
            Util.deleteRecursive(root.toFile());
        } catch (IOException e) {
            throw new AssertionError(e);
        }
    }
}
