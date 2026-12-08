package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;
import hudson.FilePath;
import hudson.model.Run;
import hudson.slaves.WorkspaceList;

import java.io.IOException;
import java.util.UUID;
import java.util.logging.Level;
import java.util.logging.Logger;

import org.jenkinsci.plugins.workflow.actions.WorkspaceAction;
import org.jenkinsci.plugins.workflow.graph.BlockStartNode;
import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.StepContext;

/** Helpers that the three cache steps share on the controller. */
final class VarroaCacheSteps {

    private static final Logger LOGGER = Logger.getLogger(VarroaCacheSteps.class.getName());

    private VarroaCacheSteps() {
    }

    /** The refusal of the directory check. No other failure of a cache step has this class. */
    static final class Refused extends AbortException {
        private static final long serialVersionUID = 1L;

        Refused(String message) {
            super(message);
        }
    }

    static Refused refused(String prefix) {
        return new Refused(prefix + VarroaCacheNode.NOT_IN_WORKSPACE);
    }

    /**
     * The path of the workspace that the nearest {@code node} or {@code ws}
     * block allocated, or {@code null} when no such block is around the step.
     */
    static String workspacePath(FlowNode node) {
        if (node == null) {
            return null;
        }
        for (BlockStartNode b : node.iterateEnclosingBlocks()) {
            WorkspaceAction a = b.getAction(WorkspaceAction.class);
            if (a != null) {
                return a.getPath();
            }
        }
        return null;
    }

    /**
     * A new private staging directory below the temporary directory of the
     * allocated workspace, on the channel of the current directory. It is
     * beside the workspace, never in it. Returns {@code null} when the
     * workspace has no temporary directory.
     */
    static FilePath staging(FilePath dir, String workspace) {
        FilePath tmp = WorkspaceList.tempDir(new FilePath(dir.getChannel(), workspace));
        return tmp == null ? null : tmp.child("varroa-cache-" + UUID.randomUUID());
    }

    /**
     * Removes a staging directory. A fault goes to the Jenkins log, and it
     * never replaces an exception of the step.
     */
    static void remove(FilePath staging) {
        try {
            staging.deleteRecursive();
        } catch (IOException e) {
            LOGGER.log(Level.FINE, "varroa.cache: the staging directory " + staging.getRemote() + " stays", e);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    /**
     * The current directory of the step. A fault of the context, for example
     * a node that is gone, is an {@link IOException}, so the caller turns it
     * into the outcome of a cache fault. An abort stays an
     * {@link InterruptedException}.
     */
    static FilePath currentDirectory(StepContext context) throws IOException, InterruptedException {
        FilePath dir = context.get(FilePath.class);
        if (dir == null) {
            throw new IOException("the workspace of the node is not available");
        }
        return dir;
    }

    /** The run identifier that the recorder uses for the build, or the empty string. */
    static String runId(Run<?, ?> run) {
        VarroaIntentAction a = run.getAction(VarroaIntentAction.class);
        if (a == null) {
            return "";
        }
        String id = VarroaRunRecorder.resolveRunId(a);
        return id != null ? id : "";
    }
}
