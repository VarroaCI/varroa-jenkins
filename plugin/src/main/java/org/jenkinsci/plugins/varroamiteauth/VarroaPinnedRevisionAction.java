package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;
import hudson.model.Action;
import hudson.model.InvisibleAction;
import hudson.model.Job;
import hudson.model.Queue;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.io.IOException;
import java.io.InterruptedIOException;
import java.lang.reflect.Constructor;
import java.util.ArrayList;
import java.util.List;
import java.util.logging.Level;
import java.util.logging.Logger;
import java.util.regex.Pattern;

import jenkins.branch.MultiBranchProject;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMRevision;
import jenkins.scm.api.SCMRevisionAction;
import jenkins.scm.api.SCMSource;

import org.jenkinsci.plugins.workflow.cps.CpsFlowExecution;
import org.jenkinsci.plugins.workflow.cps.CpsFlowFactoryAction2;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionOwner;

/**
 * Pins one build of a branch job or a change-request job to one commit.
 *
 * <p>The pin covers the pipeline definition and {@code checkout scm}. The
 * multibranch definition always reads the present head and offers no
 * revision input. It passes the actions of the build to the core
 * definition, which asks this action for the execution. This action then
 * loads the definition of the pinned commit. {@code checkout scm} reads the
 * first {@link SCMRevisionAction} of the build, so {@link #select} leaves
 * the pinned one alone on the build.
 *
 * <p>The source must reach the commit. A forge file API can answer the
 * files of a commit that no branch holds, such as a commit of a fork. A
 * commit that is not the present head is therefore read through a checkout.
 * The checkout fetches only the refs of the head. An unreachable commit
 * fails the build, and no other commit is built.
 *
 * <p>The trust decision stays with the source: {@link
 * SCMSource#getTrustedRevision} selects the revision of the definition.
 */
public final class VarroaPinnedRevisionAction extends InvisibleAction implements CpsFlowFactoryAction2 {

    private static final Logger LOGGER = Logger.getLogger(VarroaPinnedRevisionAction.class.getName());

    private static final Pattern FULL_COMMIT = Pattern.compile("[0-9a-f]{40}");

    private final String commit;

    VarroaPinnedRevisionAction(String commit) {
        this.commit = commit;
    }

    /** Answers the pinned commit. */
    public String getCommit() {
        return commit;
    }

    /** Reports whether {@code value} is a full lowercase commit SHA. */
    static boolean isCommit(String value) {
        return FULL_COMMIT.matcher(value).matches();
    }

    /** Reports whether {@code job} is a branch job or a change-request job. Any other job takes no pin. */
    static boolean supports(Job<?, ?> job) {
        return job.getParent() instanceof MultiBranchProject;
    }

    /**
     * Answers the queue actions that pin one build of {@code job}, or an
     * empty list when the job holds no seen revision of a supported type.
     *
     * <p>The revision action goes on the queue item, because a build that
     * fails before its definition loads still reports a status. The status
     * then goes to the pinned commit and never to the present head. The read
     * is in memory. {@link #select} corrects the base commit of a change
     * request when the build starts.
     */
    static List<Action> actionsFor(Job<?, ?> job, String commit) {
        SCMSource source = SCMSource.SourceByItem.findSource(job);
        SCMRevision pinned = source == null ? null : derive(seenRevision(job), commit);
        if (pinned == null) {
            return List.of();
        }
        return List.of(new SCMRevisionAction(source, pinned), new VarroaPinnedRevisionAction(commit));
    }

    @SuppressWarnings({"unchecked", "rawtypes"})
    private static SCMRevision seenRevision(Job<?, ?> job) {
        MultiBranchProject project = (MultiBranchProject) job.getParent();
        return project.getProjectFactory().getLastSeenRevision(job);
    }

    /**
     * Answers {@code base} with its commit replaced by {@code commit}, or
     * {@code null} for a revision type that this method cannot build. A
     * change request keeps the target commit of {@code base}. The forge
     * types load reflectively, because no forge plugin is a compile
     * dependency.
     */
    static SCMRevision derive(SCMRevision base, String commit) {
        if (base == null) {
            return null;
        }
        if (commit.equals(VarroaRunRecorder.revisionHash(base))) {
            return base;
        }
        SCMHead head = base.getHead();
        Object target = VarroaRunRecorder.invokeNoArg(base, "getBaseHash");
        try {
            for (Constructor<?> ctor : base.getClass().getConstructors()) {
                Class<?>[] types = ctor.getParameterTypes();
                if (types.length < 2 || !types[0].isInstance(head) || types[1] != String.class) {
                    continue;
                }
                Object built = null;
                if (types.length == 3 && types[2] == String.class && target instanceof String) {
                    built = ctor.newInstance(head, target, commit);
                } else if (types.length == 2 && target == null) {
                    built = ctor.newInstance(head, commit);
                }
                if (built instanceof SCMRevision && commit.equals(VarroaRunRecorder.revisionHash((SCMRevision) built))) {
                    return (SCMRevision) built;
                }
            }
        } catch (ReflectiveOperationException e) {
            LOGGER.log(Level.WARNING, "cannot build a pinned revision of type " + base.getClass().getName(), e);
        }
        return null;
    }

    /**
     * Answers the revision that {@code run} builds. A run with no pin
     * answers {@code tip} and changes nothing. A pinned run answers the
     * pinned revision and keeps it as the only revision action of the run.
     */
    public static SCMRevision select(Run<?, ?> run, SCMSource source, SCMRevision tip, TaskListener listener)
            throws AbortException {
        VarroaPinnedRevisionAction pin = run.getAction(VarroaPinnedRevisionAction.class);
        if (pin == null) {
            return tip;
        }
        SCMRevision pinned = derive(tip, pin.commit);
        if (pinned == null) {
            throw new AbortException(pin.failure("the source reports no head of a supported type"));
        }
        run.removeActions(SCMRevisionAction.class);
        run.addAction(new SCMRevisionAction(source, pinned));
        listener.getLogger().println("Varroa builds commit " + pin.commit + ", which the re-run request names.");
        return pinned;
    }

    /** Answers the message of a pinned build that cannot load its definition. */
    public static String failureOf(Run<?, ?> run, String reason) {
        VarroaPinnedRevisionAction pin = run.getAction(VarroaPinnedRevisionAction.class);
        return pin == null ? reason : pin.failure(reason);
    }

    private String failure(String reason) {
        return "Varroa could not load the pipeline of commit " + commit + ": " + reason
                + ". A force push can remove a commit from its branch or pull request."
                + " This re-run builds no other commit. Start a new run to build the present head.";
    }

    /**
     * Answers {@code actions} with no pin. A definition that already
     * applied the pin passes this list on, so the core definition does not
     * ask for the pin a second time.
     */
    public static List<Action> without(List<? extends Action> actions) {
        List<Action> rest = new ArrayList<>(actions);
        rest.removeIf(a -> a instanceof VarroaPinnedRevisionAction);
        return rest;
    }

    @Override
    public CpsFlowExecution create(FlowDefinition def, FlowExecutionOwner owner, List<? extends Action> actions)
            throws IOException {
        Queue.Executable executable = owner.getExecutable();
        if (!(executable instanceof Run)) {
            throw new AbortException(failure("the build is not a run"));
        }
        Run<?, ?> run = (Run<?, ?>) executable;
        TaskListener listener = owner.getListener();
        SCMSource source = SCMSource.SourceByItem.findSource(run.getParent());
        SCMHead head = SCMHead.HeadByItem.findHead(run.getParent());
        // The multibranch definition adds the head that it fetched after the
        // action of the queue item. With one action, it found no head.
        List<SCMRevisionAction> found = run.getActions(SCMRevisionAction.class);
        if (source == null || head == null || found.size() < 2) {
            throw new AbortException(failure("the source reports no head for this job"));
        }
        SCMRevision tip = found.get(found.size() - 1).getRevision();
        SCMRevision pinned = select(run, source, tip, listener);
        List<Action> rest = without(actions);
        try {
            if (pinned.equals(tip)) {
                return (CpsFlowExecution) def.create(owner, listener, rest);
            }
            SCMRevision trusted = source.getTrustedRevision(pinned, listener);
            String scriptPath = IntentKey.branchScriptPath(run.getParent());
            return new CpsScmFlowDefinition(source.build(head, trusted),
                    scriptPath.isEmpty() ? "Jenkinsfile" : scriptPath).create(owner, listener, rest);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            InterruptedIOException stopped = new InterruptedIOException("the load of the pipeline was interrupted");
            stopped.initCause(e);
            throw stopped;
        } catch (IOException | RuntimeException e) {
            if (pinned.equals(tip)) {
                throw e;
            }
            LOGGER.log(Level.FINE, "the load of a pinned pipeline failed", e);
            AbortException failed = new AbortException(failure(String.valueOf(e.getMessage())));
            failed.initCause(e);
            throw failed;
        } catch (Exception e) {
            throw new IOException(e);
        }
    }
}
