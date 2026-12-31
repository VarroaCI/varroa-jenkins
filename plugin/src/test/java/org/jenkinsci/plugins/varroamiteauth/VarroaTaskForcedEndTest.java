package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.hamcrest.Matchers.not;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import hudson.model.Result;

import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import org.jenkinsci.plugins.varroamiteauth.TaskStepHarness.Copy;
import org.jenkinsci.plugins.varroamiteauth.VarroaAgentTaskExecution.Phase;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.BodyExecutionCallback;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * The forced end of an agent task step. A unit test of Jenkins kills a build 3 seconds after the forced
 * end, which is earlier than the periodic work. So the tests set the production value of 15 seconds.
 */
public class VarroaTaskForcedEndTest {

    private static final String KILL_GRACE = WorkflowRun.class.getName() + ".killGracePeriod";
    private static final String CAUGHT = "try { varroa.agentTask(task: 'review') } catch (e) { echo 'the script goes on' }\n"
            + "sleep 3600";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private final TaskStepHarness harness = new TaskStepHarness();

    @Before
    public void setUp() {
        System.setProperty(KILL_GRACE, "PT15S");
    }

    @After
    public void tearDown() {
        System.clearProperty(KILL_GRACE);
    }

    private void then(JenkinsSessionRule.Step session) throws Throwable {
        harness.session(sessions, tmp.getRoot().toPath(), j -> {
            try {
                session.run(j);
            } finally {
                HoldResumeStep.release();
            }
        });
    }

    private WorkflowRun forcedEnd(JenkinsRule j, String script) throws Exception {
        harness.onCancel = body -> null;
        WorkflowRun run = TaskStepHarness.build(j, "alpha", script);
        TaskStepHarness.await("wait", () -> !harness.statuses().isEmpty());
        return run;
    }

    /** The recorder answers before Jenkins kills the build: the work delivers the cancel of the ended step. */
    @Test
    public void forcedEnd() throws Throwable {
        then(j -> {
            WorkflowRun run = forcedEnd(j, "try { timeout(time: 2, unit: 'SECONDS') { varroa.agentTask(task: 'review') } }"
                    + " catch (e) { echo 'the script goes on' }\nsleep 3600");
            j.waitForMessage("the script goes on", run);
            assertEquals("a forced end leaves the entry", 1, VarroaTaskWaitAction.entries(run).size());
            int before = harness.cancels().size();
            assertTrue("the step sent its cancel until the forced end", before > 3);

            harness.onCancel = body -> TaskStepHarness.running();
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            assertTrue("Jenkins did not kill the build yet", run.isBuilding());
            assertTrue(harness.cancels().size() > before);
            j.waitForCompletion(run);
            assertThat(TaskStepHarness.buildRecord(run), not(containsString("<stepId>")));
        });
    }

    /** Jenkins kills the build before the recorder answers. The record keeps the entry, and the work ends. */
    @Test
    public void killedBuild() throws Throwable {
        then(j -> {
            WorkflowRun run = forcedEnd(j, CAUGHT);
            run.getExecutor().interrupt();
            j.waitForMessage("the script goes on", run);
            Thread.sleep(1000);
            int before = harness.cancels().size();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));
            j.assertLogContains("Forcibly killing entire build", run);
            int sent = harness.cancels().size() - before;
            assertTrue("only the periodic work sent, " + sent + " times", sent >= 1 && sent <= 5);
            assertThat(TaskStepHarness.buildRecord(run), containsString("<stepId>"));

            int atTheEnd = harness.cancels().size();
            Thread.sleep(7000);
            assertEquals("the work sends nothing for an ended build", atTheEnd, harness.cancels().size());
        });
    }

    private static final String HELD = "holdResume {\n  sleep 3\n  varroa.agentTask(task: 'review')\n}";

    /** Leaves a build whose program holds a sent start, and whose build record is older than the step. */
    private void restoreAnOlderRecord() throws Throwable {
        harness.onStart = body -> null;
        Copy[] copies = new Copy[2];
        then(j -> {
            WorkflowRun run = TaskStepHarness.build(j, "alpha", HELD);
            j.waitForMessage("Sleeping for 3 sec", run);
            TaskStepHarness.await("program", () -> run.getRootDir().toPath().resolve("program.dat").toFile().exists());
            copies[0] = Copy.of(run);
            TaskStepHarness.await("start", () -> !harness.starts().isEmpty());
            copies[1] = TaskStepHarness.copyIn(run, Phase.STARTING);
        });
        Copy.restore(sessions, "alpha", copies[0], copies[1]);
        harness.stub.requests.clear();
        HoldResumeStep.hold();
    }

    /** An older build record has no entry, and Jenkins kills the build with no stop: the process sends nothing. */
    @Test
    public void killBeforeTheRepair() throws Throwable {
        restoreAnOlderRecord();
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            TaskStepHarness.await("hold", HoldResumeStep::isHeld);
            assertEquals(0, VarroaTaskWaitAction.entries(run).size());
            run.doKill();
            HoldResumeStep.release();
            j.waitForCompletion(run);
            Thread.sleep(6000);
            assertThat(TaskStepHarness.buildRecord(run), not(containsString("<stepId>")));
        });
        assertEquals(0, harness.starts().size());
        assertEquals(0, harness.cancels().size());
    }

    /** An older build record has no entry, and Jenkins stops the step and then forces its end. */
    @Test
    public void abortBeforeTheRepair() throws Throwable {
        restoreAnOlderRecord();
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            TaskStepHarness.await("hold", HoldResumeStep::isHeld);
            TaskStepHarness.await("executor", () -> run.getExecutor() != null);
            run.getExecutor().interrupt();
            TaskStepHarness.await("cancel", () -> !harness.cancels().isEmpty());
            assertFalse("the step sends its cancel before its resume", VarroaTaskWaitAction.entries(run).size() > 0);
            j.waitForMessage("Forcibly terminating running steps", run);
            j.waitForCompletion(run);
            HoldResumeStep.release();
            Thread.sleep(500);
        });
        assertEquals("a stopped step sends no start", 0, harness.starts().size());
        TaskStepHarness.assertContract("cancel_before_resume.json",
                harness.stub.bodiesFor(MiteLoopbackClient.TASK_CANCEL_PATH).get(0));
    }

    /** A stop before the resume is not lost: the resume finds the phase, gives the entry back, and sends the cancel. */
    @Test
    public void stopBeforeTheResume() throws Throwable {
        restoreAnOlderRecord();
        harness.onCancel = body -> null;
        then(j -> {
            WorkflowRun run = TaskStepHarness.loaded(j, "alpha");
            TaskStepHarness.await("hold", HoldResumeStep::isHeld);
            TaskStepHarness.executionOf(run).stop(new InterruptedException("stopped"));
            HoldResumeStep.release();
            TaskStepHarness.await("entry", () -> !VarroaTaskWaitAction.entries(run).isEmpty());
            harness.onCancel = body -> TaskStepHarness.row("cancelled", "");
            TaskStepHarness.await("removal", () -> VarroaTaskWaitAction.entries(run).isEmpty());
            j.waitForCompletion(run);
        });
        assertEquals(0, harness.starts().size());
    }

    // ---- The hold before a resume ----

    /**
     * A block whose own resume waits. Jenkins resumes a step only after its enclosing block, so this
     * holds {@code onResume()} of the agent task step before it repairs its wait entry.
     */
    public static final class HoldResumeStep extends Step {

        private static volatile CountDownLatch hold = new CountDownLatch(0);
        private static final Set<String> HELD = ConcurrentHashMap.newKeySet();

        @DataBoundConstructor
        public HoldResumeStep() {
        }

        /** The next session holds each resume inside such a block. */
        static void hold() {
            HELD.clear();
            hold = new CountDownLatch(1);
        }

        static void release() {
            hold.countDown();
        }

        static boolean isHeld() {
            return !HELD.isEmpty();
        }

        @Override
        public StepExecution start(StepContext context) {
            return new Execution(context);
        }

        static final class Execution extends StepExecution {
            private static final long serialVersionUID = 1L;

            Execution(StepContext context) {
                super(context);
            }

            @Override
            public boolean start() {
                getContext().newBodyInvoker()
                        .withCallback(BodyExecutionCallback.wrap(getContext()))
                        .start();
                return false;
            }

            @Override
            public void onResume() {
                HELD.add("held");
                try {
                    hold.await(2, TimeUnit.MINUTES);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            }
        }

        @TestExtension
        public static final class DescriptorImpl extends StepDescriptor {
            @Override
            public String getFunctionName() {
                return "holdResume";
            }

            @Override
            public boolean takesImplicitBlockArgument() {
                return true;
            }

            @Override
            public Set<Class<?>> getRequiredContext() {
                return Set.of();
            }
        }
    }
}
