package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.ExtensionComponent;
import hudson.model.Queue;
import hudson.model.queue.QueueListener;

import java.util.Collection;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.function.Consumer;
import java.util.logging.Level;
import java.util.logging.Logger;

import jenkins.ExtensionFilter;

/**
 * Stops the "queued" forge status of a pinned build.
 *
 * <p>Two plugins write a pending status or a queued check when a job enters
 * the queue. Both read the present head of the job and never the queue item.
 * A pinned build ends its status on the pinned commit, so the pending mark
 * on the present head would never end. This filter takes the two listeners
 * out of the extension list, and {@link Relay} calls them for every item
 * with no pin. A listener with an unknown name stays in the list.
 */
@Extension
public class VarroaQueuedStatusFilter extends ExtensionFilter {

    private static final Logger LOGGER = Logger.getLogger(VarroaQueuedStatusFilter.class.getName());

    /** The binary names of the listeners. No forge plugin is a compile dependency. */
    static final Set<String> HELD_LISTENERS = Set.of(
            "org.jenkinsci.plugins.github_branch_source.GitHubBuildStatusNotification$JobScheduledListener",
            "io.jenkins.plugins.checks.status.BuildStatusChecksPublisher$JobScheduledListener");

    private final Map<String, QueueListener> held = new ConcurrentHashMap<>();

    @Override
    public <T> boolean allows(Class<T> type, ExtensionComponent<T> component) {
        Object instance = component.getInstance();
        if (!(instance instanceof QueueListener) || !HELD_LISTENERS.contains(instance.getClass().getName())) {
            return true;
        }
        hold((QueueListener) instance);
        return false;
    }

    /** Keeps one listener for each class, because Jenkins can load the list again. */
    void hold(QueueListener listener) {
        held.put(listener.getClass().getName(), listener);
    }

    /** Answers the listeners that the filter holds. */
    Collection<QueueListener> held() {
        return held.values();
    }

    /** Passes each queue event of an item with no pin to the held listeners. */
    @Extension
    public static class Relay extends QueueListener {

        @Override
        public void onEnterWaiting(Queue.WaitingItem item) {
            relay(item, l -> l.onEnterWaiting(item));
        }

        @Override
        public void onLeaveWaiting(Queue.WaitingItem item) {
            relay(item, l -> l.onLeaveWaiting(item));
        }

        @Override
        public void onEnterBlocked(Queue.BlockedItem item) {
            relay(item, l -> l.onEnterBlocked(item));
        }

        @Override
        public void onLeaveBlocked(Queue.BlockedItem item) {
            relay(item, l -> l.onLeaveBlocked(item));
        }

        @Override
        public void onEnterBuildable(Queue.BuildableItem item) {
            relay(item, l -> l.onEnterBuildable(item));
        }

        @Override
        public void onLeaveBuildable(Queue.BuildableItem item) {
            relay(item, l -> l.onLeaveBuildable(item));
        }

        @Override
        public void onLeft(Queue.LeftItem item) {
            relay(item, l -> l.onLeft(item));
        }

        private static void relay(Queue.Item item, Consumer<QueueListener> event) {
            if (item.getAction(VarroaPinnedRevisionAction.class) != null) {
                return;
            }
            VarroaQueuedStatusFilter filter = ExtensionFilter.all().get(VarroaQueuedStatusFilter.class);
            if (filter == null) {
                return;
            }
            for (QueueListener listener : filter.held()) {
                try {
                    event.accept(listener);
                } catch (RuntimeException e) {
                    LOGGER.log(Level.WARNING, "queue listener " + listener.getClass().getName() + " failed", e);
                }
            }
        }
    }
}
