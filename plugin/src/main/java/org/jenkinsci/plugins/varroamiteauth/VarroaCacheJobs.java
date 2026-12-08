package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.Item;
import hudson.model.ItemGroup;
import hudson.model.Job;
import hudson.model.Queue;
import hudson.model.Run;

import java.util.ArrayList;
import java.util.List;

import jenkins.scm.api.SCMHead;
import jenkins.scm.api.mixin.ChangeRequestSCMHead;

/**
 * The ordered candidate jobs of a cache lookup: the own job, then the
 * target branch job of a change request, then each fallback branch job.
 * A candidate is always a job of the own tenant.
 */
final class VarroaCacheJobs {

    static final String OWN = "own";
    static final String TARGET = "target";
    static final String FALLBACK = "fallback";

    private VarroaCacheJobs() {
    }

    /** One candidate job. */
    static final class Candidate {
        /** {@code own}, {@code target}, or {@code fallback}. */
        final String source;
        /** The full name of the job without the tenant and its {@code /}. */
        final String job;
        /** The full name of the job. */
        final String qualified;

        Candidate(String source, String job, String qualified) {
            this.source = source;
            this.job = job;
            this.qualified = qualified;
        }

        @Override
        public String toString() {
            return source + ":" + qualified;
        }
    }

    static List<Candidate> candidates(Run<?, ?> run, List<String> fallbackBranches) {
        return candidates(run.getParent(), fallbackBranches);
    }

    /**
     * The candidates of the own job. A job with no tenant that the cell
     * hosts gives an empty list. A requested name with no sibling, a
     * sibling of another tenant, the own job, and a job that is already in
     * the list are dropped.
     */
    static List<Candidate> candidates(Job<?, ?> own, List<String> fallbackBranches) {
        List<Candidate> out = new ArrayList<>();
        String tenant = tenantOf(own);
        if (tenant == null) {
            return out;
        }
        out.add(candidate(OWN, own, tenant));
        SCMHead head = SCMHead.HeadByItem.findHead(own);
        if (head instanceof ChangeRequestSCMHead) {
            SCMHead target = ((ChangeRequestSCMHead) head).getTarget();
            if (target != null) {
                addSibling(out, own, tenant, target.getName(), TARGET);
            }
        }
        if (fallbackBranches != null) {
            for (String b : fallbackBranches) {
                addSibling(out, own, tenant, b, FALLBACK);
            }
        }
        return out;
    }

    private static void addSibling(List<Candidate> out, Job<?, ?> own, String tenant, String name, String source) {
        ItemGroup<? extends Item> parent = own.getParent();
        if (parent == null || name == null) {
            return;
        }
        Job<?, ?> match = null;
        for (Item item : parent.getItems()) {
            if (!(item instanceof Job)) {
                continue;
            }
            SCMHead h = SCMHead.HeadByItem.findHead(item);
            String n = h != null ? h.getName() : item.getName();
            if (name.equals(n)) {
                match = (Job<?, ?>) item;
                break;
            }
        }
        if (match == null || match == own || !tenant.equals(tenantOf(match))) {
            return;
        }
        String qualified = match.getFullName();
        for (Candidate c : out) {
            if (c.qualified.equals(qualified)) {
                return;
            }
        }
        out.add(candidate(source, match, tenant));
    }

    private static Candidate candidate(String source, Job<?, ?> job, String tenant) {
        String qualified = job.getFullName();
        String rel = qualified.startsWith(tenant + "/") ? qualified.substring(tenant.length() + 1) : qualified;
        return new Candidate(source, rel, qualified);
    }

    /** The tenant of the job of a run, or the empty string. */
    static String tenantOf(Run<?, ?> run) {
        String t = tenantOf(run.getParent());
        return t != null ? t : "";
    }

    private static String tenantOf(Job<?, ?> job) {
        if (!(job instanceof Queue.Task)) {
            return null;
        }
        return VarroaTenantResolver.tenantOf((Queue.Task) job);
    }
}
