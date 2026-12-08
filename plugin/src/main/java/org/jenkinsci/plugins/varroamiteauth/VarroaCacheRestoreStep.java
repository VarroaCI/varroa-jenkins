package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.FilePath;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.io.IOException;
import java.io.InputStream;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.function.Supplier;

import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * {@code varroaCacheRestore}, the first half of {@code varroa.cache}: reads
 * the candidate jobs in order and restores the first tarball that passes
 * each check into the current directory. It returns the state map that
 * {@code Varroa.groovy} gives the body and the save step.
 *
 * <p>A cache fault never fails the step. Only an argument error, a refusal
 * of the directory check, and an abort leave it with an exception.
 */
public class VarroaCacheRestoreStep extends Step {

    private final Map<String, Object> raw;

    @DataBoundConstructor
    public VarroaCacheRestoreStep() {
        this(Map.of());
    }

    VarroaCacheRestoreStep(Map<String, Object> raw) {
        this.raw = new LinkedHashMap<>(raw != null ? raw : Map.of());
    }

    Map<String, Object> arguments() {
        return new LinkedHashMap<>(raw);
    }

    @Override
    public StepExecution start(StepContext context) throws Exception {
        return new Execution(context, VarroaCacheSupport.readRestore(raw));
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaCacheRestore";
        }

        @Override
        public String getDisplayName() {
            return "Restore a Varroa build cache";
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(Run.class, FilePath.class, FlowNode.class, TaskListener.class);
        }

        @Override
        public Step newInstance(Map<String, Object> arguments) {
            return new VarroaCacheRestoreStep(arguments);
        }

        @Override
        public Map<String, Object> defineArguments(Step step) {
            return ((VarroaCacheRestoreStep) step).arguments();
        }
    }

    /** One recorder reply and its class. */
    static final class Answer {
        final VarroaCrossTenantReply reply;
        final VarroaCacheSupport.ReplyClass cls;

        Answer(VarroaCrossTenantReply reply, VarroaCacheSupport.ReplyClass cls) {
            this.reply = reply;
            this.cls = cls;
        }
    }

    /** Ends the lookup with the status {@code off}. */
    private static final class Off extends Exception {
        private static final long serialVersionUID = 1L;

        Off(String reason) {
            super(reason, null, false, false);
        }
    }

    static final class Execution extends SynchronousNonBlockingStepExecution<Map<String, Object>> {

        private static final long serialVersionUID = 1L;

        private final VarroaCacheSupport.CacheArgs args;

        Execution(StepContext context, VarroaCacheSupport.CacheArgs args) {
            super(context);
            this.args = args;
        }

        @Override
        protected Map<String, Object> run() throws Exception {
            long started = System.nanoTime();
            Run<?, ?> run = getContext().get(Run.class);
            TaskListener listener = getContext().get(TaskListener.class);
            String ws = VarroaCacheSteps.workspacePath(getContext().get(FlowNode.class));
            if (ws == null) {
                throw VarroaCacheSteps.refused(VarroaCacheSupport.CACHE_PREFIX);
            }
            FilePath dir;
            try {
                dir = VarroaCacheSteps.currentDirectory(getContext());
                dir.act(new VarroaCacheNode.CheckDir(ws));
            } catch (IOException e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw VarroaCacheSteps.refused(VarroaCacheSupport.CACHE_PREFIX);
                }
                return off(listener, VarroaCacheSupport.faultText(e));
            }
            FilePath staging = null;
            try {
                String runId = VarroaCacheSteps.runId(run);
                if (runId.isEmpty()) {
                    return off(listener, "no run identifier");
                }
                String tenant = VarroaCacheJobs.tenantOf(run);
                List<VarroaCacheJobs.Candidate> cands = VarroaCacheJobs.candidates(run, args.fallbackBranches);
                if (cands.isEmpty()) {
                    return off(listener, "no tenant");
                }
                staging = VarroaCacheSteps.staging(dir, ws);
                if (staging == null) {
                    return off(listener, "no temporary directory");
                }
                staging.mkdirs();
                String caller = run.getParent().getFullName();
                MiteLoopbackClient client = VarroaCrossTenantOps.client();
                for (VarroaCacheJobs.Candidate c : cands) {
                    Map<String, Object> state = tryCandidate(c, caller, tenant, client, dir, ws, staging, listener,
                            started);
                    if (state != null) {
                        return state;
                    }
                }
                log(listener, "miss");
                return state(false, null, saveMap(VarroaCacheSupport.OUTCOME_MISS, ""));
            } catch (Off e) {
                return off(listener, e.getMessage());
            } catch (InterruptedException e) {
                throw e;
            } catch (VarroaCacheSteps.Refused e) {
                throw e;
            } catch (Exception e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw VarroaCacheSteps.refused(VarroaCacheSupport.CACHE_PREFIX);
                }
                return off(listener, VarroaCacheSupport.faultText(e));
            } finally {
                if (staging != null) {
                    VarroaCacheSteps.remove(staging);
                }
            }
        }

        /**
         * Reads one candidate. Returns the state map of a hit or of a
         * partial restore, or {@code null} to go on with the next candidate.
         */
        private Map<String, Object> tryCandidate(VarroaCacheJobs.Candidate c, String caller, String tenant,
                MiteLoopbackClient client, FilePath dir, String ws, FilePath staging, TaskListener listener,
                long started) throws Exception {
            Answer a = call(() -> client.crossTenantLastSuccessful(caller, tenant, c.job));
            if (a.cls == VarroaCacheSupport.ReplyClass.UNAVAILABLE) {
                throw unavailable(a);
            }
            if (a.cls == VarroaCacheSupport.ReplyClass.GONE) {
                return null;
            }
            if (a.cls == VarroaCacheSupport.ReplyClass.DENIED) {
                skip(listener, c, "not permitted: " + a.reply.reasonCode());
                return null;
            }
            String last = a.reply.getString("run_id", "");
            if (last.isEmpty()) {
                return null;
            }

            String pointerPath = VarroaCacheSupport.pointerArtifact(args.name);
            a = call(() -> client.crossTenantArtifactUrl(caller, last, pointerPath));
            if (a.cls == VarroaCacheSupport.ReplyClass.UNAVAILABLE) {
                throw unavailable(a);
            }
            if (a.cls == VarroaCacheSupport.ReplyClass.GONE) {
                return null;
            }
            if (a.cls == VarroaCacheSupport.ReplyClass.DENIED) {
                skip(listener, c, "not permitted: " + a.reply.reasonCode());
                return null;
            }
            String pointerUrl = a.reply.getString("url", "");
            if (pointerUrl.isEmpty()) {
                skip(listener, c, "pointer not valid");
                return null;
            }

            VarroaCacheSupport.Pointer ptr;
            FilePath ptrFile = staging.child("pointer.ref");
            try {
                ptrFile.act(new VarroaCacheNode.Download(pointerUrl, VarroaCacheSupport.MAX_POINTER_BYTES));
                byte[] bytes;
                try (InputStream in = ptrFile.read()) {
                    bytes = in.readNBytes(VarroaCacheSupport.MAX_POINTER_BYTES + 1);
                }
                ptr = VarroaCacheSupport.parsePointer(bytes);
            } catch (IOException e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw e;
                }
                skip(listener, c, "pointer not valid");
                return null;
            }
            if (!VarroaCacheSupport.sameCache(ptr, args)) {
                return null;
            }
            if (!VarroaCacheSupport.isTarballArtifact(args, ptr.artifact)) {
                skip(listener, c, "pointer not valid");
                return null;
            }

            a = call(() -> client.crossTenantStatus(caller, ptr.run));
            if (a.cls == VarroaCacheSupport.ReplyClass.UNAVAILABLE) {
                throw unavailable(a);
            }
            if (a.cls != VarroaCacheSupport.ReplyClass.OK
                    || !c.qualified.equals(a.reply.getString("job_path", ""))) {
                skip(listener, c, "producer is another job");
                return null;
            }
            long n = a.reply.getLong("build_number", 0L);
            String build = n > 0 ? String.valueOf(n) : "?";

            a = call(() -> client.crossTenantArtifactUrl(caller, ptr.run, ptr.artifact));
            if (a.cls == VarroaCacheSupport.ReplyClass.UNAVAILABLE) {
                throw unavailable(a);
            }
            if (a.cls != VarroaCacheSupport.ReplyClass.OK) {
                skip(listener, c, "tarball is gone");
                return null;
            }
            String tarballUrl = a.reply.getString("url", "");
            if (tarballUrl.isEmpty()) {
                skip(listener, c, "tarball is gone");
                return null;
            }

            FilePath tar = staging.child("cache.tar");
            long len;
            try {
                len = tar.act(new VarroaCacheNode.Download(tarballUrl, ptr.size));
            } catch (IOException e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw e;
                }
                skip(listener, c, "copy failed");
                return null;
            }
            if (len != ptr.size) {
                skip(listener, c, "size differs");
                return null;
            }

            try {
                dir.act(new VarroaCacheNode.Unpack(ws, tar.getRemote(), args.gzip(), ptr.entries));
            } catch (InterruptedException e) {
                throw e;
            } catch (Exception e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw VarroaCacheSteps.refused(VarroaCacheSupport.CACHE_PREFIX);
                }
                log(listener, "restore failed, the paths can hold a partial restore; nothing will be saved");
                return state(false, null, null);
            }
            log(listener, "hit from " + c.source + " job " + c.job + " build #" + build + " ("
                    + VarroaCacheSupport.mib(ptr.size) + " MiB, "
                    + VarroaCacheSupport.seconds(started, System.nanoTime()) + " s)");
            Map<String, Object> save = VarroaCacheJobs.OWN.equals(c.source)
                    ? saveMap(VarroaCacheSupport.OUTCOME_OWN, ptr.text)
                    : null;
            return state(true, c.source, save);
        }

        /**
         * Runs one loopback call. A fault of the client is an
         * {@code unavailable} reply. The client clears the interrupt flag of
         * a call that an interrupt ends and marks the response, so the
         * marker and the flag are tested after each call.
         */
        static Answer call(Supplier<MiteLoopbackClient.Response> s) throws InterruptedException {
            MiteLoopbackClient.Response resp;
            boolean fault = false;
            try {
                resp = s.get();
            } catch (RuntimeException e) {
                resp = new MiteLoopbackClient.Response(0, null, VarroaCacheSupport.faultText(e));
                fault = true;
            }
            if (resp.interrupted || Thread.interrupted()) {
                throw new InterruptedException("the cache lookup was interrupted");
            }
            VarroaCrossTenantReply r = VarroaCrossTenantReply.parse(resp);
            return new Answer(r, fault ? VarroaCacheSupport.ReplyClass.UNAVAILABLE : VarroaCacheSupport.classify(r));
        }

        private static Off unavailable(Answer a) {
            return new Off("lookup not available: " + VarroaCacheSupport.unavailableCode(a.reply));
        }

        private Map<String, Object> off(TaskListener listener, String reason) {
            log(listener, "off: " + reason);
            return state(false, null, null);
        }

        private void skip(TaskListener listener, VarroaCacheJobs.Candidate c, String reason) {
            log(listener, "skipped " + c.source + " job " + c.job + ": " + reason);
        }

        private void log(TaskListener listener, String text) {
            listener.getLogger().println(VarroaCacheSupport.prefix(args.name) + text);
        }

        private Map<String, Object> state(boolean hit, String source, Map<String, Object> save) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("hit", hit);
            m.put("key", args.key);
            m.put("source", source);
            m.put("save", save);
            return m;
        }

        private Map<String, Object> saveMap(String outcome, String pointer) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("name", args.name);
            m.put("key", args.key);
            m.put("paths", new ArrayList<>(args.storedNames));
            m.put("compression", args.compression);
            m.put("maxSizeMb", args.maxSizeMb);
            m.put("outcome", outcome);
            m.put("pointer", pointer);
            return m;
        }
    }
}
