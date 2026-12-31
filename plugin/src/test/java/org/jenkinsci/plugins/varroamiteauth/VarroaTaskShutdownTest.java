package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import hudson.ExtensionList;
import hudson.init.Terminator;

import java.util.concurrent.atomic.AtomicInteger;

import org.jenkinsci.plugins.workflow.flow.FlowExecutionList;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsSessionRule;

/** A stop of Jenkins is no lost execution. */
public class VarroaTaskShutdownTest {

    private static final AtomicInteger RUNS = new AtomicInteger();

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    /**
     * Runs the work after Jenkins suspended the builds. The read of the step executions then answers an
     * empty list for a live step.
     */
    @Terminator(requires = FlowExecutionList.EXECUTIONS_SUSPENDED)
    public static void runTheWork() throws InterruptedException {
        if (VarroaTaskWaitAction.class.getName().equals(System.getProperty(VarroaTaskShutdownTest.class.getName()))) {
            RUNS.incrementAndGet();
            ExtensionList.lookupSingleton(VarroaTaskWaitWork.class).doRun();
            Thread.sleep(1000);
        }
    }

    /** Jenkins stops with a live step: the work sends no cancel, and the step continues after the start. */
    @Test
    public void stoppingJenkinsSendsNoCancel() throws Throwable {
        System.setProperty(VarroaTaskShutdownTest.class.getName(), VarroaTaskWaitAction.class.getName());
        try {
            // The stub answers through the stop of Jenkins, so a wrong cancel arrives.
            harness.start(tmp.getRoot().toPath());
            sessions.then(j -> {
                WorkflowRun run = TaskStepHarness.build(j, "alpha", "varroa.agentTask(task: 'review')");
                TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
                assertEquals(1, VarroaTaskWaitAction.entries(run).size());
            });
            assertTrue("the work ran while Jenkins stopped", RUNS.get() >= 1);
            assertEquals(0, harness.cancels().size());

            harness.onStatus = body -> TaskStepHarness.completed(null);
            StubLoopback.forgetProcess();
            sessions.then(j -> j.assertBuildStatusSuccess(j.waitForCompletion(TaskStepHarness.loaded(j, "alpha"))));
            assertEquals("one resumed step", 1, harness.starts().size());
            assertEquals(0, harness.cancels().size());
        } finally {
            System.clearProperty(VarroaTaskShutdownTest.class.getName());
            harness.stop();
        }
    }
}
