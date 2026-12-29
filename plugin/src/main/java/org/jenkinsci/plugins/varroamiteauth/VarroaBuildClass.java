package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.ItemGroup;
import hudson.model.Job;
import hudson.model.Run;
import hudson.scm.SCM;

import java.nio.charset.StandardCharsets;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.branch.Branch;
import jenkins.branch.MultiBranchProject;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.mixin.ChangeRequestSCMHead2;

import org.jenkinsci.plugins.varroamiteauth.VarroaProvenanceAction.Code;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.multibranch.BranchJobProperty;

/**
 * Reads the class of a build and its branch from the configuration of its
 * job, and never from a pipeline step.
 *
 * <p>The class needs positive evidence. A type that no test proves gives
 * {@link #UNKNOWN}. The code compares exact class names, because a
 * subclass can answer a safe origin for a missing value: the GitHub plugin
 * has such subclasses for old saved data. The two forge plugins can be
 * absent, so no class of them is named here as a type.
 */
final class VarroaBuildClass {

    static final String NOT_CHANGE_REQUEST = "not_change_request";
    static final String CHANGE_REQUEST = "change_request";
    static final String FORK = "fork";
    static final String UNKNOWN = "unknown";

    private static final Logger LOGGER = Logger.getLogger(VarroaBuildClass.class.getName());

    private static final String GITEA = "org.jenkinsci.plugin.gitea.";
    private static final String GITHUB = "org.jenkinsci.plugins.github_branch_source.";

    static final String GITEA_SOURCE = GITEA + "GiteaSCMSource";
    private static final String GITHUB_SOURCE = GITHUB + "GitHubSCMSource";

    /** The proven head classes of one source class. */
    private static final class Proven {
        final String branch;
        final String tag;
        final String pullRequest;
        final String originOwner;
        final String originRepository;

        Proven(String branch, String tag, String pullRequest, String originOwner, String originRepository) {
            this.branch = branch;
            this.tag = tag;
            this.pullRequest = pullRequest;
            this.originOwner = originOwner;
            this.originRepository = originRepository;
        }
    }

    /** The proven list, by the class name of the source. An entry needs a test for each line of the class table. */
    private static final Map<String, Proven> PROVEN = Map.of(
            GITEA_SOURCE, new Proven(GITEA + "BranchSCMHead", GITEA + "TagSCMHead", GITEA + "PullRequestSCMHead",
                    "getOriginOwner", "getOriginRepository"),
            GITHUB_SOURCE, new Proven(GITHUB + "BranchSCMHead", GITHUB + "GitHubTagSCMHead",
                    GITHUB + "PullRequestSCMHead", "getSourceOwner", "getSourceRepo"));

    /** The definitions whose script is in the configuration of the job, or in a template of an administrator. */
    private static final Set<String> CONFIGURED_SCRIPTS = Set.of(
            "org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition",
            "org.jenkinsci.plugins.varroamiteauth.template.VarroaTemplateFlowDefinition");

    /**
     * The definitions of a branch job that read the script, or the template
     * marker, at the recorded tip. Another one can take its script from
     * another place.
     */
    private static final Set<String> BRANCH_SCRIPTS = Set.of(
            "org.jenkinsci.plugins.workflow.multibranch.SCMBinder",
            "org.jenkinsci.plugins.varroamiteauth.template.VarroaMarkerFlowDefinition");

    /** The class and the branch of one build. */
    static final class Result {
        final String buildClass;
        final String sourceBranch;
        /** The cause of the class {@link #UNKNOWN}, or {@link Code#NONE}. */
        final Code code;
        /** The source and the head of a branch job with a known class, else null. */
        final SCMSource source;
        final SCMHead head;

        private Result(String buildClass, String sourceBranch, Code code, SCMSource source, SCMHead head) {
            this.buildClass = buildClass;
            this.sourceBranch = sourceBranch;
            this.code = code;
            this.source = source;
            this.head = head;
        }

        private static Result unknown(String sourceBranch, Code code) {
            return new Result(UNKNOWN, sourceBranch, code, null, null);
        }

        static Result readFailed() {
            return unknown("", Code.READ_FAILED);
        }
    }

    /**
     * The configuration that gives a build its script. Jenkins reads it
     * between {@code RunListener.onStarted} and {@code onCreated}. A changed
     * configuration has a new source object or a new definition object, so
     * equal reads at the two times prove what the definition used.
     */
    static final class Configuration {
        private final boolean branchJob;
        private final FlowDefinition definition;
        private final SCMSource source;
        private final SCMHead head;

        private Configuration(Job<?, ?> job) {
            ItemGroup<?> parent = job.getParent();
            branchJob = parent instanceof MultiBranchProject;
            definition = job instanceof WorkflowJob ? ((WorkflowJob) job).getDefinition() : null;
            BranchJobProperty property = branchJob ? job.getProperty(BranchJobProperty.class) : null;
            Branch branch = property == null ? null : property.getBranch();
            head = branch == null ? null : branch.getHead();
            source = branch == null ? null : ((MultiBranchProject<?, ?>) parent).getSCMSource(branch.getSourceId());
        }

        /** Reads the configuration of the job, or answers null for a read that fails. */
        static Configuration of(Run<?, ?> run) {
            try {
                return new Configuration(run.getParent());
            } catch (RuntimeException | LinkageError e) {
                LOGGER.log(Level.WARNING, "VarroaBuildClass: the read of the configuration failed", e);
                return null;
            }
        }

        /**
         * A scan of the branches makes an equal head and a new definition of
         * the same class, and it keeps the source object.
         */
        private boolean isSameAs(Configuration other) {
            return (branchJob ? typeOf(definition).equals(typeOf(other.definition)) : definition == other.definition)
                    && source == other.source && Objects.equals(head, other.head);
        }
    }

    private VarroaBuildClass() {
    }

    /**
     * Reads the class of {@code run}. {@code atStart} is the configuration
     * from before Jenkins loaded the script. A read that fails gives {@link
     * #UNKNOWN}, and so does a configuration that changed since.
     */
    static Result of(Run<?, ?> run, Configuration atStart) {
        try {
            Configuration now = Configuration.of(run);
            if (now == null || atStart == null || !now.isSameAs(atStart)) {
                return Result.readFailed();
            }
            return now.branchJob ? ofBranchJob(now) : ofPlainJob(run, now.definition);
        } catch (ReflectiveOperationException | RuntimeException | LinkageError e) {
            LOGGER.log(Level.WARNING, "VarroaBuildClass: the read of the job failed", e);
            return Result.readFailed();
        }
    }

    private static String typeOf(FlowDefinition definition) {
        return definition == null ? "" : definition.getClass().getName();
    }

    private static Result ofBranchJob(Configuration configuration) throws ReflectiveOperationException {
        SCMSource source = configuration.source;
        SCMHead head = configuration.head;
        if (head == null) {
            return Result.unknown("", Code.JOB_TYPE);
        }
        String name = branchNameOf(head);
        if (name.getBytes(StandardCharsets.UTF_8).length > VarroaTrustedRevision.MAX_NAME_BYTES) {
            // The recorder drops a record with a longer name, and a cut
            // name is the name of another branch.
            return Result.readFailed();
        }
        if (!BRANCH_SCRIPTS.contains(typeOf(configuration.definition))) {
            return Result.unknown(name, Code.JOB_TYPE);
        }
        Proven proven = source == null ? null : PROVEN.get(source.getClass().getName());
        if (proven == null) {
            return Result.unknown(name, Code.SOURCE_NOT_PROVEN);
        }
        String type = head.getClass().getName();
        if (type.equals(proven.branch) || type.equals(proven.tag)) {
            return new Result(NOT_CHANGE_REQUEST, name, Code.NONE, source, head);
        }
        if (type.equals(proven.pullRequest)) {
            return new Result(isOwnPullRequest(source, head, proven) ? CHANGE_REQUEST : FORK, name, Code.NONE,
                    source, head);
        }
        return Result.unknown(name, Code.HEAD_NOT_PROVEN);
    }

    /**
     * Compares the origin, the owner, and the name. The GitHub plugin sets
     * the origin from the owner alone, so a fork below the same owner
     * differs only in the name. A pull request whose origin repository is
     * gone has no owner.
     */
    private static boolean isOwnPullRequest(SCMSource source, SCMHead head, Proven proven)
            throws ReflectiveOperationException {
        return SCMHeadOrigin.DEFAULT.equals(head.getOrigin())
                && sameName(VarroaPlainJobRule.read(head, proven.originOwner),
                        VarroaPlainJobRule.read(source, "getRepoOwner"))
                && sameName(VarroaPlainJobRule.read(head, proven.originRepository),
                        VarroaPlainJobRule.read(source, "getRepository"));
    }

    private static boolean sameName(Object origin, Object source) {
        return origin instanceof String && source instanceof String && !((String) origin).isEmpty()
                && ((String) origin).equalsIgnoreCase((String) source);
    }

    /**
     * Answers the origin branch of a change request, and the name of each
     * other head. A head for old saved data of the GitHub plugin has no
     * origin branch.
     */
    private static String branchNameOf(SCMHead head) {
        return head instanceof ChangeRequestSCMHead2
                ? Objects.toString(((ChangeRequestSCMHead2) head).getOriginName(), "")
                : head.getName();
    }

    private static Result ofPlainJob(Run<?, ?> run, FlowDefinition definition) throws ReflectiveOperationException {
        String type = typeOf(definition);
        if (CONFIGURED_SCRIPTS.contains(type)) {
            return new Result(NOT_CHANGE_REQUEST, "", Code.NONE, null, null);
        }
        if (!type.equals(CpsScmFlowDefinition.class.getName())) {
            return Result.unknown("", Code.JOB_TYPE);
        }
        SCM scm = ((CpsScmFlowDefinition) definition).getScm();
        Code code = VarroaPlainJobRule.check(scm);
        if (code == Code.NONE && !VarroaPlainJobRule.choseTheBranch(run, scm)) {
            code = Code.SCM_BRANCH;
        }
        return code == Code.NONE
                ? new Result(NOT_CHANGE_REQUEST, "", Code.NONE, null, null)
                : Result.unknown("", code);
    }
}
