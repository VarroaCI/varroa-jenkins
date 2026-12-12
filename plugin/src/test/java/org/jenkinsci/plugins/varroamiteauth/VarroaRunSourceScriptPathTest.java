package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;

import hudson.model.Action;
import hudson.model.TaskListener;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;

import jenkins.branch.BranchProjectFactoryDescriptor;
import jenkins.branch.BranchSource;
import jenkins.branch.MultiBranchProject;
import jenkins.branch.OrganizationFolder;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.SCMSourceCriteria;
import jenkins.scm.impl.mock.MockSCMController;
import jenkins.scm.impl.mock.MockSCMDiscoverBranches;
import jenkins.scm.impl.mock.MockSCMNavigator;
import jenkins.scm.impl.mock.MockSCMSource;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionOwner;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.multibranch.AbstractWorkflowBranchProjectFactory;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowBranchProjectFactory;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProject;
import org.jenkinsci.plugins.workflow.multibranch.WorkflowMultiBranchProjectFactory;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.TestExtension;

/**
 * Tests the script path that the {@code run.source} events of a branch job
 * carry. The definition of a branch job declares no script path getter, so
 * the path comes from the branch project factory of the multibranch parent.
 */
public class VarroaRunSourceScriptPathTest {

    private static final String SCRIPT_PATH = "ci/Jenkinsfile";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    private MockSCMController controller;

    @Before
    public void setUp() throws IOException {
        VarroaRunRecorder.resetStateForTesting();
        BuildEventSink.get().resetForTesting();
        VarroaRunRecorder.setGateOverrideForTesting("1");
        controller = MockSCMController.create();
        controller.createRepository("repo");
        controller.addFile("repo", "master", "add the pipeline", SCRIPT_PATH,
                "echo 'hi'".getBytes(StandardCharsets.UTF_8));
    }

    @After
    public void tearDown() {
        VarroaRunRecorder.setGateOverrideForTesting(null);
        controller.close();
    }

    @Test
    public void aMultibranchBranchRunRecordsTheFactoryScriptPath() throws Exception {
        WorkflowBranchProjectFactory factory = new WorkflowBranchProjectFactory();
        factory.setScriptPath(SCRIPT_PATH);
        WorkflowMultiBranchProject project = indexedProject("mb", factory);

        List<BuildEvent> sources = runSources(branchJob(project));

        assertFalse("the branch run emits a source event", sources.isEmpty());
        for (BuildEvent source : sources) {
            assertEquals("each source event names the factory script path",
                    SCRIPT_PATH, source.getDefinitionPath());
        }
    }

    @Test
    public void anOrganizationFolderBranchRunRecordsTheFolderScriptPath() throws Exception {
        OrganizationFolder folder = j.jenkins.createProject(OrganizationFolder.class, "org");
        folder.getNavigators().add(new MockSCMNavigator(controller, new MockSCMDiscoverBranches()));
        WorkflowMultiBranchProjectFactory factory = new WorkflowMultiBranchProjectFactory();
        factory.setScriptPath(SCRIPT_PATH);
        folder.getProjectFactories().add(factory);
        folder.save();
        folder.scheduleBuild2(0);
        j.waitUntilNoActivity();
        WorkflowMultiBranchProject project = (WorkflowMultiBranchProject) folder.getItem("repo");
        assertNotNull("the folder scan creates the repository project", project);

        List<BuildEvent> sources = runSources(branchJob(project));

        assertFalse("the branch run emits a source event", sources.isEmpty());
        for (BuildEvent source : sources) {
            assertEquals("each source event names the folder script path",
                    SCRIPT_PATH, source.getDefinitionPath());
        }
    }

    @Test
    public void aBranchRunWhoseFactoryHasNoScriptPathRecordsNone() throws Exception {
        WorkflowMultiBranchProject project = indexedProject("inline", new NoScriptPathFactory());

        List<BuildEvent> sources = runSources(branchJob(project));

        assertFalse("the branch run emits a source event", sources.isEmpty());
        for (BuildEvent source : sources) {
            assertEquals("a factory with no script path gives no path", "", source.getDefinitionPath());
        }
    }

    /** Creates a multibranch project over the mock repository and runs its first scan. */
    private WorkflowMultiBranchProject indexedProject(String name, AbstractWorkflowBranchProjectFactory factory)
            throws Exception {
        WorkflowMultiBranchProject project = j.jenkins.createProject(WorkflowMultiBranchProject.class, name);
        project.setProjectFactory(factory);
        project.getSourcesList().add(new BranchSource(
                new MockSCMSource(controller, "repo", new MockSCMDiscoverBranches())));
        project.save();
        project.scheduleBuild2(0);
        j.waitUntilNoActivity();
        return project;
    }

    private static WorkflowJob branchJob(WorkflowMultiBranchProject project) {
        WorkflowJob job = project.getItem("master");
        assertNotNull("the scan creates the master branch job", job);
        return job;
    }

    /**
     * Runs one granted build of the branch job and answers its source
     * events. The scan builds the branch first with no intent action, so
     * the recorder emits nothing for that build, and the sink reset drops
     * nothing of this run.
     */
    private List<BuildEvent> runSources(WorkflowJob job) throws Exception {
        BuildEventSink.get().resetForTesting();
        VarroaIntentAction action = new VarroaIntentAction(Uuid7.next(), "", null, System.currentTimeMillis());
        j.assertBuildStatusSuccess(job.scheduleBuild2(0, action));
        List<BuildEvent> sources = new ArrayList<>();
        for (BuildEvent event : BuildEventSink.get().drain(400).events) {
            if (BuildEvent.PHASE_RUN_SOURCE.equals(event.getPhase())) {
                sources.add(event);
            }
        }
        return sources;
    }

    /** A branch factory that declares no script path and gives each branch an inline script. */
    public static final class NoScriptPathFactory extends AbstractWorkflowBranchProjectFactory {

        @Override
        protected FlowDefinition createDefinition() {
            return new InlineBranchDefinition();
        }

        @Override
        protected SCMSourceCriteria getSCMSourceCriteria(SCMSource source) {
            return (probe, listener) -> true;
        }

        /** Registers the descriptor that the multibranch project reads for its factory. */
        @TestExtension("aBranchRunWhoseFactoryHasNoScriptPathRecordsNone")
        public static final class DescriptorImpl extends BranchProjectFactoryDescriptor {
            @Override
            public boolean isApplicable(Class<? extends MultiBranchProject> clazz) {
                return WorkflowMultiBranchProject.class.isAssignableFrom(clazz);
            }
        }
    }

    /** An inline branch definition. It declares no script path getter. */
    static final class InlineBranchDefinition extends FlowDefinition {
        @Override
        public FlowExecution create(FlowExecutionOwner owner, TaskListener listener, List<? extends Action> actions)
                throws Exception {
            return new CpsFlowDefinition("echo 'inline'", true).create(owner, listener, actions);
        }
    }
}
