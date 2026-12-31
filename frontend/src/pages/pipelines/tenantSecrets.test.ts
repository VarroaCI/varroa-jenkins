import { describe, expect, it } from "vitest";
import { createFleetLock, createTenantSecret, createTenantSecrets } from "../../test/factories";
import { createAgentTask } from "../../test/agentTaskFactories";
import { credentialsKnown, engineHasProblem, engineText, groupSecrets, isRefused } from "./tenantSecrets";
import {
  LOCK_WAIT_MS, eventPlace, lockProblems, placementProblems, runnerProblems, secretProblems, taskProblems,
} from "./tenantProblems";

const EARLY = "2026-12-20T10:00:00Z";
const LATE = "2026-12-20T11:00:00Z";
const refusal = (at: string) => ({ at, jobPath: "acme/web/main", buildNumber: 4, reason: "FieldMissing", text: "The secret lacks a field of the reference." });

describe("the problems of the credentials", () => {
  it("counts a refusal only while it is the newest event", () => {
    expect(isRefused(createTenantSecret())).toBe(false);
    expect(isRefused(createTenantSecret({ lastRefusal: refusal(EARLY) }))).toBe(true);
    expect(isRefused(createTenantSecret({ lastRefusal: refusal(LATE), lastUse: { at: EARLY } }))).toBe(true);
    expect(isRefused(createTenantSecret({ lastRefusal: refusal(EARLY), lastUse: { at: LATE } }))).toBe(false);
  });

  it("puts the refused credentials first, then the bad references, and counts each one once", () => {
    const view = createTenantSecrets({
      credentials: [
        createTenantSecret({ id: "healthy" }),
        createTenantSecret({ id: "bad-reference", referenceValid: false }),
        createTenantSecret({ id: "both", referenceValid: false, lastRefusal: refusal(EARLY) }),
      ],
    });
    const groups = groupSecrets(view);
    expect(groups.problems.map((c) => c.id)).toEqual(["both", "bad-reference"]);
    expect(groups.healthy.map((c) => c.id)).toEqual(["healthy"]);
    expect(groups.count).toBe(2);
    expect(groups.summary).toBe("1 refused, 2 references not valid");
    expect(secretProblems(view, "acme").map((p) => [p.badge, p.subject])).toEqual([
      ["Refused", "both"], ["Reference not valid", "bad-reference"],
    ]);
  });

  it.each(["locked", "not_ready", "off", "no_answer"] as const)("blames no reference in the state %s, and keeps the refusal", (engine) => {
    const view = createTenantSecrets({
      engine,
      credentials: [
        createTenantSecret({ id: "unchecked", referenceValid: false }),
        createTenantSecret({ id: "refused", referenceValid: false, lastRefusal: refusal(EARLY) }),
      ],
    });
    const groups = groupSecrets(view);
    expect(groups.problems.map((c) => c.id)).toEqual(["refused"]);
    expect(groups.summary).toBe("1 refused");
    const rows = secretProblems(view, "acme");
    expect(rows).toHaveLength(groups.count);
    expect(rows.map((p) => p.badge)).not.toContain("Reference not valid");
  });

  it("gives each engine state its own text, and marks no problem for a cluster with no engine", () => {
    const states = ["ready", "locked", "not_ready", "off", "no_answer"] as const;
    expect(new Set(states.map((engine) => engineText({ engine, cluster: "member-b" }))).size).toBe(5);
    expect(states.filter(engineHasProblem)).toEqual(["locked", "not_ready", "no_answer"]);
    expect(states.filter((engine) => !credentialsKnown({ engine, credentials: [] }))).toEqual(["off", "no_answer"]);
  });
});

describe("the problems of the other parts", () => {
  it("names the job and the build of an event, and leaves out the job of the page", () => {
    expect(eventPlace(refusal(EARLY), "acme")).toBe("web/main #4");
    expect(eventPlace(refusal(EARLY), "acme", "acme/web/main")).toBe("#4");
    expect(eventPlace({ at: EARLY }, "acme")).toBe("");
  });

  it("reports only a tenant with no placement", () => {
    expect(placementProblems({ state: "placed", canOpenCell: false })).toEqual([]);
    expect(placementProblems({ state: "unplaced", reason: "ProfileNotFound", canOpenCell: false })[0].text).toContain("ProfileNotFound");
  });

  it("reports a task that waits for approval and a task that Varroa does not accept", () => {
    const waiting = createAgentTask({ name: "waiting" });
    waiting.status.lastRun!.state = "waiting_approval";
    const refused = createAgentTask({ name: "refused", acceptance: { accepted: false, reason: "OverLimit", message: "" } });
    expect(taskProblems([createAgentTask(), refused, waiting]).map((p) => [p.badge, p.subject])).toEqual([
      ["Waits for approval", "waiting"], ["Not accepted", "refused"],
    ]);
  });

  it("reports a lock wait only after some minutes", () => {
    const rows = [
      createFleetLock({ jobPath: "acme/holder" }),
      createFleetLock({ jobPath: "acme/waiter", state: "waiting", waitingSince: EARLY }),
    ];
    const start = Date.parse(EARLY);
    expect(lockProblems(rows, "acme", start + LOCK_WAIT_MS - 1)).toEqual([]);
    const [problem] = lockProblems(rows, "acme", start + LOCK_WAIT_MS);
    expect(problem.subject).toBe("waiter");
    expect(problem.text).toBe("A run waits for payments/smoke-lock. A run of holder holds it.");
  });

  it("reports a runner that is not connected", () => {
    const spec = { tenant: "acme", launcher: "ssh" as const, remoteFS: "/j" };
    expect(runnerProblems([
      { name: "up", spec, status: { connected: true } }, { name: "down", spec, status: { connected: false } },
    ]).map((p) => p.subject)).toEqual(["down"]);
  });
});
