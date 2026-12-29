package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Action;
import hudson.model.Run;
import hudson.scm.SCM;

import java.lang.reflect.InvocationTargetException;
import java.util.Collection;
import java.util.List;
import java.util.Set;
import java.util.logging.Level;
import java.util.logging.Logger;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.jenkinsci.plugins.varroamiteauth.VarroaProvenanceAction.Code;

/**
 * Decides whether the Jenkinsfile of a plain job can come only from a
 * branch of the repository that the job names.
 *
 * <p>The rule admits an SCM on positive evidence alone. An empty refspec
 * gives only the branches of the remote, and a pull request ref of a fork
 * is not one of them. A value with a {@code $} is refused, because {@code
 * GitSCM} expands build parameters in it.
 *
 * <p>The git plugin is no dependency of the main code, so each read goes
 * through reflection. {@code getRepositories()} fills in a default
 * refspec, so the rule reads {@code getUserRemoteConfigs()}.
 */
final class VarroaPlainJobRule {

    private static final Logger LOGGER = Logger.getLogger(VarroaPlainJobRule.class.getName());

    private static final String GIT_SCM = "hudson.plugins.git.GitSCM";
    private static final String EXTENSIONS = "hudson.plugins.git.extensions.impl.";

    /** The extensions that select no commit and merge no commit. */
    private static final Set<String> ALLOWED_EXTENSIONS = Set.of(
            EXTENSIONS + "CloneOption",
            EXTENSIONS + "CheckoutOption",
            EXTENSIONS + "CleanBeforeCheckout",
            EXTENSIONS + "CleanCheckout",
            EXTENSIONS + "SparseCheckoutPaths",
            EXTENSIONS + "SubmoduleOption",
            EXTENSIONS + "LocalBranch",
            EXTENSIONS + "PruneStaleBranch",
            EXTENSIONS + "PruneStaleTag",
            EXTENSIONS + "GitLFSPull",
            EXTENSIONS + "RelativeTargetDirectory");

    /**
     * The two forms that name a branch of the remote. The git plugin tries
     * an entry with no prefix as a commit and as a tag too.
     */
    private static final Pattern BRANCH = Pattern.compile("(?:\\*/|refs/heads/)([A-Za-z0-9._/-]+)");

    private static final String BUILD_DATA = "hudson.plugins.git.util.BuildData";

    /** A name with one of these prefixes can select a ref that is no branch of the remote. */
    private static final List<String> REFUSED_PREFIXES =
            List.of("refs/", "remotes/", "origin/", "pull/", "pr/", "merge-requests/");

    private VarroaPlainJobRule() {
    }

    /** Answers whether the SCM has each condition. A read that fails answers false. */
    static boolean allows(SCM scm) {
        try {
            return check(scm) == Code.NONE;
        } catch (ReflectiveOperationException | RuntimeException | LinkageError e) {
            LOGGER.log(Level.FINE, "VarroaPlainJobRule: the SCM read failed", e);
            return false;
        }
    }

    /** Answers the first condition that the SCM does not have, or {@link Code#NONE}. */
    static Code check(SCM scm) throws ReflectiveOperationException {
        if (scm == null || !scm.getClass().getName().equals(GIT_SCM)) {
            return Code.SCM_TYPE;
        }
        Object remote = onlyOne(read(scm, "getUserRemoteConfigs"));
        if (remote == null) {
            return Code.SCM_REMOTE;
        }
        String url = text(read(remote, "getUrl"));
        if (url.isEmpty() || url.contains("$") || text(read(remote, "getName")).contains("$")) {
            return Code.SCM_REMOTE;
        }
        if (!text(read(remote, "getRefspec")).isEmpty()) {
            return Code.SCM_REFSPEC;
        }
        Object branch = onlyOne(read(scm, "getBranches"));
        if (branch == null || !isBranchName(text(read(branch, "getName")))) {
            return Code.SCM_BRANCH;
        }
        Object extensions = read(scm, "getExtensions");
        if (!(extensions instanceof Iterable)) {
            return Code.SCM_EXTENSION;
        }
        for (Object extension : (Iterable<?>) extensions) {
            if (extension == null || !ALLOWED_EXTENSIONS.contains(extension.getClass().getName())) {
                return Code.SCM_EXTENSION;
            }
        }
        return Code.NONE;
    }

    /**
     * Answers whether each full checkout of the definition chose the branch
     * of the entry. When the remote has no such branch, the git plugin takes
     * a tag or a local ref of a similar name, and a commit notification can
     * name each commit. The checkout keeps the ref that it chose in the run.
     * The ref name proves what Git resolved in the workspace. It does not
     * prove that the remote supplied the branch for this build.
     *
     * <p>A lightweight read and a replay keep no such record. The first one
     * fetches only {@code refs/heads/} of the remote. The second one reads
     * nothing, and the recorder takes the class of its source run.
     *
     * <p>Call this only for an SCM that {@link #check} admits, and only
     * before the script starts.
     */
    static boolean choseTheBranch(Run<?, ?> run, SCM scm) throws ReflectiveOperationException {
        String remote = text(read(onlyOne(read(scm, "getUserRemoteConfigs")), "getName"));
        Matcher entry = BRANCH.matcher(text(read(onlyOne(read(scm, "getBranches")), "getName")));
        if (!entry.matches()) {
            return false;
        }
        String wanted = "refs/remotes/" + (remote.isEmpty() ? "origin" : remote) + "/" + entry.group(1);
        for (Action action : run.getAllActions()) {
            if (!action.getClass().getName().equals(BUILD_DATA)) {
                continue;
            }
            Object revision = read(action, "getLastBuiltRevision");
            Object chosen = revision == null ? null : onlyOne(read(revision, "getBranches"));
            if (chosen == null || !wanted.equals(read(chosen, "getName"))) {
                return false;
            }
        }
        return true;
    }

    private static boolean isBranchName(String entry) {
        Matcher m = BRANCH.matcher(entry);
        return m.matches() && REFUSED_PREFIXES.stream().noneMatch(m.group(1)::startsWith);
    }

    /** Answers the one element of a collection. A null value and each other size answer null. */
    private static Object onlyOne(Object collection) {
        return collection instanceof Collection && ((Collection<?>) collection).size() == 1
                ? ((Collection<?>) collection).iterator().next()
                : null;
    }

    private static String text(Object value) {
        return value instanceof String ? ((String) value).trim() : "";
    }

    /**
     * Calls a public method with no argument. An error leaves the method,
     * so a caller never takes a failed read as an empty value.
     */
    static Object read(Object target, String method) throws ReflectiveOperationException {
        try {
            return target.getClass().getMethod(method).invoke(target);
        } catch (InvocationTargetException e) {
            throw new ReflectiveOperationException(method + " failed", e.getCause());
        }
    }
}
