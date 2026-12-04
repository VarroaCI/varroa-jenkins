package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import hudson.model.TaskListener;
import jenkins.branch.BranchBuildStrategy;
import jenkins.branch.BranchBuildStrategyDescriptor;
import jenkins.scm.api.SCMHead;
import jenkins.scm.api.SCMRevision;
import jenkins.scm.api.SCMSource;
import jenkins.scm.api.SCMSourceOwner;
import jenkins.scm.api.mixin.TagSCMHead;
import org.kohsuke.accmod.Restricted;
import org.kohsuke.accmod.restrictions.NoExternalUse;
import org.kohsuke.stapler.DataBoundConstructor;

/**
 * Builds a branch job once when a push names its head. A scan that discovers
 * a branch builds nothing, so the skip strategy stays in force for scans.
 *
 * <p>The strategy answers true only when three things hold. The job has no
 * built revision. Its seen revision is absent or equals the current revision.
 * A recorded push names the head at the current revision. A seen revision
 * that differs from the current one is left to the skip strategy. Each branch
 * job consumes a push event once. Tags never build.
 *
 * <p>A cell home does not survive a roll. The first scan of a new pod can see
 * a pushed revision before its delivery arrives, so the seen revision can
 * equal the pushed one. That push still builds the job once.
 */
@Restricted(NoExternalUse.class)
public class VarroaPushedBranchBuildStrategy extends BranchBuildStrategy {

    @DataBoundConstructor
    public VarroaPushedBranchBuildStrategy() {
    }

    @Override
    public boolean isAutomaticBuild(
            SCMSource source,
            SCMHead head,
            SCMRevision currRevision,
            SCMRevision lastBuiltRevision,
            SCMRevision lastSeenRevision,
            TaskListener listener) {
        if (lastBuiltRevision != null || head instanceof TagSCMHead) {
            return false;
        }
        boolean seenByScan = lastSeenRevision != null;
        if (seenByScan && !lastSeenRevision.equals(currRevision)) {
            return false;
        }
        if (!PushedHeadRegistry.get().consume(source, head, currRevision, ownerKey(source, head))) {
            return false;
        }
        listener.getLogger().println(seenByScan
                ? "Varroa: a push named " + head.getName() + " after a scan saw it; building it once"
                : "Varroa: a push named " + head.getName() + " before its job existed; building it once");
        return true;
    }

    private static String ownerKey(SCMSource source, SCMHead head) {
        SCMSourceOwner owner = source.getOwner();
        String ownerName = owner != null ? owner.getFullName() : "null";
        return ownerName + "\u0000" + source.getId() + "\u0000" + head.getName();
    }

    /** Descriptor for the strategy. The symbol is referenced by no configuration. */
    @Extension
    @Restricted(NoExternalUse.class)
    public static class DescriptorImpl extends BranchBuildStrategyDescriptor {

        @Override
        public String getDisplayName() {
            return "Build a branch that a push creates";
        }
    }
}
