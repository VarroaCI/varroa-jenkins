package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;
import hudson.model.Queue;
import hudson.model.Run;

import java.io.IOException;
import java.util.Map;

import org.jenkinsci.plugins.workflow.cps.CpsScript;
import org.jenkinsci.plugins.workflow.cps.CpsThread;

/**
 * The public door this package opens to {@code varroa.Varroa}, {@code
 * varroa.VarroaRunHandle}, and {@code varroa.VarroaTaskHandle}: the three
 * CPS Groovy resources {@link VarroaGlobalVariable} loads. They run in a different package, so normal
 * Java visibility, not CPS trust, decides what they may call directly.
 *
 * <p>No method is on the sandbox allowlist. The three resources compile
 * in the trusted Pipeline shell, so they need no allowlist entry, and a
 * sandboxed script must not call this class directly.
 *
 * <p>Each method that reads a run resolves it from the current CPS thread, and
 * never from an argument. The sandbox permits every constructor of the three
 * resources, so a script can build a handle or a {@code varroa.Varroa}
 * from values of its own choice.
 */
public final class VarroaCrossTenantBridge {

    private VarroaCrossTenantBridge() {
    }

    /**
     * Backs {@code VarroaRunHandle.refresh()}: re-reads the record by run
     * id when one is known, otherwise by intent key, as the running
     * pipeline's own job. Throws when no pipeline runs on this thread, and
     * when the recorder does not answer.
     */
    public static Map<String, Object> refresh(String tenant, String job, String runId, String intentKey) {
        Run<?, ?> run = currentRun();
        if (run == null) {
            throw new IllegalStateException("varroa.refresh: no running pipeline on this thread");
        }
        return VarroaCrossTenantOps.refresh(run.getParent().getFullName(), tenant, job, runId, intentKey);
    }

    /**
     * Backs {@code varroa.lock.token}: the innermost active lock's name
     * and fence token, or {@code null} with no lock held, and with no
     * current run (D11).
     */
    public static Map<String, Object> currentLockToken() {
        Run<?, ?> run = currentRun();
        return run != null ? VarroaActiveLocksAction.currentTokenMap(run) : null;
    }

    /**
     * Backs {@code varroa.agentTask}: refuses each argument that the step does
     * not take, before Jenkins can discard it.
     */
    public static void checkTaskArguments(Map<String, Object> arguments) throws AbortException {
        VarroaTaskArguments.checkNames(arguments);
    }

    /**
     * Backs {@code VarroaTaskHandle.refresh()}: reads the status of the task
     * run again as the running pipeline. The recorder answers only for a task
     * run that this build started.
     */
    public static Map<String, Object> refreshTask(String stepId, int attempt) {
        Run<?, ?> run = currentRun();
        if (run == null) {
            throw new IllegalStateException("VarroaTaskHandle.refresh: no running pipeline on this thread");
        }
        return VarroaTaskOps.refresh(run, stepId, attempt);
    }

    /**
     * Backs {@code VarroaTaskHandle.join()}: refuses a handle whose {@code script}
     * is not one of the running pipeline. Jenkins runs a step as the build of its
     * script, so such a join would name the other build as the caller, and it
     * would resume a thread of that build and never the one that waits.
     */
    public static void checkTaskJoin(Object script) throws AbortException {
        Run<?, ?> run = currentRun();
        Run<?, ?> owner = script instanceof CpsScript ? ((CpsScript) script).$buildNoException() : null;
        if (run == null || owner == null || !run.getExternalizableId().equals(owner.getExternalizableId())) {
            throw VarroaTaskArguments.refused("this build did not get this handle from `varroa.agentTask`."
                    + " Call `join()` in the build that started the task run");
        }
    }

    /** The run of the current CPS thread's flow execution, or {@code null} off a CPS thread. */
    static Run<?, ?> currentRun() {
        CpsThread thread = CpsThread.current();
        if (thread == null) {
            return null;
        }
        try {
            Queue.Executable exec = thread.getExecution().getOwner().getExecutable();
            return exec instanceof Run ? (Run<?, ?>) exec : null;
        } catch (IOException e) {
            return null;
        }
    }
}
