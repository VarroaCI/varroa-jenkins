package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Run;

import java.io.Serializable;
import java.math.BigDecimal;
import java.math.BigInteger;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;

import org.jenkinsci.plugins.workflow.graph.FlowNode;

/**
 * The three calls of the agent task step, the meaning of each answer, and the fields of the handle.
 * The step, its handle, and {@link VarroaTaskWaitWork} share this class.
 */
final class VarroaTaskOps {

    static final String STATE_COMPLETED = "completed";
    static final String STATE_CANCELLED = "cancelled";
    static final String STATE_SKIPPED = "skipped";

    /** The reason that says that the ledger ended the run of the build. */
    static final String REASON_RUN_ENDED = "RUN_ENDED";
    static final String REASON_NOT_READY = "NOT_READY";
    /** The reason that says that a stop cancels no task run, because the step does not wait for it. */
    private static final String REASON_NOT_WAITED = "NOT_WAITED";
    private static final String REASON_INTERNAL = "INTERNAL";
    /** The first part of the reason for a status with which the mite itself refuses a request. */
    private static final String REASON_STATUS = "HTTP ";
    private static final String REASON_FEATURE_OFF = "FEATURE_OFF";
    private static final String REASON_NOT_AVAILABLE = "TASK_NOT_AVAILABLE";
    private static final String REASON_INVALID = "INVALID_REQUEST";
    private static final String REASON_CLASS_UNKNOWN = "BUILD_CLASS_UNKNOWN";

    static final String FEATURE_OFF_TEXT = "agent tasks are off for this cell. "
            + "An administrator turns them on with the chart value agentTasks.enabled.";

    /** The states of a task run that has ended. */
    private static final Set<String> ENDED =
            Set.of(STATE_COMPLETED, "failed", STATE_CANCELLED, STATE_SKIPPED, "expired");

    /** The permanent reasons that end a cancel: the step has no wait and no right that a repeat can use. */
    private static final Set<String> ENDS_CANCEL =
            Set.of(REASON_NOT_WAITED, REASON_RUN_ENDED, "NOT_OWNER", "NOT_FOUND", "NOT_CORE");

    /** The causes of a skipped start that can end with no change of the task. */
    private static final Set<String> BUSY = Set.of("concurrency", "sandbox_unavailable");

    /** The next act of the author, by the reason of the recorder. */
    private static final Map<String, String> REMEDIES = Map.ofEntries(
            Map.entry(REASON_NOT_AVAILABLE, "Check the name of the task, its state, and the jobs that its trigger"
                    + " of the type pipeline lists."),
            Map.entry("FOLLOW_UP_NOT_ALLOWED", "Add the cause pipeline to the follow-ups of the task, or start the"
                    + " build from another branch."),
            Map.entry("FORK", "Start the task from a build of a branch of the repository."),
            Map.entry("NOT_CORE", "Move the tenant to a cell of the core cluster."),
            Map.entry("CAPPED", "One build starts at most 200 task runs. Use a new build."),
            Map.entry("FENCED", "The tenant moved to another cell. Start a new build."),
            Map.entry(REASON_INVALID, "Correct the arguments of the step."),
            Map.entry("EXPIRED", "The start got no answer in time. Start the step again."),
            Map.entry("start_lost", "The start got no answer in time. Start the step again."));

    /** The next act of the author for the refusal of a join. Each other reason has the text of a start. */
    private static final Map<String, String> JOIN_REMEDIES = Map.of(
            "CAPPED", "One task run takes at most 16 joins. Join a handle one time and keep the handle that"
                    + " `join()` returns.",
            REASON_INVALID, earlierRecorder("join()"));

    /** The next act of the author for the refusal of a start with {@code wait: false}. */
    private static final Map<String, String> NO_WAIT_REMEDIES = Map.of(
            REASON_INVALID, "Correct the arguments of the step. " + earlierRecorder("wait: false"));

    /**
     * The one text for a task of {@code <tenant>/<task>} that this build cannot start. The recorder and the agent
     * runner can refuse it. The text is the same for a task with no export and for a task that does not exist, so
     * it tells nothing about the other tenant.
     */
    private static final String QUALIFIED_NOT_AVAILABLE = "TASK_NOT_AVAILABLE: the task is not available to this build."
            + " Check the name of the task. The owner of the task must add the tenant of this build to the export of the"
            + " task in spec.pipelines.exports. The task must be enabled and must have a trigger of the type pipeline.";

    /** The text with which a recorder of an earlier version refuses each qualified name. */
    private static final String EARLIER_REFUSAL = "task must name a task of the own tenant, with no /";

    /** What an execution asks the recorder for. */
    enum Purpose {
        START(Map.of()),
        START_NO_WAIT(NO_WAIT_REMEDIES),
        /** A start of {@code <tenant>/<task>}, with or without a wait. */
        START_QUALIFIED(Map.of()),
        JOIN(JOIN_REMEDIES);

        private final Map<String, String> remedies;

        Purpose(Map<String, String> remedies) {
            this.remedies = remedies;
        }

        private String remedy(String reason) {
            return remedies.getOrDefault(reason, REMEDIES.getOrDefault(reason, ""));
        }
    }

    private VarroaTaskOps() {
    }

    /** The key of one task run for a cell, with the job path that the caller check reads. */
    static final class TaskKey implements Serializable {
        private static final long serialVersionUID = 1L;

        final String jobPath;
        final String runId;
        final String stepId;
        final int attempt;

        TaskKey(String jobPath, String runId, String stepId, int attempt) {
            this.jobPath = jobPath;
            this.runId = runId;
            this.stepId = stepId;
            this.attempt = attempt;
        }

        /** The key of the next attempt of the same step. */
        TaskKey next() {
            return new TaskKey(jobPath, runId, stepId, attempt + 1);
        }
    }

    /** The class of an answer. */
    enum Kind {
        /** The recorder read or wrote the row of the key. */
        ANSWER,
        /** The recorder or the path to it asks for a repeat. */
        RETRY,
        /** No repeat changes the answer. */
        PERMANENT,
        /** The gateway or the recorder has the feature off, or the mite serves no task route. */
        FEATURE_OFF,
        /** No answer arrived. The recorder can still have the request. */
        NO_ANSWER
    }

    /** One answer of a task route. */
    static final class TaskReply {
        final Kind kind;
        /** The reason of a refusal or the code of a fault. Empty for an answer with a row. */
        final String reason;
        private final String text;
        /** The answer of the recorder, empty for each other kind. */
        final Map<String, Object> task;

        private TaskReply(Kind kind, String reason, String text, Map<String, Object> task) {
            this.kind = kind;
            this.reason = reason;
            this.text = text;
            this.task = task;
        }

        @SuppressWarnings("unchecked")
        static TaskReply of(MiteLoopbackClient.Response resp) {
            if (resp.statusCode == 404) {
                return new TaskReply(Kind.FEATURE_OFF, REASON_FEATURE_OFF, "", Map.of());
            }
            if (resp.statusCode == 400 || resp.statusCode == 413) {
                // The mite gives each of its faults the code UNAVAILABLE, so only the status tells them apart.
                return new TaskReply(Kind.PERMANENT, REASON_STATUS + resp.statusCode,
                        resp.statusCode == 413 ? "the request is too large for the mite"
                                : "the mite cannot read the request", Map.of());
            }
            VarroaCrossTenantReply reply = VarroaCrossTenantReply.parse(resp);
            if (resp.isTransportFailure()) {
                return new TaskReply(Kind.NO_ANSWER, "no answer", reply.message, Map.of());
            }
            if (reply.isFailure()) {
                Kind kind = VarroaCrossTenantReply.CODE_UNAVAILABLE.equals(reply.code) ? Kind.RETRY : Kind.PERMANENT;
                return new TaskReply(kind, reply.code, reply.message, Map.of());
            }
            String reason = reply.reasonCode();
            if (!reason.isEmpty()) {
                Kind kind = REASON_FEATURE_OFF.equals(reason) ? Kind.FEATURE_OFF
                        : reply.isPermanentVeto() ? Kind.PERMANENT : Kind.RETRY;
                return new TaskReply(kind, reason, reply.getString("message", ""), Map.of());
            }
            Object task = reply.fields.get("task");
            if (task instanceof Map && ((Map<?, ?>) task).get("admission") != null) {
                return new TaskReply(Kind.ANSWER, "", "", (Map<String, Object>) task);
            }
            return new TaskReply(Kind.RETRY, VarroaCrossTenantReply.CODE_UNAVAILABLE,
                    "the answer holds no admission", Map.of());
        }

        /** {@code true} for a refusal of the recorder. A fault, {@code INTERNAL} or a status, says nothing about the row. */
        boolean isRefusal() {
            return kind == Kind.FEATURE_OFF || (kind == Kind.PERMANENT
                    && !REASON_INTERNAL.equals(reason) && !reason.startsWith(REASON_STATUS));
        }

        String get(String name) {
            Object value = task.get(name);
            return value == null ? "" : String.valueOf(value);
        }

        /** The reason and its text, for a log line. It holds no input and no result. */
        String describe() {
            return text == null || text.isEmpty() ? reason : reason + ": " + text;
        }
    }

    static TaskReply start(TaskKey key, RunStatePusher.Checkpoint checkpoint, String task,
            Map<String, String> inputs, boolean wait, String stageId) {
        return TaskReply.of(VarroaCrossTenantOps.client().taskStart(key.jobPath, key.runId, key.stepId, key.attempt,
                checkpoint.epoch, checkpoint.generation, task, inputs, wait, stageId));
    }

    static TaskReply status(TaskKey key) {
        return TaskReply.of(VarroaCrossTenantOps.client().taskStatus(
                key.jobPath, key.runId, key.stepId, key.attempt));
    }

    /** Asks for the state as the join {@code joinId}. The first such request makes the build a waiter. */
    static TaskReply join(TaskKey key, String joinId, RunStatePusher.Checkpoint checkpoint) {
        return TaskReply.of(VarroaCrossTenantOps.client().taskJoin(key.jobPath, key.runId, key.stepId, key.attempt,
                joinId, checkpoint.epoch, checkpoint.generation));
    }

    /**
     * Cancels the wait of one execution. {@code joinId} is null for the start. The cancel of a join must have
     * its id: with no id it is the stop of the start, and the task run then continues with no waiter.
     */
    static TaskReply cancel(TaskKey key, String joinId) {
        return TaskReply.of(VarroaCrossTenantOps.client().taskCancel(
                key.jobPath, key.runId, key.stepId, key.attempt, joinId));
    }

    /**
     * {@code true} for an answer after which no cancel of the key is owed. Each answer with a row is
     * one: the recorder stored the request, or the row had ended or failed, or the recorder wrote a
     * marker for a start that did not arrive.
     */
    static boolean endsCancel(TaskReply reply) {
        return reply.kind == Kind.ANSWER || reply.kind == Kind.FEATURE_OFF
                || (reply.kind == Kind.PERMANENT && ENDS_CANCEL.contains(reply.reason));
    }

    static boolean hasEnded(String state) {
        return ENDED.contains(state);
    }

    /** Whether the start was skipped for a cause that can end with no change of the task. */
    static boolean isBusy(TaskReply reply) {
        return STATE_SKIPPED.equals(reply.get("state")) && BUSY.contains(reply.get("skip_reason"));
    }

    /** The id of the stage that runs {@code node}, which is a {@code run_stages} id, or the empty string. */
    static String stageId(FlowNode node) {
        return node == null ? "" : VarroaRunRecorder.walkToRecordedParent(node);
    }

    /** The text of a refusal: the reason, the text of the recorder, and the next act of the author. */
    static String refusalText(Run<?, ?> run, TaskReply reply) {
        return refusalText(run, reply, Purpose.START);
    }

    static String refusalText(Run<?, ?> run, TaskReply reply, Purpose purpose) {
        if (reply.kind == Kind.FEATURE_OFF) {
            return FEATURE_OFF_TEXT;
        }
        if (purpose == Purpose.START_QUALIFIED && REASON_NOT_AVAILABLE.equals(reply.reason)) {
            return QUALIFIED_NOT_AVAILABLE;
        }
        String next = REASON_CLASS_UNKNOWN.equals(reply.reason) ? unknownClassText(run)
                : purpose.remedy(reply.reason);
        if (purpose == Purpose.START_QUALIFIED && REASON_INVALID.equals(reply.reason)
                && EARLIER_REFUSAL.equals(reply.text)) {
            next += " " + earlierRecorder("<tenant>/<task>");
        }
        return next.isEmpty() ? reply.describe() : sentence(reply.describe()) + " " + next;
    }

    /**
     * The text of a stop whose cancel the recorder refused. {@code NOT_WAITED} says nothing about the end of the
     * task run: another stop can have its cancel already, and a pending start can still fail.
     */
    static String stopText(Run<?, ?> run, TaskReply reply) {
        return REASON_NOT_WAITED.equals(reply.reason)
                ? "this stop does not cancel the task run, because the step does not wait for it."
                : refusalText(run, reply);
    }

    /** The text of an admission that failed. */
    static String admissionText(TaskReply reply, Purpose purpose) {
        String admission = reply.get("admission");
        String reason = reply.get("admission_reason");
        if (purpose == Purpose.START_QUALIFIED && REASON_NOT_AVAILABLE.equals(reason)) {
            return QUALIFIED_NOT_AVAILABLE;
        }
        String next = purpose.remedy(reason);
        if (next.isEmpty()) {
            next = purpose.remedy(admission);
        }
        String text = "the start is " + admission + (reason.isEmpty() ? "" : " (" + reason + ")") + ".";
        return next.isEmpty() ? text : text + " " + next;
    }

    /**
     * The sentence about the configuration of the job. A replay, a restart, or a changed script has its
     * cause in the ledger, and no SCM setting changes it, so such a run gets no sentence.
     */
    private static String unknownClassText(Run<?, ?> run) {
        if (!VarroaRunRecorder.replaySourceOf(run).isEmpty() || !VarroaRunRecorder.restartSourceOf(run).isEmpty()
                || VarroaClaimQueue.scriptReplacedInJenkinsPage(run.getCauses())) {
            return "";
        }
        VarroaProvenanceAction action = run.getAction(VarroaProvenanceAction.class);
        if (action == null || action.getCode() == VarroaProvenanceAction.Code.NONE) {
            return "";
        }
        return VarroaProvenanceAction.text(action.getCode());
    }

    private static String earlierRecorder(String feature) {
        return "A recorder of an earlier version refuses `" + feature
                + "`. An administrator then upgrades the recorder to the version of this cell.";
    }

    private static String sentence(String text) {
        return text.endsWith(".") ? text : text + ".";
    }

    /** The text of a task run that ended and that fails the step. */
    static String endText(String task, TaskReply reply) {
        String state = reply.get("state");
        StringBuilder text = new StringBuilder("the task run ").append(reply.get("task_run")).append(" of the task ")
                .append(task).append(" is ").append(state);
        List<String> causes = new ArrayList<>();
        if (!reply.get("skip_reason").isEmpty()) {
            causes.add("skip reason " + reply.get("skip_reason"));
        }
        if (!reply.get("error_code").isEmpty()) {
            causes.add("error " + reply.get("error_code"));
        }
        if (!reply.get("exit_code").isEmpty()) {
            causes.add("exit code " + reply.get("exit_code"));
        }
        if (!causes.isEmpty()) {
            text.append(" (").append(String.join(", ", causes)).append(')');
        }
        text.append(". ").append(STATE_SKIPPED.equals(state)
                ? "Change the limit of the task, or start the step later."
                : "expired".equals(state) ? "Approve the task run in time, or start the step again."
                : "Read its transcript.");
        String url = reply.get("url");
        return url.isEmpty() ? text.toString() : text + " " + url;
    }

    /** The fields of {@code varroa.VarroaTaskHandle}. Each value is one that a CPS save can serialize. */
    static Map<String, Object> handleMap(TaskKey key, TaskReply reply) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("runId", reply.get("task_run"));
        m.put("task", reply.get("task"));
        m.put("tenant", reply.get("tenant"));
        m.put("state", reply.get("state"));
        Object exitCode = reply.task.get("exit_code");
        m.put("exitCode", exitCode instanceof Number ? ((Number) exitCode).intValue() : null);
        m.put("skipReason", orNull(reply.get("skip_reason")));
        m.put("errorCode", orNull(reply.get("error_code")));
        m.put("result", resultValue(reply.task.get("result")));
        m.put("resultOmitted", orNull(reply.get("result_omitted")));
        m.put("pullRequestUrl", orNull(reply.get("pull_request_url")));
        m.put("url", reply.get("url"));
        m.put("startedAt", orNull(reply.get("started_at")));
        m.put("endedAt", orNull(reply.get("ended_at")));
        m.put("stepId", key.stepId);
        m.put("attempt", key.attempt);
        return m;
    }

    private static String orNull(String text) {
        return text.isEmpty() ? null : text;
    }

    /**
     * Copies a decoded JSON value into plain types: {@link LinkedHashMap} and {@link ArrayList} at each
     * depth, and text, {@link Long}, {@link BigDecimal}, {@link Boolean}, or null. The types of the JSON
     * parser do not serialize, and the handle is in the saved program.
     */
    static Object resultValue(Object value) {
        if (value instanceof Map) {
            Map<String, Object> copy = new LinkedHashMap<>();
            ((Map<?, ?>) value).forEach((name, item) -> copy.put(String.valueOf(name), resultValue(item)));
            return copy;
        }
        if (value instanceof List) {
            List<Object> copy = new ArrayList<>();
            ((List<?>) value).forEach(item -> copy.add(resultValue(item)));
            return copy;
        }
        if (value instanceof Integer || value instanceof Long) {
            return ((Number) value).longValue();
        }
        if (value instanceof BigInteger) {
            return new BigDecimal((BigInteger) value);
        }
        if (value instanceof Number && !(value instanceof BigDecimal)) {
            return new BigDecimal(value.toString());
        }
        return value instanceof CharSequence ? value.toString() : value;
    }

    /**
     * Backs {@code VarroaTaskHandle.refresh()}: reads the status of the key as {@code run}. The key names
     * no other run, so a handle that a script made reads nothing of another build.
     */
    static Map<String, Object> refresh(Run<?, ?> run, String stepId, int attempt) {
        TaskKey key = new TaskKey(run.getParent().getFullName(), VarroaRunRecorder.runIdOf(run), stepId, attempt);
        TaskReply reply = status(key);
        if (reply.kind != Kind.ANSWER) {
            throw new IllegalStateException("VarroaTaskHandle.refresh: " + refusalText(run, reply));
        }
        return handleMap(key, reply);
    }
}
