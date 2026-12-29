package org.jenkinsci.plugins.varroamiteauth;

import java.lang.reflect.Proxy;
import java.nio.charset.StandardCharsets;
import java.util.Collections;
import java.util.List;

import org.jenkinsci.plugin.gitea.client.api.Gitea;
import org.jenkinsci.plugin.gitea.client.api.GiteaBranch;
import org.jenkinsci.plugin.gitea.client.api.GiteaCommit;
import org.jenkinsci.plugin.gitea.client.api.GiteaConnection;
import org.jenkinsci.plugin.gitea.client.api.GiteaIssueState;
import org.jenkinsci.plugin.gitea.client.api.GiteaPullRequest;
import org.jenkinsci.plugin.gitea.client.api.GiteaRepository;
import org.jenkinsci.plugin.gitea.client.api.GiteaVersion;
import org.jenkinsci.plugin.gitea.client.spi.GiteaConnectionFactory;
import org.jenkinsci.plugin.gitea.servers.GiteaServer;
import org.jenkinsci.plugin.gitea.servers.GiteaServers;

/**
 * A Gitea server for the real {@code GiteaSCMSource}, with no network. A
 * branch job then runs with the definition that its project gives it. The
 * file {@code META-INF/services} of the test resources names this class.
 */
public final class FakeGitea extends GiteaConnectionFactory {

    private static volatile String script;
    static volatile String branchTip;
    static volatile String pullTip;
    /** The source gives no tip for a closed pull request. */
    static volatile boolean pullIsOpen;

    /** Serves {@code jenkinsfile} at each commit until {@link #stop}. */
    static void start(String jenkinsfile) {
        script = jenkinsfile;
        branchTip = "a".repeat(40);
        pullTip = "c".repeat(40);
        pullIsOpen = true;
        GiteaServers.get().setServers(List.of(new GiteaServer("fake", "https://git.example.com", false, null)));
    }

    static void stop() {
        script = null;
    }

    @Override
    public boolean canOpen(Gitea gitea) {
        return script != null;
    }

    @Override
    public long priority(Gitea gitea) {
        return 1L;
    }

    @Override
    public GiteaConnection open(Gitea gitea) {
        return (GiteaConnection) Proxy.newProxyInstance(GiteaConnection.class.getClassLoader(),
                new Class<?>[] {GiteaConnection.class}, (proxy, method, args) -> answer(method.getName()));
    }

    private static Object answer(String method) {
        switch (method) {
            case "fetchRepository":
                GiteaRepository repository = new GiteaRepository();
                repository.setSshUrl("git@git.example.com:acme/api.git");
                return repository;
            case "fetchBranch":
                GiteaCommit commit = new GiteaCommit();
                commit.setId(branchTip);
                return new GiteaBranch("main", commit);
            case "fetchPullRequest":
                GiteaPullRequest pull = new GiteaPullRequest();
                pull.setState(pullIsOpen ? GiteaIssueState.OPEN : GiteaIssueState.CLOSED);
                pull.setBase(reference(branchTip));
                pull.setHead(reference(pullTip));
                return pull;
            case "fetchVersion":
                GiteaVersion version = new GiteaVersion();
                version.setVersion("1.21.0");
                return version;
            case "fetchCollaborators":
                return Collections.emptyList();
            case "checkFile":
                return true;
            case "fetchFile":
                return script.getBytes(StandardCharsets.UTF_8);
            default:
                return null;
        }
    }

    private static GiteaPullRequest.Reference reference(String commit) {
        GiteaPullRequest.Reference reference = new GiteaPullRequest.Reference();
        reference.setSha(commit);
        return reference;
    }
}
