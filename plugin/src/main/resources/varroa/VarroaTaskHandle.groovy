package varroa

/**
 * CPS class returned by {@code varroa.agentTask} and by {@code join()}. It
 * holds only plain values, so a CPS program save can serialize it.
 * {@code result} is the data of the agent, and nothing runs it. The handle gives no right: the recorder answers
 * only for a task run that the running build started.
 */
class VarroaTaskHandle implements Serializable {
    private static final long serialVersionUID = 1L

    final String runId
    final String task
    final String tenant
    final String state
    final Integer exitCode
    final String skipReason
    final String errorCode
    final Object result
    final String resultOmitted
    final String pullRequestUrl
    final String url
    final String startedAt
    final String endedAt

    private final String stepId
    private final int attempt
    private final script

    VarroaTaskHandle(Map fields, script) {
        this.runId = fields.runId ?: ''
        this.task = fields.task ?: ''
        this.tenant = fields.tenant ?: ''
        this.state = fields.state ?: ''
        this.exitCode = fields.exitCode
        this.skipReason = fields.skipReason
        this.errorCode = fields.errorCode
        this.result = fields.result
        this.resultOmitted = fields.resultOmitted
        this.pullRequestUrl = fields.pullRequestUrl
        this.url = fields.url ?: ''
        this.startedAt = fields.startedAt
        this.endedAt = fields.endedAt
        this.stepId = fields.stepId ?: ''
        this.attempt = fields.attempt ?: 1
        this.script = script
    }

    /** Reads the status again and returns a new handle. The bridge names the running build as the caller. */
    def refresh() {
        def raw = org.jenkinsci.plugins.varroamiteauth.VarroaCrossTenantBridge.refreshTask(stepId, attempt)
        return new VarroaTaskHandle(raw, script)
    }

    /**
     * Waits for the end of the task run and returns a new handle. The call
     * fails on a task run that did not complete. The step suspends the script,
     * so no thread waits. Each Java object has a final method {@code wait()},
     * so this one has another name. The saved script decides the build that
     * runs the step, so the bridge refuses a handle of another build.
     */
    def join() {
        org.jenkinsci.plugins.varroamiteauth.VarroaCrossTenantBridge.checkTaskJoin(script)
        return new VarroaTaskHandle(script.varroaAgentTask(join: [stepId: stepId, attempt: attempt]), script)
    }
}
