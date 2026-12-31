package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;

import hudson.model.FreeStyleBuild;
import hudson.model.FreeStyleProject;

import java.io.IOException;
import java.util.List;

import org.jenkinsci.plugins.varroamiteauth.VarroaTaskWaitAction.Entry;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.jvnet.hudson.test.JenkinsSessionRule;

/** The wait entries of a build record. */
public class VarroaTaskWaitActionTest {

    @Rule
    public JenkinsSessionRule sessions = new JenkinsSessionRule();

    private static FreeStyleBuild first(JenkinsRule j) throws Exception {
        return j.buildAndAssertSuccess(j.createFreeStyleProject("job"));
    }

    private static FreeStyleBuild loaded(JenkinsRule j) {
        return j.jenkins.getItemByFullName("job", FreeStyleProject.class).getBuildByNumber(1);
    }

    private static List<String> texts(FreeStyleBuild run) {
        return VarroaTaskWaitAction.entries(run).stream()
                .map(e -> e.stepId + "#" + e.attempt + "@" + e.executionId).toList();
    }

    /** Each writer saves the build record in the same call, so a restart reads the last write. */
    @Test
    public void entriesSurviveARestart() throws Throwable {
        sessions.then(j -> {
            FreeStyleBuild run = first(j);
            assertEquals(List.of(), texts(run));
            assertNull("a read attaches no action", run.getAction(VarroaTaskWaitAction.class));
            VarroaTaskWaitAction.add(run, new Entry("a", 1, "a"));
            VarroaTaskWaitAction.add(run, new Entry("b", 1, "b"));
        });
        sessions.then(j -> {
            assertEquals(List.of("a#1@a", "b#1@b"), texts(loaded(j)));
            VarroaTaskWaitAction.remove(loaded(j), "a");
        });
        sessions.then(j -> assertEquals(List.of("b#1@b"), texts(loaded(j))));
    }

    /** A newer build record has no entry, and an older one can hold another attempt. */
    @Test
    public void makeEqualRepairsTheEntry() throws Throwable {
        sessions.then(j -> {
            FreeStyleBuild run = first(j);
            VarroaTaskWaitAction.makeEqual(run, new Entry("a", 1, "a"));
            VarroaTaskWaitAction.makeEqual(run, new Entry("other", 1, "other"));
            VarroaTaskWaitAction.makeEqual(run, new Entry("a", 2, "a"));
            VarroaTaskWaitAction.makeEqual(run, new Entry("a", 2, "a"));
        });
        sessions.then(j -> assertEquals(List.of("other#1@other", "a#2@a"), texts(loaded(j))));
    }

    /** A save that fails changes nothing, so no entry exists that the build record on disk does not hold. */
    @Test
    public void aFailedSaveChangesNothing() throws Throwable {
        sessions.then(j -> {
            FreeStyleBuild run = first(j);
            VarroaTaskWaitAction.add(run, new Entry("a", 1, "a"));
            java.nio.file.Path record = run.getRootDir().toPath().resolve("build.xml");
            java.nio.file.Files.delete(record);
            java.nio.file.Files.createDirectories(record.resolve("blocked"));
            assertThrows(IOException.class, () -> VarroaTaskWaitAction.add(run, new Entry("b", 1, "b")));
            assertThrows(IOException.class, () -> VarroaTaskWaitAction.remove(run, "a"));
            assertEquals(List.of("a#1@a"), texts(run));
        });
    }
}
