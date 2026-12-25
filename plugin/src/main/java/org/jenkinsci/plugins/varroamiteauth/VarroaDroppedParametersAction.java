package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.model.InvisibleAction;
import hudson.model.Run;
import hudson.model.TaskListener;
import hudson.model.listeners.RunListener;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Names the supplied parameters a build does not hold, because its job does
 * not declare them. {@link VarroaRunTriggerAction} attaches the action to a
 * re-run, a replay, and a forwarded build. The build log then tells the
 * reader that the build runs without these parameters.
 *
 * <p>The action holds names and never a value, because a value can be a
 * secret.
 */
public class VarroaDroppedParametersAction extends InvisibleAction {

    private final List<String> names;

    VarroaDroppedParametersAction(List<String> names) {
        this.names = new ArrayList<>(names);
    }

    List<String> getNames() {
        return Collections.unmodifiableList(names);
    }

    /** Writes one build log line for each dropped name when the build starts. */
    @Extension
    public static class Printer extends RunListener<Run<?, ?>> {
        @Override
        public void onStarted(Run<?, ?> run, TaskListener listener) {
            VarroaDroppedParametersAction action = run.getAction(VarroaDroppedParametersAction.class);
            if (action == null) {
                return;
            }
            for (String name : action.getNames()) {
                listener.getLogger().println("Varroa started this build without the parameter " + name
                        + ", because the job does not declare it on this controller.");
            }
        }
    }
}
