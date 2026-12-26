package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.init.InitMilestone;
import hudson.init.Initializer;

import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;

import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

public class GitKeyFilesTest {

    @Rule
    public TemporaryFolder dir = new TemporaryFolder();

    @Test
    public void leftoverKeyFilesAreDeleted() throws Exception {
        Path tmp = dir.newFolder("tmp").toPath();
        Path caches = dir.newFolder("home", "caches").toPath();
        Path cacheTmp = Files.createDirectory(caches.resolve("git-1@tmp"));
        Path cache = Files.createDirectory(caches.resolve("git-1"));
        Path elsewhere = dir.newFolder("elsewhere").toPath();

        Path key = Files.writeString(tmp.resolve("jenkins-gitclient-ssh123.key"), "stub");
        Path cacheKey = Files.writeString(cacheTmp.resolve("jenkins-gitclient-pass456.sh"), "stub");

        Path other = Files.writeString(tmp.resolve("ssh123.key"), "stub");
        Path inCache = Files.writeString(cache.resolve("jenkins-gitclient-ssh.key"), "stub");
        Path target = Files.writeString(elsewhere.resolve("jenkins-gitclient-target.key"), "stub");
        Path link = Files.createSymbolicLink(tmp.resolve("jenkins-gitclient-link"), target);
        Path inDir = Files.writeString(
                Files.createDirectory(tmp.resolve("jenkins-gitclient-dir")).resolve("jenkins-gitclient-x"), "stub");
        Files.createSymbolicLink(caches.resolve("link@tmp"), elsewhere);

        GitKeyFiles.deleteLeftFiles(tmp, caches);

        assertFalse(Files.exists(key));
        assertFalse(Files.exists(cacheKey));
        assertTrue("another name stays", Files.exists(other));
        assertTrue("a file of the cache itself stays", Files.exists(inCache));
        assertTrue("the target of a link stays", Files.exists(target));
        assertTrue("a link stays", Files.exists(link, LinkOption.NOFOLLOW_LINKS));
        assertTrue("a file below a directory stays", Files.exists(inDir));
    }

    @Test
    public void aHomeWithNoCacheIsNoError() throws Exception {
        GitKeyFiles.deleteLeftFiles(dir.getRoot().toPath().resolve("none"), dir.getRoot().toPath().resolve("caches"));
    }

    @Test
    public void theDeleteRunsBeforeAnyJobLoads() throws Exception {
        Initializer when = GitKeyFiles.class.getMethod("deleteLeftFiles").getAnnotation(Initializer.class);
        assertEquals(InitMilestone.PLUGINS_STARTED, when.after());
        assertEquals(InitMilestone.JOB_LOADED, when.before());
    }
}
