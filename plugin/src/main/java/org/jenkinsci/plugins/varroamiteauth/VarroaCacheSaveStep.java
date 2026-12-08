package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.FilePath;
import hudson.Launcher;
import hudson.model.BuildListener;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;

import jenkins.model.ArtifactManager;
import jenkins.util.BuildListenerAdapter;

import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * {@code varroaCacheSave}, the second half of {@code varroa.cache}: after a
 * miss it packs the paths and archives a tarball and then its pointer;
 * after a hit from the own job it archives the pointer of the hit again.
 *
 * <p>A script can call this step by its name with values of its own, so the
 * step trusts no argument. It takes the run, the artifact manager, the
 * artifact names, and the staging paths only from its context and its
 * checked arguments, and it writes only artifacts of its own run. A save
 * fault never fails the step: only an argument error, a refusal of the
 * directory check, and an abort do.
 */
public class VarroaCacheSaveStep extends Step {

    private static final String TARBALL_FILE = "cache.tar";
    private static final String POINTER_FILE = "pointer.ref";

    private final Map<String, Object> raw;

    @DataBoundConstructor
    public VarroaCacheSaveStep() {
        this(Map.of());
    }

    VarroaCacheSaveStep(Map<String, Object> raw) {
        this.raw = new LinkedHashMap<>(raw != null ? raw : Map.of());
    }

    Map<String, Object> arguments() {
        return new LinkedHashMap<>(raw);
    }

    @Override
    public StepExecution start(StepContext context) throws Exception {
        return new Execution(context, VarroaCacheSupport.readSave(raw));
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaCacheSave";
        }

        @Override
        public String getDisplayName() {
            return "Save a Varroa build cache";
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(Run.class, FilePath.class, FlowNode.class, Launcher.class, TaskListener.class);
        }

        @Override
        public Step newInstance(Map<String, Object> arguments) {
            return new VarroaCacheSaveStep(arguments);
        }

        @Override
        public Map<String, Object> defineArguments(Step step) {
            return ((VarroaCacheSaveStep) step).arguments();
        }
    }

    static final class Execution extends SynchronousNonBlockingStepExecution<Void> {

        private static final long serialVersionUID = 1L;

        private final VarroaCacheSupport.SaveArgs save;

        Execution(StepContext context, VarroaCacheSupport.SaveArgs save) {
            super(context);
            this.save = save;
        }

        @Override
        protected Void run() throws Exception {
            long started = System.nanoTime();
            Run<?, ?> run = getContext().get(Run.class);
            TaskListener listener = getContext().get(TaskListener.class);
            VarroaCacheSupport.CacheArgs args = save.cache;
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
                notSaved(listener, VarroaCacheSupport.faultText(e));
                return null;
            }
            FilePath staging = null;
            try {
                String runId = VarroaCacheSteps.runId(run);
                if (runId.isEmpty()) {
                    notSaved(listener, "no run identifier");
                    return null;
                }
                staging = VarroaCacheSteps.staging(dir, ws);
                if (staging == null) {
                    notSaved(listener, "no temporary directory");
                    return null;
                }
                staging.mkdirs();
                Launcher launcher = getContext().get(Launcher.class);
                ArtifactManager manager = run.pickArtifactManager();
                BuildListener buildListener = BuildListenerAdapter.wrap(listener);
                String text;
                long size = 0;
                if (VarroaCacheSupport.OUTCOME_MISS.equals(save.outcome)) {
                    VarroaCacheNode.PackResult res = dir.act(new VarroaCacheNode.Pack(ws, args.walkNames,
                            args.gzip(), args.maxSizeMb * 1048576L, staging.child(TARBALL_FILE).getRemote()));
                    if (VarroaCacheNode.PackResult.NONE.equals(res.status)) {
                        notSaved(listener, "no path exists");
                        return null;
                    }
                    if (VarroaCacheNode.PackResult.LARGE.equals(res.status)) {
                        notSaved(listener, "tarball above maxSizeMb");
                        return null;
                    }
                    String artifact = VarroaCacheSupport.tarballArtifact(args, VarroaCacheSupport.newNonce());
                    checkInterrupt();
                    manager.archive(staging, launcher, buildListener, Map.of(artifact, TARBALL_FILE));
                    text = VarroaCacheSupport.pointerText(args, runId, artifact, res.size, res.entries);
                    size = res.size;
                } else {
                    text = save.pointer.text;
                }
                try (OutputStream o = staging.child(POINTER_FILE).write()) {
                    o.write(text.getBytes(StandardCharsets.UTF_8));
                }
                checkInterrupt();
                manager.archive(staging, launcher, buildListener,
                        Map.of(VarroaCacheSupport.pointerArtifact(args.name), POINTER_FILE));
                if (VarroaCacheSupport.OUTCOME_MISS.equals(save.outcome)) {
                    log(listener, "saved (" + VarroaCacheSupport.mib(size) + " MiB, "
                            + VarroaCacheSupport.seconds(started, System.nanoTime()) + " s)");
                } else {
                    log(listener, "kept");
                }
                return null;
            } catch (InterruptedException e) {
                throw e;
            } catch (Exception e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw VarroaCacheSteps.refused(VarroaCacheSupport.CACHE_PREFIX);
                }
                notSaved(listener, VarroaCacheSupport.faultText(e));
                return null;
            } finally {
                if (staging != null) {
                    VarroaCacheSteps.remove(staging);
                }
            }
        }

        private static void checkInterrupt() throws InterruptedException {
            if (Thread.interrupted()) {
                throw new InterruptedException("the cache save was interrupted");
            }
        }

        private void notSaved(TaskListener listener, String reason) {
            log(listener, "not saved: " + reason);
        }

        private void log(TaskListener listener, String text) {
            listener.getLogger().println(VarroaCacheSupport.prefix(save.cache.name) + text);
        }
    }
}
