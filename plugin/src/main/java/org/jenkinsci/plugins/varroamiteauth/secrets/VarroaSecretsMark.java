package org.jenkinsci.plugins.varroamiteauth.secrets;

import hudson.model.InvisibleAction;
import hudson.model.Run;

import java.io.IOException;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.model.RunAction2;

import org.jenkinsci.plugins.varroamiteauth.RunStatePusher;
import org.jenkinsci.plugins.varroamiteauth.VarroaRunRecorder;

/**
 * Marks a build that got a value of the secrets engine. The mark is in {@code build.xml}, and it
 * holds no value.
 *
 * <p>{@code read} is on disk before the first value reaches the build. {@code stopped} says that
 * Varroa stores no state of the build. A process that loads a live build with {@code read} does not
 * know which values the earlier process gave, so it cannot search the state for them. It therefore
 * stops the stored state at once. The load is the event, and not the start of Jenkins, because a
 * move loads a build into a Jenkins that runs already.
 */
public final class VarroaSecretsMark extends InvisibleAction implements RunAction2 {

    private static final Logger LOGGER = Logger.getLogger(VarroaSecretsMark.class.getName());

    private volatile boolean read;
    private volatile boolean stopped;

    /** Whether the build got a value of the secrets engine. */
    public boolean isRead() {
        return read;
    }

    /** Whether Varroa stores no state of the build. */
    public boolean isStopped() {
        return stopped;
    }

    @Override
    public void onAttached(Run<?, ?> run) {
        // The caller that attaches the mark saves the build.
    }

    @Override
    public void onLoad(Run<?, ?> run) {
        // Jenkins loads each finished build too, and a finished build changes nothing.
        if (!run.isBuilding() || !(read || stopped)) {
            return;
        }
        stop(run);
        RunStatePusher.drop(run, VarroaRunRecorder.runIdOf(run));
    }

    private static VarroaSecretsMark of(Run<?, ?> run) {
        synchronized (run) {
            VarroaSecretsMark mark = run.getAction(VarroaSecretsMark.class);
            if (mark == null) {
                mark = new VarroaSecretsMark();
                run.addAction(mark);
            }
            return mark;
        }
    }

    /** Whether Varroa stores no state of {@code run}. */
    public static boolean isStopped(Run<?, ?> run) {
        VarroaSecretsMark mark = run == null ? null : run.getAction(VarroaSecretsMark.class);
        return mark != null && mark.stopped;
    }

    /** Saves {@code read}. A failed save throws and leaves no mark, so the next read saves again. */
    static void saveRead(Run<?, ?> run) throws IOException {
        VarroaSecretsMark mark = of(run);
        synchronized (mark) {
            if (mark.read) {
                return;
            }
            mark.read = true;
            try {
                run.save();
            } catch (IOException | RuntimeException e) {
                mark.read = false;
                throw e;
            }
        }
    }

    /**
     * Saves {@code stopped}. A failed save changes nothing for this process. The next process finds
     * {@code read} and stops too.
     */
    public static void stop(Run<?, ?> run) {
        VarroaSecretsMark mark = of(run);
        synchronized (mark) {
            if (mark.stopped) {
                return;
            }
            mark.stopped = true;
            try {
                run.save();
            } catch (IOException | RuntimeException e) {
                LOGGER.log(Level.WARNING, "VarroaSecretsMark: could not save the mark of " + run.getExternalizableId(), e);
            }
        }
    }
}
