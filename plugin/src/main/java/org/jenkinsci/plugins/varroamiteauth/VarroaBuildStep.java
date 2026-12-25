package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;
import hudson.Extension;
import hudson.model.Computer;
import hudson.model.Job;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.Set;
import java.util.concurrent.TimeUnit;

import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.kohsuke.stapler.DataBoundConstructor;
import org.kohsuke.stapler.DataBoundSetter;

import jenkins.util.Timer;

/**
 * {@code varroaBuild} (D1, D8): triggers a job on another tenant, or the
 * caller's own, and optionally waits for it to finish.
 *
 * <p>With {@code wait: true} the {@link Execution} holds no CPS thread and
 * no executor slot beyond the flyweight the step already occupies: it
 * returns {@code false} from {@link StepExecution#start()} and reschedules
 * itself on {@link Timer} between polls.
 */
public class VarroaBuildStep extends Step {

    private final String job;
    private String tenant = "";
    private Map<String, Object> params = Map.of();
    private boolean wait = true;
    private boolean propagate = true;

    @DataBoundConstructor
    public VarroaBuildStep(String job) {
        this.job = job;
    }

    public String getJob() {
        return job;
    }

    public String getTenant() {
        return tenant;
    }

    @DataBoundSetter
    public void setTenant(String tenant) {
        this.tenant = tenant != null ? tenant : "";
    }

    public Map<String, Object> getParams() {
        return params;
    }

    @DataBoundSetter
    public void setParams(Map<String, Object> params) {
        // A null value stays in the map, so start() can name its parameter.
        this.params = params != null ? Collections.unmodifiableMap(new LinkedHashMap<>(params)) : Map.of();
    }

    public boolean isWait() {
        return wait;
    }

    @DataBoundSetter
    public void setWait(boolean wait) {
        this.wait = wait;
    }

    public boolean isPropagate() {
        return propagate;
    }

    @DataBoundSetter
    public void setPropagate(boolean propagate) {
        this.propagate = propagate;
    }

    @Override
    public StepExecution start(StepContext context) throws AbortException {
        return new Execution(this, textParams(params), context);
    }

    /**
     * Answers each parameter as the text that travels to the target job,
     * which reads it with its own parameter definition. The operator accepts
     * text only, and the gateway decodes a JSON number as a float. A value
     * with no plain text form fails the step before it calls the recorder.
     * The message names the parameter and the type, never the value.
     */
    private static Map<String, String> textParams(Map<?, ?> params) throws AbortException {
        Map<String, String> text = new LinkedHashMap<>();
        for (Map.Entry<?, ?> param : params.entrySet()) {
            Object value = param.getValue();
            if (!(value instanceof CharSequence || value instanceof Character
                    || value instanceof Boolean || value instanceof Number)) {
                throw new AbortException("varroaBuild: the parameter " + param.getKey() + " is "
                        + (value == null ? "null" : "of the type " + value.getClass().getSimpleName())
                        + "; a parameter takes text, a boolean, or a number");
            }
            text.put(String.valueOf(param.getKey()), value.toString());
        }
        return text;
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaBuild";
        }

        @Override
        public String getDisplayName() {
            return "Trigger a Varroa cross-tenant build";
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(Run.class, TaskListener.class);
        }
    }

    /**
     * Asynchronous execution (D8): posts the build call in {@link #start()}.
     * A retryable veto means that the recorder started nothing, so the step
     * posts the same call again on {@link VarroaPollPolicy}'s cadence, for at
     * most 24 hours. After an accepted call it polls
     * {@code /v1/cross-tenant/status} on the same cadence until the target
     * reaches a terminal state, warning at 10 minutes and failing at 24 hours
     * while the state stays {@code pending}. A retryable veto on a poll with
     * no run identifier makes the step post the build call again, because the
     * target job can have left the cell that got the trigger.
     */
    static final class Execution extends StepExecution {

        private static final long serialVersionUID = 1L;

        private final String tenantArg;
        private final String jobPath;
        private final Map<String, String> params;
        private final boolean wait;
        private final boolean propagate;

        private String callerJobPath = "";
        private String callerRunId = "";
        private int seq;
        private String targetTenant = "";
        private String intentKey = "";
        private String runId = "";
        private long startedAtMillis;
        private boolean warned;

        // True while the next call is the build call and not a status poll:
        // the recorder refused the last build call with a retryable veto, or
        // a poll found no build that can start. The saved program holds it,
        // and a resumed step then sends the call again.
        private boolean untriggered;
        private String lastRefusal = "";

        // True after the first outcome. stop() and a poll run on different
        // threads, so finish() alone writes it.
        private transient boolean finished;

        private transient Random random;

        Execution(VarroaBuildStep step, Map<String, String> params, StepContext context) {
            super(context);
            this.tenantArg = step.getTenant();
            this.jobPath = step.getJob();
            this.params = params;
            this.wait = step.isWait();
            this.propagate = step.isPropagate();
        }

        @Override
        public boolean start() throws Exception {
            Run<?, ?> run = getContext().get(Run.class);
            startedAtMillis = System.currentTimeMillis();
            callerJobPath = run.getParent().getFullName();
            callerRunId = callerRunId(run);
            seq = VarroaCallSeqAction.nextSeq(run);
            intentKey = "upstream:" + callerRunId + ":s" + seq;
            targetTenant = tenantArg.isEmpty() ? ownTenant(run) : tenantArg;
            return trigger();
        }

        /**
         * Posts the build call and returns {@code true} when the step
         * finished. A repeated call sends the same sequence, so the recorder
         * derives the same intent key, and the claim gate starts at most one
         * build for that key.
         */
        private boolean trigger() throws Exception {
            VarroaCrossTenantReply reply = VarroaCrossTenantReply.parse(
                    VarroaCrossTenantOps.client().crossTenantBuild(
                            callerJobPath, callerRunId, seq, targetTenant, jobPath, params, ""));
            if (reply.isFailure()) {
                // The first call fails the step. A step that already waits
                // tries again: the recorder may be restarting.
                return untriggered ? retryTrigger(reply.describe()) : fail(reply.describe());
            }
            if (reply.isPermanentVeto()) {
                return fail(reply.describeVeto());
            }
            if (!reply.reasonCode().isEmpty()) {
                return retryTrigger(reply.describeVeto());
            }
            // A save between these lines must not hold an accepted call with no run id.
            runId = reply.getString("run_id", "");
            untriggered = false;

            if (!wait) {
                succeed(pendingHandleMap());
                return true;
            }

            String state = reply.getString("state", runId.isEmpty() ? VarroaCrossTenantOps.STATE_PENDING : "queued");
            return handlePolledState(state, reply);
        }

        /** Schedules the next build call. The build log names each new refusal. */
        private boolean retryTrigger(String refusal) throws Exception {
            untriggered = true;
            TaskListener listener = getContext().get(TaskListener.class);
            if (!refusal.equals(lastRefusal) && listener != null) {
                lastRefusal = refusal;
                listener.getLogger().println("varroaBuild: " + jobPath + " did not start yet (" + refusal
                        + "); the step tries again");
            }
            scheduleNext(elapsedMillis());
            return false;
        }

        /** Fails the step and returns {@code true}, the finished answer of {@link #start()}. */
        private boolean fail(String text) {
            failWith(new AbortException("varroaBuild: " + text));
            return true;
        }

        @Override
        public void onResume() {
            if (!wait && !untriggered) {
                // The recorder accepted the build call, and Jenkins stopped
                // before the program took the handle. An accepted first call
                // never suspends the step, so no other state gets here.
                succeed(pendingHandleMap());
                return;
            }
            scheduleNext(0);
        }

        @Override
        public void stop(Throwable cause) throws Exception {
            if (finish()) {
                super.stop(cause);
            }
        }

        /** Claims the one outcome of the step. A reply that arrives after {@link #stop} gets {@code false}. */
        private synchronized boolean finish() {
            boolean first = !finished;
            finished = true;
            return first;
        }

        private synchronized boolean isFinished() {
            return finished;
        }

        private void succeed(Map<String, Object> handle) {
            if (finish()) {
                getContext().onSuccess(handle);
            }
        }

        private void failWith(Throwable cause) {
            if (finish()) {
                getContext().onFailure(cause);
            }
        }

        private void poll() {
            if (isFinished()) {
                return;
            }
            try {
                if (untriggered) {
                    if (elapsedMillis() >= VarroaPollPolicy.PENDING_CEILING_MILLIS) {
                        fail("no build of " + jobPath + " started within 24 hours: " + lastRefusal);
                        return;
                    }
                    // A killed build calls no stop(). The read of its run
                    // then throws, so the step sends no build call.
                    Run<?, ?> run = getContext().get(Run.class);
                    if (run != null && run.isBuilding()) {
                        trigger();
                    }
                    return;
                }
                VarroaCrossTenantReply reply = runId.isEmpty()
                        ? VarroaCrossTenantReply.parse(VarroaCrossTenantOps.client()
                                .crossTenantStatusByIntentKey(callerJobPath, intentKey))
                        : VarroaCrossTenantReply.parse(VarroaCrossTenantOps.client()
                                .crossTenantStatus(callerJobPath, runId));
                // The step polls by run_id only after a reply named one, and a
                // reply names one only once its run_intents row or its
                // TRIGGER_FAILED row exists. A later NOT_FOUND means the row is
                // gone, and no poll brings it back.
                if (reply.isFailure() && VarroaCrossTenantReply.CODE_NOT_FOUND.equals(reply.code)) {
                    failWith(new AbortException("varroaBuild: " + reply.describe()));
                    return;
                }
                if (reply.isFailure()) {
                    // Any other failure re-polls on the same cadence rather than
                    // failing the step: the recorder may be restarting.
                    scheduleNext(elapsedMillis());
                    return;
                }
                // A revoked grant or a fenced caller never clears by waiting, so
                // a permanent veto fails the step. A retryable veto polls again.
                if (reply.isPermanentVeto()) {
                    failWith(new AbortException("varroaBuild: " + reply.describeVeto()));
                    return;
                }
                if (!reply.reasonCode().isEmpty()) {
                    if (runId.isEmpty()) {
                        // Only the step holds the parameters. The recorder
                        // sends no second trigger while the first one can
                        // still start the build.
                        retryTrigger(reply.describeVeto());
                    } else {
                        scheduleNext(elapsedMillis());
                    }
                    return;
                }
                String replyRunId = reply.getString("run_id", "");
                if (!replyRunId.isEmpty()) {
                    runId = replyRunId;
                }
                String state = reply.getString("state", runId.isEmpty() ? VarroaCrossTenantOps.STATE_PENDING : "queued");
                handlePolledState(state, reply);
            } catch (Exception e) {
                try {
                    failWith(e);
                } catch (Exception ignored) {
                    // The context is already closed.
                }
            }
        }

        /** Returns {@code true} when the step finished (matches {@link StepExecution#start()}'s contract). */
        private boolean handlePolledState(String state, VarroaCrossTenantReply reply) throws Exception {
            long elapsed = elapsedMillis();
            if (VarroaCrossTenantOps.STATE_PENDING.equals(state)) {
                TaskListener listener = getContext().get(TaskListener.class);
                if (elapsed >= VarroaPollPolicy.PENDING_CEILING_MILLIS) {
                    failWith(new AbortException("varroaBuild: no run appeared for " + jobPath
                            + " within 24 hours; a lost trigger, or a target cell still waking, are the two causes"));
                    return true;
                }
                if (!warned && elapsed >= VarroaPollPolicy.PENDING_WARN_MILLIS && listener != null) {
                    warned = true;
                    listener.getLogger().println("WARNING: varroaBuild: " + jobPath
                            + " has stayed pending for 10 minutes; a lost trigger, or a target cell still waking, "
                            + "are the two causes");
                }
                scheduleNext(elapsed);
                return false;
            }
            if ("interrupted".equals(state)) {
                failWith(new AbortException(
                        "varroaBuild: " + jobPath + " (run " + runId + ") was interrupted"));
                return true;
            }
            // The record store marked the run DUPLICATE: another run of the
            // same job gives the outcome. The state is terminal, and the run
            // has no outcome of its own. The step therefore fails whatever
            // propagate says, as it does for an interrupted run.
            if (VarroaCrossTenantOps.STATE_DUPLICATE.equals(state)) {
                failWith(new AbortException(
                        "varroaBuild: " + jobPath + " (run " + runId + ") is a duplicate: "
                                + "another run of the same job gives the outcome"));
                return true;
            }
            if ("completed".equals(state)) {
                Map<String, Object> handle = VarroaCrossTenantOps.handleMap(reply, targetTenant, jobPath,
                        callerJobPath, intentKey);
                String result = reply.getString("result", "");
                if (propagate && !"SUCCESS".equals(result)) {
                    failWith(new AbortException(
                            "varroaBuild: " + jobPath + " (run " + runId + ") finished " + result
                                    + reply.describeTriggerFailure()));
                    return true;
                }
                succeed(handle);
                return true;
            }
            // queued or running: keep polling, on the same cadence, no ceiling.
            scheduleNext(elapsed);
            return false;
        }

        /**
         * Schedules the next poll. The Timer pool holds 10 threads for all of
         * Jenkins, so it only starts the poll. The HTTP call runs on
         * {@link Computer#threadPoolForRemoting}, which has no thread limit. A
         * waiting step holds at most one thread of it.
         */
        private void scheduleNext(long cadenceMillis) {
            long delay = VarroaPollPolicy.nextDelayMillis(cadenceMillis, random());
            if (untriggered) {
                long left = VarroaPollPolicy.PENDING_CEILING_MILLIS - elapsedMillis();
                delay = Math.min(delay, Math.max(0L, left));
            }
            Timer.get().schedule(() -> Computer.threadPoolForRemoting.execute(this::poll), delay,
                    TimeUnit.MILLISECONDS);
        }

        private long elapsedMillis() {
            return System.currentTimeMillis() - startedAtMillis;
        }

        private Random random() {
            if (random == null) {
                random = new Random();
            }
            return random;
        }

        private Map<String, Object> pendingHandleMap() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("runId", runId);
            m.put("tenant", targetTenant);
            m.put("job", jobPath);
            m.put("buildNumber", null);
            m.put("state", VarroaCrossTenantOps.STATE_PENDING);
            m.put("result", null);
            m.put("startedAt", null);
            m.put("endedAt", null);
            m.put("url", "");
            m.put("artifacts", List.of());
            m.put("intentKey", intentKey);
            return m;
        }

        private static String callerRunId(Run<?, ?> run) {
            VarroaIntentAction action = run.getAction(VarroaIntentAction.class);
            return action != null ? action.getRunId() : "";
        }

        private static String ownTenant(Run<?, ?> run) {
            Job<?, ?> job = run.getParent();
            if (!(job instanceof hudson.model.Queue.Task)) {
                return "";
            }
            String tenant = VarroaTenantResolver.tenantOf((hudson.model.Queue.Task) job);
            return tenant != null ? tenant : "";
        }
    }
}
