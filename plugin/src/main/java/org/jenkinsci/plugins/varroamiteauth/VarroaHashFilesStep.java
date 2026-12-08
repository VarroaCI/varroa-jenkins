package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.FilePath;
import hudson.model.TaskListener;

import java.io.IOException;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;

import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.SynchronousNonBlockingStepExecution;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * {@code varroaHashFiles}, backing {@code varroa.hashFiles}: one SHA-256
 * over the sorted relative paths and the contents of the files that the
 * globs match below the current directory. The files are read on the node.
 *
 * <p>The descriptor overrides {@link StepDescriptor#newInstance(Map)}, so the
 * step reads the named arguments of the script itself, with no Structs
 * binding, and refuses each name and type that it does not know.
 */
public class VarroaHashFilesStep extends Step {

    private final Map<String, Object> raw;

    @DataBoundConstructor
    public VarroaHashFilesStep() {
        this(Map.of());
    }

    VarroaHashFilesStep(Map<String, Object> raw) {
        this.raw = new LinkedHashMap<>(raw != null ? raw : Map.of());
    }

    Map<String, Object> arguments() {
        return new LinkedHashMap<>(raw);
    }

    @Override
    public StepExecution start(StepContext context) throws Exception {
        return new Execution(context, new ArrayList<>(VarroaCacheSupport.readGlobs(raw)));
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaHashFiles";
        }

        @Override
        public String getDisplayName() {
            return "Hash files for a Varroa cache key";
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(FilePath.class, FlowNode.class, TaskListener.class);
        }

        @Override
        public Step newInstance(Map<String, Object> arguments) {
            return new VarroaHashFilesStep(arguments);
        }

        @Override
        public Map<String, Object> defineArguments(Step step) {
            return ((VarroaHashFilesStep) step).arguments();
        }
    }

    static final class Execution extends SynchronousNonBlockingStepExecution<String> {

        private static final long serialVersionUID = 1L;

        private final ArrayList<String> globs;

        Execution(StepContext context, ArrayList<String> globs) {
            super(context);
            this.globs = globs;
        }

        @Override
        protected String run() throws Exception {
            FilePath dir = getContext().get(FilePath.class);
            String ws = VarroaCacheSteps.workspacePath(getContext().get(FlowNode.class));
            if (ws == null) {
                throw VarroaCacheSteps.refused(VarroaCacheSupport.HASH_PREFIX);
            }
            try {
                return dir.act(new VarroaCacheNode.Hash(ws, globs));
            } catch (IOException e) {
                if (VarroaCacheNode.isRefusal(e)) {
                    throw VarroaCacheSteps.refused(VarroaCacheSupport.HASH_PREFIX);
                }
                throw e;
            }
        }
    }
}
