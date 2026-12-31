package org.jenkinsci.plugins.varroamiteauth;

import hudson.AbortException;
import hudson.Extension;
import hudson.model.Run;
import hudson.model.TaskListener;

import java.util.Map;
import java.util.Set;

import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.graph.FlowNode;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.kohsuke.stapler.DataBoundConstructor;
import org.kohsuke.stapler.DataBoundSetter;

/**
 * {@code varroaAgentTask}: starts one agent task of the tenant of the build, or one that another tenant
 * exports to it, waits for its end, and answers the fields of {@code varroa.VarroaTaskHandle}. With
 * {@code wait: false}, it answers after the start. With {@code join}, it starts nothing and waits for the
 * task run of a handle.
 * {@link VarroaAgentTaskExecution} does the work.
 *
 * <p>The step binds each argument, because a declarative {@code steps} block refuses a direct call
 * with an argument that the step does not bind.
 */
public class VarroaAgentTaskStep extends Step {

    private final String task;
    private Object inputs;
    private boolean wait = true;
    private boolean propagate = true;
    private Object join;

    @DataBoundConstructor
    public VarroaAgentTaskStep(String task) {
        this.task = task;
    }

    public String getTask() {
        return task;
    }

    public Object getInputs() {
        return inputs;
    }

    @DataBoundSetter
    public void setInputs(Object inputs) {
        this.inputs = inputs;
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

    public Object getJoin() {
        return join;
    }

    @DataBoundSetter
    public void setJoin(Object join) {
        this.join = join;
    }

    @Override
    public StepExecution start(StepContext context) throws AbortException {
        if (join != null) {
            Map.Entry<String, Integer> handle = VarroaTaskArguments.join(join);
            return VarroaAgentTaskExecution.join(context, handle.getKey(), handle.getValue());
        }
        VarroaTaskArguments.checkTask(task);
        Map<String, String> texts = VarroaTaskArguments.inputs(inputs);
        return VarroaAgentTaskExecution.start(context, task, texts, wait, propagate);
    }

    @Extension
    public static final class DescriptorImpl extends StepDescriptor {
        @Override
        public String getFunctionName() {
            return "varroaAgentTask";
        }

        @Override
        public String getDisplayName() {
            return "Run a Varroa agent task";
        }

        @Override
        public Set<Class<?>> getRequiredContext() {
            return Set.of(Run.class, TaskListener.class, FlowExecution.class, FlowNode.class);
        }

        @Override
        public Step newInstance(Map<String, Object> arguments) throws Exception {
            VarroaTaskArguments.checkStepNames(arguments);
            return super.newInstance(arguments);
        }
    }
}
