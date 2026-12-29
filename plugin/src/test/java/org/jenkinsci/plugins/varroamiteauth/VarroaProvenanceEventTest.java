package org.jenkinsci.plugins.varroamiteauth;

import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.branchJob;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.classOf;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.gitea;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.giteaPull;
import static org.jenkinsci.plugins.varroamiteauth.ProvenanceFixture.record;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import hudson.model.Action;
import hudson.model.Result;
import hudson.plugins.git.BranchSpec;
import hudson.plugins.git.GitSCM;
import hudson.plugins.git.RevisionParameterAction;
import hudson.plugins.git.UserRemoteConfig;
import hudson.plugins.git.extensions.GitSCMExtension;
import hudson.plugins.git.extensions.impl.CloneOption;
import hudson.plugins.git.extensions.impl.PreBuildMerge;
import hudson.plugins.git.UserMergeOptions;
import hudson.plugins.git.util.BuildData;
import hudson.scm.NullSCM;
import hudson.scm.SCM;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.EnumMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;
import java.util.stream.Collectors;

import jenkins.plugins.git.GitSCMSource;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMHeadOrigin;
import jenkins.scm.api.SCMRevisionAction;
import jenkins.scm.api.mixin.ChangeRequestCheckoutStrategy;
import jenkins.scm.api.mixin.ChangeRequestSCMHead2;

import net.sf.json.JSONArray;
import net.sf.json.JSONObject;

import org.jenkinsci.plugin.gitea.BranchSCMHead;
import org.jenkinsci.plugin.gitea.ReleaseSCMHead;
import org.jenkinsci.plugins.varroamiteauth.VarroaProvenanceAction.Code;
import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.cps.CpsScmFlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowDefinition;
import org.jenkinsci.plugins.workflow.flow.FlowExecution;
import org.jenkinsci.plugins.workflow.flow.FlowExecutionListener;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.jenkinsci.plugins.workflow.steps.Step;
import org.jenkinsci.plugins.workflow.steps.StepContext;
import org.jenkinsci.plugins.workflow.steps.StepDescriptor;
import org.jenkinsci.plugins.workflow.steps.StepExecution;
import org.jenkinsci.plugins.workflow.steps.StepExecutions;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;
import org.jvnet.hudson.test.TestExtension;
import org.kohsuke.stapler.DataBoundConstructor;

/** Proves the time, the delivery, and the content of the {@code run.provenance} event. */
public class VarroaProvenanceEventTest {

    static {
        // The fixture repository is a local directory, which the git
        // plugin refuses by default.
        System.setProperty("hudson.plugins.git.GitSCM.ALLOW_LOCAL_CHECKOUT", "true");
    }

    private static final String URL = "https://git.example.com/acme/api.git";

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private StubLoopback loopback;

    @Before
    public void openTheGate() throws Exception {
        StubLoopback.forgetProcess();
        PHASES_AT_THE_FIRST_STEP.clear();
        RECORDS_AT_A_STEP.clear();
        VarroaRunRecorder.setGateOverrideForTesting("1");
        loopback = new StubLoopback();
        loopback.start();
    }

    @After
    public void closeTheGate() {
        FakeGitea.stop();
        loopback.stop();
        VarroaRunRecorder.setGateOverrideForTesting(null);
        StubLoopback.forgetProcess();
    }

    // ---- The first step of a script, which reads the spool ----

    private static final List<String> PHASES_AT_THE_FIRST_STEP = new CopyOnWriteArrayList<>();
    private static final List<String> RECORDS_AT_A_STEP = new CopyOnWriteArrayList<>();

    public static final class ReadSpoolStep extends Step {
        @DataBoundConstructor
        public ReadSpoolStep() {
        }

        @Override
        public StepExecution start(StepContext context) {
            return StepExecutions.synchronous(context, c -> {
                String runId = c.get(hudson.model.Run.class).getAction(VarroaIntentAction.class).getRunId();
                PHASES_AT_THE_FIRST_STEP.addAll(spooled(runId));
                new RunSpool().readOrdered(runId).stream()
                        .filter(e -> e.phase.equals(BuildEvent.PHASE_RUN_PROVENANCE))
                        .forEach(e -> RECORDS_AT_A_STEP.add(e.json));
                return null;
            });
        }

        @TestExtension
        public static final class DescriptorImpl extends StepDescriptor {
            @Override
            public String getFunctionName() {
                return "readSpool";
            }

            @Override
            public Set<? extends Class<?>> getRequiredContext() {
                return Set.of(hudson.model.Run.class);
            }
        }
    }

    // ---- A head whose next read fails ----

    private static final AtomicBoolean FAIL_THE_NEXT_READ = new AtomicBoolean();

    public static final class FailingHead extends SCMHead implements ChangeRequestSCMHead2 {
        private static final long serialVersionUID = 1L;

        FailingHead() {
            super("PR-7");
        }

        @Override
        public String getOriginName() {
            if (FAIL_THE_NEXT_READ.getAndSet(false)) {
                throw new IllegalStateException("the read failed");
            }
            return "topic";
        }

        @Override
        public ChangeRequestCheckoutStrategy getCheckoutStrategy() {
            return ChangeRequestCheckoutStrategy.HEAD;
        }

        @Override
        public String getId() {
            return "7";
        }

        @Override
        public SCMHead getTarget() {
            return new SCMHead("main");
        }

        @Override
        public SCMHeadOrigin getOrigin() {
            return SCMHeadOrigin.DEFAULT;
        }
    }

    /** Arms the failure after the start event and before the read of the provenance. */
    @TestExtension("aReadErrorDoesNotStopTheBuild")
    public static final class ArmTheFailure extends FlowExecutionListener {
        @Override
        public void onCreated(FlowExecution execution) {
            FAIL_THE_NEXT_READ.set(true);
        }
    }

    // ---- Helpers ----

    private static List<String> spooled(String runId) {
        return new RunSpool().readOrdered(runId).stream().map(e -> e.phase).toList();
    }

    private static WorkflowJob scripted(JenkinsRule j, String script) throws Exception {
        WorkflowJob job = j.createProject(WorkflowJob.class);
        job.setDefinition(new CpsFlowDefinition(script, true));
        return job;
    }

    private static List<BuildEvent> drainProvenance() {
        return BuildEventSink.get().drain(400).events.stream()
                .filter(e -> e.getPhase().equals(BuildEvent.PHASE_RUN_PROVENANCE)).toList();
    }

    /** A dispatcher that the test steps. It stops at its first wait, so no pass waits for the clock. */
    private BuildEventDispatcher dispatcher() throws Exception {
        Path token = sessions.getHome().toPath().resolve("token");
        AtomicReference<BuildEventDispatcher> self = new AtomicReference<>();
        self.set(new BuildEventDispatcher(BuildEventSink.get(), new RunSpool(), loopback.client(token),
                millis -> self.get().stop()));
        return self.get();
    }

    private static void drainAll(BuildEventDispatcher dispatcher) {
        while (!dispatcher.isStoppedForTesting()) {
            dispatcher.runOnce();
        }
    }

    /** The events that the gateway got, oldest first. */
    private List<JSONObject> delivered(String phase) {
        List<JSONObject> out = new ArrayList<>();
        for (String body : loopback.bodiesFor(StubLoopback.EVENTS_PATH)) {
            for (Object item : JSONArray.fromObject(body)) {
                if (((JSONObject) item).getString("phase").equals(phase)) {
                    out.add((JSONObject) item);
                }
            }
        }
        return out;
    }

    // ---- The time and the delivery ----

    @Test
    public void theEventExistsBeforeTheFirstStep() throws Throwable {
        sessions.then(j -> {
            WorkflowJob job = scripted(j, "readSpool()");
            j.assertBuildStatusSuccess(job.scheduleBuild2(0, StubLoopback.runId(Uuid7.next())));
            assertEquals("no dispatcher ran, so only the recorder wrote the spool",
                    List.of(BuildEvent.PHASE_RUN_PROVENANCE), PHASES_AT_THE_FIRST_STEP);
            List<BuildEvent> events = drainProvenance();
            assertEquals(1, events.size());
            assertEquals("not_change_request", events.get(0).getBuildClass());
            assertEquals("none", events.get(0).getRevisionDecision());
        });
    }

    /** The recorder drops a wrong record with no error to the sender, so the test compares each field on the wire. */
    @Test
    public void theWireHoldsTheExactRecord() throws Throwable {
        sessions.then(j -> {
            FakeGitea.start("echo 'x'");
            assertEquals(Map.of("build_class", "not_change_request", "source_branch", "main",
                            "revision_decision", "trusted", "trusted_repository", "https://git.example.com/acme/api",
                            "trusted_ref", "refs/heads/main", "trusted_commit", "a".repeat(40)),
                    onTheWire(j, branchJob(j, gitea(), new BranchSCMHead("main"))));
            assertEquals(Map.of("build_class", "change_request", "source_branch", "topic",
                            "revision_decision", "trusted", "trusted_repository", "https://git.example.com/acme/api",
                            "trusted_ref", "refs/pull/7/head", "trusted_commit", "c".repeat(40)),
                    onTheWire(j, branchJob(j, gitea(), giteaPull("acme", "api"))));
            assertEquals(Map.of("build_class", "fork", "source_branch", "topic", "revision_decision", "none"),
                    onTheWire(j, branchJob(j, gitea(), giteaPull("other", "api"))));
            assertEquals(Map.of("build_class", "not_change_request", "revision_decision", "none"),
                    onTheWire(j, scripted(j, "echo 'x'")));
        });
    }

    private static final Set<String> FIELDS = Set.of("build_class", "source_branch", "revision_decision",
            "trusted_repository", "trusted_ref", "trusted_commit");

    /** Runs a build and answers the provenance fields that the gateway got for it. */
    private Map<String, String> onTheWire(JenkinsRule j, WorkflowJob job) throws Exception {
        loopback.requests.clear();
        String runId = Uuid7.next();
        j.assertBuildStatusSuccess(job.scheduleBuild2(0, StubLoopback.runId(runId)));
        drainAll(dispatcher());

        List<JSONObject> events = delivered(BuildEvent.PHASE_RUN_PROVENANCE);
        assertEquals("one complete record", 1, events.size());
        assertEquals(runId, events.get(0).getString("run_id"));
        for (String phase : List.of(BuildEvent.PHASE_STARTED, BuildEvent.PHASE_RUN_SOURCE, BuildEvent.PHASE_COMPLETED)) {
            assertEquals("no other phase carries a field: " + phase, Map.of(), fieldsOf(delivered(phase).get(0)));
        }
        return fieldsOf(events.get(0));
    }

    private static Map<String, String> fieldsOf(JSONObject event) {
        return FIELDS.stream().filter(event::has).collect(Collectors.toMap(f -> f, event::getString));
    }

    @Test
    public void theEventReachesTheRecordThroughAnOutage() throws Throwable {
        sessions.then(j -> {
            loopback.setEventsReply(new StubLoopback.Reply(503, ""));
            String runId = Uuid7.next();
            j.assertBuildStatusSuccess(scripted(j, "echo 'x'").scheduleBuild2(0, StubLoopback.runId(runId)));
            drainAll(dispatcher());
            assertFalse("the gateway saw the events in the outage", delivered(BuildEvent.PHASE_RUN_PROVENANCE).isEmpty());
            assertTrue("the event waits in the spool", spooled(runId).contains(BuildEvent.PHASE_RUN_PROVENANCE));
            loopback.requests.clear();

            StubLoopback.forgetProcess();
            loopback.setEventsReply(null);
            BuildEventDispatcher next = dispatcher();
            VarroaBuildEventLifecycle.replaySpoolOnto(next, new RunSpool());
            drainAll(next);

            List<JSONObject> events = delivered(BuildEvent.PHASE_RUN_PROVENANCE);
            assertEquals(1, events.size());
            assertEquals(runId, events.get(0).getString("run_id"));
            assertEquals("not_change_request", events.get(0).getString("build_class"));
            assertEquals(List.of(), spooled(runId));
        });
    }

    /** The gateway of an earlier version answers {@code REJECTED} for the phase that it does not know. */
    @Test
    public void oldGatewayRefusesThePhase() throws Throwable {
        sessions.then(j -> {
            loopback.refusePhase(BuildEvent.PHASE_RUN_PROVENANCE);
            String runId = Uuid7.next();
            j.assertBuildStatusSuccess(scripted(j, "stage('one') { echo 'x' }")
                    .scheduleBuild2(0, StubLoopback.runId(runId)));
            drainAll(dispatcher());

            assertEquals(List.of(BuildEvent.PHASE_RUN_PROVENANCE), loopback.refusals);
            assertEquals("the plugin does not send a refused event again", 1,
                    delivered(BuildEvent.PHASE_RUN_PROVENANCE).size());
            for (String phase : List.of(BuildEvent.PHASE_STARTED, BuildEvent.PHASE_STAGE, BuildEvent.PHASE_COMPLETED)) {
                assertEquals(phase, 1, delivered(phase).size());
            }
            assertEquals("no event waits", List.of(), spooled(runId));
        });
    }

    @Test
    public void aReadErrorDoesNotStopTheBuild() throws Throwable {
        sessions.then(j -> {
            WorkflowJob job = branchJob(j, gitea(), new FailingHead());
            job.setDefinition(new CpsFlowDefinition("echo 'x'", true));
            WorkflowRun run = job.scheduleBuild2(0, StubLoopback.runId(Uuid7.next())).get();
            j.assertBuildStatusSuccess(run);

            List<BuildEvent> events = drainProvenance();
            assertEquals(1, events.size());
            assertEquals("unknown", events.get(0).getBuildClass());
            assertEquals("none", events.get(0).getRevisionDecision());
            assertEquals(Code.READ_FAILED, run.getAction(VarroaProvenanceAction.class).getCode());
        });
    }

    /** The build class is known, and the read of its revision fails. */
    @Test
    public void aFailedReadOfTheRevisionGivesAnUnknownClass() throws Throwable {
        sessions.then(j -> {
            FakeGitea.start("echo 'x'");
            FakeGitea.branchTip = "";
            WorkflowJob job = branchJob(j, gitea(), new BranchSCMHead("main"));
            WorkflowRun run = job.scheduleBuild2(0, StubLoopback.runId(Uuid7.next())).get();
            j.assertBuildStatusSuccess(run);

            BuildEvent event = drainProvenance().get(0);
            assertEquals("unknown", event.getBuildClass());
            assertEquals("none", event.getRevisionDecision());
            assertEquals(Code.READ_FAILED, run.getAction(VarroaProvenanceAction.class).getCode());
        });
    }

    /**
     * The source gives no tip at the start, because the pull request is
     * closed. Then {@code scm} fetches the tip of the open pull request, and
     * it adds the action that a trusted revision needs.
     */
    @Test
    public void aScriptCannotMakeARevisionTrusted() throws Throwable {
        sessions.then(j -> {
            FakeGitea.start("");
            FakeGitea.pullIsOpen = false;
            File repo = repository("readSpool()\nopenThePull()\ndef source = scm\nnode { checkout([$class: 'GitSCM', "
                    + "branches: [[name: '*/main']], userRemoteConfigs: [[url: '"
                    + tmp.getRoot().getAbsolutePath() + "/other']]]) }\nreadSpool()");
            git(tmp.getRoot(), "clone", "-q", repo.getAbsolutePath(), "other");
            WorkflowJob job = branchJob(j, gitea(), giteaPull("acme", "api"),
                    scm(repo.getAbsolutePath(), null, "*/main"));
            // The checkout looks for an earlier build.
            job.onCreatedFromScratch();
            WorkflowRun run = job.scheduleBuild2(0, StubLoopback.runId(Uuid7.next())).get();
            j.assertBuildStatusSuccess(run);

            assertEquals(1, run.getActions(SCMRevisionAction.class).size());
            assertEquals("a read after the script gives another decision", "trusted",
                    VarroaTrustedRevision.of(run, classOf(run)).decision);
            assertEquals("one record before and one after", 2, RECORDS_AT_A_STEP.size());
            assertEquals("the script changes no field", RECORDS_AT_A_STEP.get(0), RECORDS_AT_A_STEP.get(1));
            List<BuildEvent> events = drainProvenance();
            assertEquals(1, events.size());
            assertEquals("change_request", events.get(0).getBuildClass());
            assertEquals("none", events.get(0).getRevisionDecision());
            assertEquals("", events.get(0).getTrustedCommit());
        });
    }

    public static final class OpenThePullStep extends Step {
        @DataBoundConstructor
        public OpenThePullStep() {
        }

        @Override
        public StepExecution start(StepContext context) {
            return StepExecutions.synchronous(context, c -> {
                FakeGitea.pullIsOpen = true;
                return null;
            });
        }

        @TestExtension("aScriptCannotMakeARevisionTrusted")
        public static final class DescriptorImpl extends StepDescriptor {
            @Override
            public String getFunctionName() {
                return "openThePull";
            }

            @Override
            public Set<? extends Class<?>> getRequiredContext() {
                return Set.of();
            }
        }
    }

    /**
     * A full checkout takes a tag when the remote has no branch of the
     * name. A lightweight read fetches only the branch.
     */
    @Test
    public void aFullCheckoutProvesItsBranch() throws Throwable {
        sessions.then(j -> {
            File repo = repository("echo 'x'");
            git(repo, "tag", "origin/gone");
            String url = repo.getAbsolutePath();
            for (String entry : List.of("*/main", "refs/heads/main")) {
                assertEquals(entry, Code.NONE, codeOf(j, scm(url, null, entry), false));
                assertEquals(entry, Code.NONE, codeOf(j, scm(url, null, entry), true));
            }
            assertEquals("a tag in place of the branch", Code.SCM_BRANCH,
                    codeOf(j, scm(url, null, "*/gone"), false));
            assertEquals("a commit", Code.SCM_BRANCH,
                    codeOf(j, scm(url, null, git(repo, "rev-parse", "HEAD")), false));
            assertEquals("a commit that a notification names", Code.SCM_BRANCH, codeOf(j, scm(url, null, "*/main"),
                    false, new RevisionParameterAction(git(repo, "rev-parse", "HEAD"))));
        });
    }

    /** Runs a job that reads its Jenkinsfile from {@code scm}, and answers the code of its class. */
    private static Code codeOf(JenkinsRule j, SCM scm, boolean lightweight, Action... actions) throws Exception {
        CpsScmFlowDefinition definition = new CpsScmFlowDefinition(scm, "Jenkinsfile");
        definition.setLightweight(lightweight);
        List<Action> all = new ArrayList<>(List.of(actions));
        all.add(StubLoopback.runId(Uuid7.next()));
        WorkflowRun run = withDefinition(j, definition).scheduleBuild2(0, all.toArray(new Action[0])).get();
        j.assertBuildStatusSuccess(run);
        assertEquals("only a full checkout keeps its ref", !lightweight, run.getAction(BuildData.class) != null);
        return run.getAction(VarroaProvenanceAction.class).getCode();
    }

    @Test
    public void aFreestyleRunSendsNoProvenance() throws Throwable {
        sessions.then(j -> {
            var run = j.createFreeStyleProject().scheduleBuild2(0, StubLoopback.runId(Uuid7.next())).get();
            j.assertBuildStatusSuccess(run);
            List<String> phases = BuildEventSink.get().drain(400).events.stream().map(BuildEvent::getPhase).toList();
            assertTrue("the run sends its start", phases.contains(BuildEvent.PHASE_STARTED));
            assertFalse(phases.contains(BuildEvent.PHASE_RUN_PROVENANCE));
        });
    }

    @Test
    public void aBuildWithNoClaimSendsNoProvenance() throws Throwable {
        sessions.then(j -> {
            WorkflowRun run = j.buildAndAssertSuccess(scripted(j, "echo 'x'"));
            assertEquals(List.of(), drainProvenance());
            assertEquals(List.of(), run.getActions(VarroaProvenanceAction.class));
        });
    }

    /** The fetch of a branch definition records its tip before Jenkins calls the listener. */
    @Test
    public void theTipIsRecordedBeforeTheFlow() throws Throwable {
        sessions.then(j -> {
            File repo = repository("echo 'x'");
            GitSCMSource source = new GitSCMSource(repo.getAbsolutePath());
            WorkflowJob job = branchJob(j, source, new SCMHead("main"));
            j.assertBuildStatusSuccess(job.scheduleBuild2(0));
            assertEquals(List.of(git(repo, "rev-parse", "HEAD")), TIPS_AT_THE_CREATION);
        });
    }

    private static final List<String> TIPS_AT_THE_CREATION = new CopyOnWriteArrayList<>();

    @TestExtension("theTipIsRecordedBeforeTheFlow")
    public static final class ReadTheTip extends FlowExecutionListener {
        @Override
        public void onCreated(FlowExecution execution) {
            try {
                WorkflowRun run = (WorkflowRun) execution.getOwner().getExecutable();
                TIPS_AT_THE_CREATION.add(VarroaRunRecorder.revisionHash(
                        run.getAction(SCMRevisionAction.class).getRevision()));
            } catch (java.io.IOException e) {
                throw new java.io.UncheckedIOException(e);
            }
        }
    }

    // ---- The cause of an unknown class ----

    @Test
    public void provenanceCode() throws Throwable {
        sessions.then(j -> {
            Map<Code, WorkflowJob> jobs = new EnumMap<>(Code.class);
            jobs.put(Code.NONE, scripted(j, "echo 'x'"));
            jobs.put(Code.SOURCE_NOT_PROVEN, branchJob(j, new GitSCMSource(URL), new SCMHead("main")));
            jobs.put(Code.HEAD_NOT_PROVEN, branchJob(j, gitea(), new ReleaseSCMHead("v1", 1L)));
            jobs.put(Code.SCM_REMOTE, fromScm(j, scm("$REPO", null, "*/main")));
            jobs.put(Code.SCM_REFSPEC, fromScm(j, scm(URL, "+refs/pull/*:refs/remotes/origin/pr/*", "*/main")));
            jobs.put(Code.SCM_BRANCH, fromScm(j, scm(URL, null, "secret/*")));
            jobs.put(Code.SCM_EXTENSION, fromScm(j, scm(URL, null, "*/main",
                    new CloneOption(true, null, null),
                    new PreBuildMerge(new UserMergeOptions("origin", "next", null, null)))));
            jobs.put(Code.SCM_TYPE, fromScm(j, new NullSCM()));
            jobs.put(Code.JOB_TYPE, withDefinition(j, new CpsFlowDefinition("echo 'x'", true) { }));
            WorkflowJob failing = branchJob(j, gitea(), new FailingHead());
            jobs.put(Code.READ_FAILED, failing);
            assertEquals("one case for each code", Set.of(Code.values()), jobs.keySet());

            for (Map.Entry<Code, WorkflowJob> entry : jobs.entrySet()) {
                Code code = entry.getKey();
                WorkflowRun run = record(entry.getValue());
                FAIL_THE_NEXT_READ.set(code == Code.READ_FAILED);
                VarroaBuildClass.Result got = classOf(run);
                assertEquals(code, got.code);
                assertEquals(code.name(), code == Code.NONE ? "not_change_request" : "unknown", got.buildClass);

                String text = VarroaProvenanceAction.text(code);
                assertTrue(text, text.matches("[A-Z][^.]*\\."));
                assertEquals(text, code.name().startsWith("SCM_"), text.contains("use a branch job"));
                for (String value : List.of("$", "/", "example", "acme", "main", "next", "secret", "origin/")) {
                    assertFalse("no text holds a value of the configuration: " + text, text.contains(value));
                }
            }
        });
        assertEquals("a known pull request has no cause", Code.NONE, new VarroaProvenanceAction(Code.NONE).getCode());
        assertEquals("a code of a later version", Code.READ_FAILED, new VarroaProvenanceAction(null).getCode());
    }

    @Test
    public void aResumedBuildSendsNoSecondEventAndKeepsItsCode() throws Throwable {
        File repo = repository("sleep 600");
        String runId = Uuid7.next();
        sessions.then(j -> {
            WorkflowJob job = j.createProject(WorkflowJob.class, "resumed");
            job.setDefinition(new CpsScmFlowDefinition(
                    scm(repo.getAbsolutePath(), "+refs/heads/*:refs/remotes/origin/*", "main"), "Jenkinsfile"));
            WorkflowRun run = job.scheduleBuild2(0, StubLoopback.runId(runId)).waitForStart();
            j.waitForMessage("Sleeping for", run);
            assertEquals("unknown", drainProvenance().get(0).getBuildClass());
        });
        StubLoopback.forgetProcess();
        sessions.then(j -> {
            WorkflowRun run = j.jenkins.getItemByFullName("resumed", WorkflowJob.class).getBuildByNumber(1);
            j.waitForMessage("Resuming build", run);
            run.doStop();
            j.assertBuildStatus(Result.ABORTED, j.waitForCompletion(run));

            List<String> phases = BuildEventSink.get().drain(400).events.stream().map(BuildEvent::getPhase).toList();
            assertTrue("the resumed build has its recorder", phases.contains(BuildEvent.PHASE_COMPLETED));
            assertFalse("a resumed build sends no second event", phases.contains(BuildEvent.PHASE_RUN_PROVENANCE));
            assertEquals(Code.SCM_REFSPEC, run.getAction(VarroaProvenanceAction.class).getCode());
            assertEquals(1, run.getActions(VarroaProvenanceAction.class).size());
        });
    }

    private static GitSCM scm(String url, String refspec, String branch, GitSCMExtension... extensions) {
        return new GitSCM(List.of(new UserRemoteConfig(url, null, refspec, null)), List.of(new BranchSpec(branch)),
                null, null, List.of(extensions));
    }

    private static WorkflowJob fromScm(JenkinsRule j, SCM scm) throws Exception {
        return withDefinition(j, new CpsScmFlowDefinition(scm, "Jenkinsfile"));
    }

    private static WorkflowJob withDefinition(JenkinsRule j, FlowDefinition definition) throws Exception {
        WorkflowJob job = j.createProject(WorkflowJob.class);
        job.setDefinition(definition);
        return job;
    }

    private File repository(String jenkinsfile) throws Exception {
        File repo = tmp.newFolder();
        git(repo, "init", "-q", "-b", "main");
        git(repo, "config", "user.email", "test@example.com");
        git(repo, "config", "user.name", "test");
        Files.writeString(new File(repo, "Jenkinsfile").toPath(), jenkinsfile);
        git(repo, "add", "Jenkinsfile");
        git(repo, "commit", "-q", "-m", "one");
        return repo;
    }

    private static String git(File repo, String... args) throws Exception {
        List<String> command = new ArrayList<>(List.of("git"));
        command.addAll(List.of(args));
        Process process = new ProcessBuilder(command).directory(repo).redirectErrorStream(true).start();
        String out = new String(process.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
        assertEquals("git " + command + ": " + out, 0, process.waitFor());
        return out.trim();
    }
}
