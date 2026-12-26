package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.Item;
import hudson.model.Job;
import hudson.model.Run;

import jenkins.branch.MultiBranchProject;

import org.jenkinsci.plugins.varroamiteauth.VarroaRunRecorder;

/**
 * Who asks for a value: the facts of a run or of an item that the mite puts into an identity.
 * Each fact comes from Jenkins, and none comes from the script of the build.
 */
public final class BuildFacts {

    /** The lookup names of the mite. */
    static final String LOOKUP_RUN = "run";
    static final String LOOKUP_ITEM = "item";
    static final String LOOKUP_PROJECT = "project";

    /** The full name of the item, with the same bytes as the job path of a claim. */
    final String itemPath;
    final String runId;
    final long buildNumber;
    final String lookup;
    final boolean resumed;
    final String job;
    final String refType;
    final String ref;
    final String fork;
    final String repository;
    final String script;
    /** The run ended before the read. Such a read is a read of its job. */
    final boolean finished;
    /** False for a run whose source at its start is not known. Such a run gets no secret. */
    final boolean sourceKnown;

    private BuildFacts(Item item, BuildSource source, String lookup, String runId, long buildNumber,
            boolean resumed, boolean finished) {
        this.itemPath = item.getFullName();
        this.lookup = lookup;
        this.runId = runId;
        this.buildNumber = buildNumber;
        this.resumed = resumed;
        this.finished = finished;
        // A branch item is not a part of the job name: the ref names the branch.
        boolean branch = item.getParent() instanceof MultiBranchProject;
        String jobPath = branch ? ((MultiBranchProject<?, ?>) item.getParent()).getFullName() : itemPath;
        // The first segment is the folder of the tenant.
        this.job = jobPath.substring(jobPath.indexOf('/') + 1);
        this.sourceKnown = source != null;
        this.refType = source == null ? "" : source.refType;
        this.ref = source == null ? "" : source.ref;
        this.fork = source == null ? "" : source.fork;
        this.repository = source == null ? "" : source.repository;
        this.script = source == null ? "" : source.script;
    }

    /**
     * The facts of a live run. {@code resumed} marks the read of a block that continues after a
     * restart, because the mite limits these reads separately.
     *
     * <p>The source of the script is the one of the start of the run, because the job can change
     * while the run lives.
     */
    public static BuildFacts of(Run<?, ?> run, boolean resumed) {
        return new BuildFacts(run.getParent(), BuildSource.ofStart(run), LOOKUP_RUN,
                VarroaRunRecorder.runIdOf(run), run.getNumber(), resumed, false);
    }

    /** The facts of a job, or of a project that holds jobs, when no run is known. */
    public static BuildFacts of(Item item) {
        return new BuildFacts(item, BuildSource.present(item),
                item instanceof Job ? LOOKUP_ITEM : LOOKUP_PROJECT, "", 0, false, false);
    }

    /** The facts of the job of a run that ended, for example of the last run that a poll names. */
    static BuildFacts ofFinished(Run<?, ?> run) {
        return new BuildFacts(run.getParent(), BuildSource.present(run.getParent()), LOOKUP_ITEM,
                VarroaRunRecorder.runIdOf(run), run.getNumber(), false, !VarroaRunRecorder.runIdOf(run).isEmpty());
    }
}
