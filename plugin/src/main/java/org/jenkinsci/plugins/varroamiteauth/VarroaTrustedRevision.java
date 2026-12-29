package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Run;

import java.net.URI;
import java.net.URISyntaxException;
import java.nio.charset.StandardCharsets;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMRevisionAction;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.mixin.ChangeRequestSCMHead;
import jenkins.scm.api.mixin.TagSCMHead;

/**
 * Decides whether a build has a revision that no step and no request
 * chose.
 *
 * <p>The definition of a branch job records the tip of its head before the
 * flow starts. The caller therefore reads the decision in {@code
 * FlowExecutionListener.onCreated}. A later step can add a revision to a
 * build that has none, and such a revision is not trusted.
 */
final class VarroaTrustedRevision {

    static final String TRUSTED = "trusted";
    static final String NONE = "none";

    private static final Logger LOGGER = Logger.getLogger(VarroaTrustedRevision.class.getName());

    /**
     * The limits of the recorder in UTF-8 bytes. It drops a record with a
     * longer value, and the sender sees no error. A cut value names another
     * thing, so a longer value gives {@link #NONE}.
     */
    static final int MAX_NAME_BYTES = 2048;
    private static final int MAX_COMMIT_BYTES = 64;

    /** The decision. {@link #TRUSTED} has each of the three values, and {@link #NONE} has no value. */
    static final class Decision {
        final String decision;
        final String repository;
        final String ref;
        final String commit;
        /** A read had an error, so the class of the build is not proven either. */
        final boolean readFailed;

        private Decision(String decision, String repository, String ref, String commit, boolean readFailed) {
            this.decision = decision;
            this.repository = repository;
            this.ref = ref;
            this.commit = commit;
            this.readFailed = readFailed;
        }

        static Decision none() {
            return new Decision(NONE, "", "", "", false);
        }
    }

    private VarroaTrustedRevision() {
    }

    /** Reads the decision for {@code run}. A read that fails gives {@link #NONE} with {@code readFailed}. */
    static Decision of(Run<?, ?> run, VarroaBuildClass.Result build) {
        try {
            if (!build.buildClass.equals(VarroaBuildClass.NOT_CHANGE_REQUEST)
                    && !build.buildClass.equals(VarroaBuildClass.CHANGE_REQUEST)) {
                return Decision.none();
            }
            if (build.source == null || build.head == null
                    || run.getAction(VarroaPinnedRevisionAction.class) != null) {
                return Decision.none();
            }
            String repository = repositoryOf(build.source);
            String ref = refOf(build.head);
            String commit = commitOf(run, build);
            if (!isValue(repository, MAX_NAME_BYTES) || !isValue(ref, MAX_NAME_BYTES)
                    || !isValue(commit, MAX_COMMIT_BYTES)) {
                return Decision.none();
            }
            return new Decision(TRUSTED, repository, ref, commit, false);
        } catch (ReflectiveOperationException | RuntimeException | LinkageError e) {
            LOGGER.log(Level.WARNING, "VarroaTrustedRevision: the read of the revision failed", e);
            return new Decision(NONE, "", "", "", true);
        }
    }

    private static boolean isValue(String value, int maxBytes) {
        return !value.isEmpty() && value.getBytes(StandardCharsets.UTF_8).length <= maxBytes;
    }

    /**
     * Answers the commit of the recorded tip. A run with no tip, and a tip
     * of another source or head, answer an empty string. A tip that names
     * no commit is a failed read.
     */
    private static String commitOf(Run<?, ?> run, VarroaBuildClass.Result build) throws ReflectiveOperationException {
        SCMRevisionAction action = run.getAction(SCMRevisionAction.class);
        VarroaSourceTipAction tip = run.getAction(VarroaSourceTipAction.class);
        if (action == null && tip == null) {
            return "";
        }
        if (action != null && !isTipOf(action, build)) {
            return "";
        }
        String commit = action != null ? VarroaRunRecorder.revisionHash(action.getRevision()) : tip.getCommit();
        if (commit.isEmpty()) {
            throw new ReflectiveOperationException("the tip names no commit");
        }
        return commit;
    }

    /** The name and the class identify a head. A source can make a tag head again with another time. */
    private static boolean isTipOf(SCMRevisionAction action, VarroaBuildClass.Result build) {
        SCMHead head = action.getRevision().getHead();
        return build.source.getId().equals(action.getSourceId())
                && build.head.getClass() == head.getClass() && build.head.getName().equals(head.getName());
    }

    /**
     * Answers the repository as an {@code https} address with no
     * credential, or an empty string. The remote of a Gitea source with an
     * SSH key is an {@code ssh} address, so its address comes from the
     * server, the owner, and the repository.
     */
    private static String repositoryOf(SCMSource source) throws ReflectiveOperationException {
        if (source.getClass().getName().equals(VarroaBuildClass.GITEA_SOURCE)) {
            Object server = VarroaPlainJobRule.read(source, "getServerUrl");
            Object owner = VarroaPlainJobRule.read(source, "getRepoOwner");
            Object repository = VarroaPlainJobRule.read(source, "getRepository");
            if (!(server instanceof String) || !(owner instanceof String) || !(repository instanceof String)) {
                return "";
            }
            String base = baseOf((String) server);
            return base.isEmpty() ? "" : base + "/" + owner + "/" + repository;
        }
        String url = String.valueOf(VarroaPlainJobRule.read(source, "getRemote"));
        return url.regionMatches(true, 0, "https://", 0, 8) ? VarroaLibrarySources.stripCredentials(url) : "";
    }

    /**
     * Answers the {@code https} address of a server with no slash at the
     * end. A user, a query, and a fragment can hold a credential, so an
     * address with one of them answers an empty string. The path stays,
     * because a server can have a context path.
     */
    private static String baseOf(String server) {
        URI uri;
        try {
            uri = new URI(server.trim());
        } catch (URISyntaxException e) {
            return "";
        }
        if (!"https".equalsIgnoreCase(uri.getScheme()) || uri.getHost() == null || uri.getRawUserInfo() != null
                || uri.getRawQuery() != null || uri.getRawFragment() != null) {
            return "";
        }
        return ("https://" + uri.getHost() + (uri.getPort() < 0 ? "" : ":" + uri.getPort()) + uri.getRawPath())
                .replaceAll("/+$", "");
    }

    /** Answers the ref of a head of a proven class. */
    private static String refOf(SCMHead head) {
        if (head instanceof ChangeRequestSCMHead) {
            return "refs/pull/" + ((ChangeRequestSCMHead) head).getId() + "/head";
        }
        return (head instanceof TagSCMHead ? "refs/tags/" : "refs/heads/") + head.getName();
    }
}
