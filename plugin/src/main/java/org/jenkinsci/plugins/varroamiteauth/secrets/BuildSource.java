package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.Extension;
import hudson.model.InvisibleAction;
import hudson.model.Item;
import hudson.model.Run;
import hudson.model.TaskListener;
import hudson.model.listeners.RunListener;

import java.io.IOException;
import java.util.List;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.branch.MultiBranchProject;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.mixin.ChangeRequestSCMHead;
import jenkins.scm.api.mixin.TagSCMHead;

import org.jenkinsci.plugins.varroamiteauth.VarroaRunRecorder;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionListener;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;

/**
 * Where the script of a build comes from. A person can change the job while a build runs, and the
 * build keeps its script. So the build keeps this action from its start in {@code build.xml}, and
 * each read of the secrets engine uses it in place of the present job.
 */
public final class BuildSource extends InvisibleAction {

    private static final Logger LOGGER = Logger.getLogger(BuildSource.class.getName());

    private static final String SCRIPT_REPOSITORY = "repository";
    private static final String SCRIPT_JOB = "job";

    /** The definition of a branch job. The class is not public, so its name selects it. */
    private static final String BRANCH_DEFINITION = "org.jenkinsci.plugins.workflow.multibranch.SCMBinder";

    final String repository;
    final String script;
    final String refType;
    final String ref;
    final String fork;
    /** The job changed while Jenkins made the program, so nobody knows which definition it has. */
    private volatile boolean changed;

    private BuildSource(Item item) {
        SCMHead head = item.getParent() instanceof MultiBranchProject ? SCMHead.HeadByItem.findHead(item) : null;
        this.refType = refTypeOf(head);
        this.ref = head == null ? "" : head.getName();
        this.fork = head == null ? "" : forkOf(head);
        this.repository = VarroaRunRecorder.repositoryOf(item);
        this.script = scriptOf(item);
    }

    /** The source of the present definition of {@code item}. */
    static BuildSource present(Item item) {
        return new BuildSource(item);
    }

    /** The source of {@code run} at its start, or null when it is not known. */
    static BuildSource ofStart(Run<?, ?> run) {
        BuildSource source = run.getAction(BuildSource.class);
        return source == null || source.changed ? null : source;
    }

    private List<String> facts() {
        return List.of(repository, script, refType, ref, fork);
    }

    static String refTypeOf(SCMHead head) {
        if (head == null) {
            return "";
        }
        if (head instanceof ChangeRequestSCMHead) {
            return "change_request";
        }
        return head instanceof TagSCMHead ? "tag" : "branch";
    }

    /** Whether the head comes from another repository than the source of the project. */
    static String forkOf(SCMHead head) {
        return Boolean.toString(!SCMHeadOrigin.DEFAULT.equals(head.getOrigin()));
    }

    /** An inline script and a pipeline template are a script of the job. */
    private static String scriptOf(Item item) {
        FlowDefinition definition = item instanceof WorkflowJob ? ((WorkflowJob) item).getDefinition() : null;
        boolean repository = definition instanceof CpsScmFlowDefinition
                || (definition != null && BRANCH_DEFINITION.equals(definition.getClass().getName()));
        return repository ? SCRIPT_REPOSITORY : SCRIPT_JOB;
    }

    /**
     * Jenkins calls this before it reads the definition of the job, and before the checkout of a
     * freestyle build. It saves the build after that. A freestyle build has no program, so
     * {@link Programs} never sees it.
     */
    @Extension
    public static final class Starts extends RunListener<Run<?, ?>> {
        @Override
        public void onStarted(Run<?, ?> run, TaskListener listener) {
            // A build with no run id gets no identity, so it needs no source.
            if (!VarroaRunRecorder.runIdOf(run).isEmpty()) {
                run.addAction(present(run.getParent()));
            }
        }
    }

    /** Jenkins calls this when the program is made, and before its first step. */
    @Extension
    public static final class Programs extends FlowExecutionListener {
        @Override
        public void onCreated(FlowExecution execution) {
            try {
                Object executable = execution.getOwner().getExecutable();
                if (executable instanceof Run) {
                    check((Run<?, ?>) executable);
                }
            } catch (IOException e) {
                LOGGER.log(Level.WARNING, "BuildSource: could not check the source of a build", e);
            }
        }
    }

    /** Marks the source as not known when the job changed since the start of {@code run}. */
    static void check(Run<?, ?> run) throws IOException {
        BuildSource source = run.getAction(BuildSource.class);
        if (source != null && !source.facts().equals(present(run.getParent()).facts())) {
            source.changed = true;
            run.save();
        }
    }
}
