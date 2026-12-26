package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.init.InitMilestone;
import hudson.init.Initializer;

import java.io.IOException;
import java.nio.file.DirectoryStream;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.varroamiteauth.VarroaCellJobDslBlock;

/**
 * Deletes the credential files that a Git command left on a cell. The Git client deletes its own
 * files, but a Jenkins that ends in the middle of a command leaves them for the life of the pod.
 *
 * <p>It runs before the jobs load, so no build of this process has a file yet.
 */
public final class GitKeyFiles {

    private static final Logger LOGGER = Logger.getLogger(GitKeyFiles.class.getName());

    private static final String PATTERN = "jenkins-gitclient-*";

    private GitKeyFiles() {
    }

    @Initializer(after = InitMilestone.PLUGINS_STARTED, before = InitMilestone.JOB_LOADED)
    public static void deleteLeftFiles() {
        if ("true".equals(System.getenv(VarroaCellJobDslBlock.CELL_ENV))) {
            deleteLeftFiles(Path.of("/tmp"), Jenkins.get().getRootDir().toPath().resolve("caches"));
        }
    }

    /** Deletes the files in {@code tmp}, and in each {@code *@tmp} directory of {@code caches}. */
    static void deleteLeftFiles(Path tmp, Path caches) {
        deleteIn(tmp);
        if (!Files.isDirectory(caches, LinkOption.NOFOLLOW_LINKS)) {
            return;
        }
        try (DirectoryStream<Path> dirs = Files.newDirectoryStream(caches, "*@tmp")) {
            for (Path dir : dirs) {
                deleteIn(dir);
            }
        } catch (IOException | RuntimeException e) {
            LOGGER.log(Level.WARNING, "GitKeyFiles: could not list " + caches, e);
        }
    }

    private static void deleteIn(Path dir) {
        if (!Files.isDirectory(dir, LinkOption.NOFOLLOW_LINKS)) {
            return;
        }
        try (DirectoryStream<Path> files = Files.newDirectoryStream(dir, PATTERN)) {
            for (Path file : files) {
                if (Files.isRegularFile(file, LinkOption.NOFOLLOW_LINKS)) {
                    Files.deleteIfExists(file);
                    LOGGER.info(() -> "GitKeyFiles: deleted a file that a Git command of an earlier process left in " + dir);
                }
            }
        } catch (IOException | RuntimeException e) {
            LOGGER.log(Level.WARNING, "GitKeyFiles: could not delete the left files in " + dir, e);
        }
    }
}
