import { describe, it, expect, vi } from "vitest";
import { render, screen, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { MemoryRouter } from "react-router-dom";
import { buildDeliveryNodes, DeliveryPipeline, isAsleep } from "./DeliveryPipeline";
import type { ControllerDetail } from "../hooks/useControllers";

function baseCtrl(overrides: Record<string, any> = {}): ControllerDetail {
  return {
    name: "my-ctrl",
    namespace: "my-ns",
    cluster: "core",
    phase: "Connected",
    endpoint: "https://builds.example.com",
    version: "2.555.3",
    jenkinsVersion: "2.555.3",
    jenkinsHealth: "healthy",
    miteConnected: true,
    miteVersion: "0.1.0",
    lastSeen: "2026-01-01T00:00:00Z",
    appliedBundleHash: "31ae2452abcdef",
    effectiveBundle: { name: "getting-started-bundle", namespace: "my-ns", builtIn: false },
    composedBundleRef: { name: "getting-started-bundle" },
    desiredStateHash: "1ada258a",
    lastApplyResult: {
      hash: "1ada258a",
      timestamp: "2026-01-01T00:00:00Z",
      succeeded: true,
      sections: [
        { name: "config", ok: true },
        { name: "rbac", ok: true },
        { name: "plugins", ok: true },
        { name: "items", ok: true },
      ],
    },
    observability: { summary: { totalJobs: 4, runningBuilds: 0 } },
    ...overrides,
  } as ControllerDetail;
}

function renderWithRouter(ui: ReactElement) {
  return render(<MemoryRouter>{ui}</MemoryRouter>);
}

const NOW = Date.parse("2026-07-17T14:25:00Z");

describe("buildDeliveryNodes", () => {
  it("connected-healthy: ok lamps, applied line, live jenkins, flow rails", () => {
    const model = buildDeliveryNodes(baseCtrl(), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const [jenkins, apply] = model.nodes;
    expect(apply.name).toBe("Apply");
    expect(apply.lamp).toBe("ok");
    expect(apply.line).toMatch(/^applied /);
    expect(apply.sub?.[0]).toEqual({ t: "getting-started-bundle", href: "/catalog/bundles/my-ns/getting-started-bundle?cluster=core" });
    expect(apply.checks?.every((c) => c.state === "ok")).toBe(true);
    expect(apply.badgePhase).toBeUndefined();

    expect(jenkins.name).toBe("Jenkins");
    expect(jenkins.lamp).toBe("live");
    expect(jenkins.line).toBe("2.555.3 · healthy");
    expect(jenkins.sub?.[0].t).toBe("mite 0.1.0 · heartbeat ");

    expect(model.rails).toEqual({ jenkinsToApply: "flow" });
  });

  it("apply-failed: bad lamp, failed chip, error text, off rail to jenkins", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        lastApplyResult: {
          hash: "1ada258a",
          timestamp: "2026-01-01T00:00:00Z",
          succeeded: false,
          sections: [
            { name: "config", ok: true },
            { name: "rbac", ok: false, error: "denied" },
          ],
        },
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const apply = model.nodes[1];
    expect(apply.lamp).toBe("bad");
    expect(apply.line).toBe("rbac rejected");
    expect(apply.error).toBe("denied");
    expect(apply.checks).toEqual([
      { label: "config", state: "ok" },
      { label: "rbac", state: "bad" },
    ]);
    expect(model.rails.jenkinsToApply).toBe("off");
    // jenkins is still live (previous config) → rail from apply is off
    expect(model.nodes[0].lamp).toBe("live");
  });

  it("hash mismatch + failed apply in automatic mode: checks show real ok/bad, not run", () => {
    // The lamp/line resolve to "rejected" (succeeded === false takes
    // precedence), so the in-flight "run" interpretation must not leak into
    // the per-section checks: they should mirror the real ok/bad outcome.
    const model = buildDeliveryNodes(
      baseCtrl({
        desiredStateHash: "8f31bc07",
        lastApplyResult: {
          hash: "1ada258a",
          timestamp: "2026-01-01T00:00:00Z",
          succeeded: false,
          sections: [
            { name: "config", ok: true },
            { name: "rbac", ok: false, error: "denied" },
          ],
        },
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const apply = model.nodes[1];
    // Still the rejected outcome up top (hash mismatch + failure).
    expect(apply.lamp).toBe("bad");
    expect(apply.line).toBe("rbac rejected");
    expect(apply.error).toBe("denied");
    // And the checks reflect each section, not the in-flight "run" state.
    expect(apply.checks).toEqual([
      { label: "config", state: "ok" },
      { label: "rbac", state: "bad" },
    ]);
    expect(apply.checks?.some((c) => c.state === "run")).toBe(false);
  });

  it("applying: warn lamp, busy rails, running checks", () => {
    const model = buildDeliveryNodes(
      baseCtrl({ desiredStateHash: "8f31bc07", lastApplyResult: { hash: "1ada258a", timestamp: "2026-01-01T00:00:00Z", succeeded: true, sections: [{ name: "config", ok: true }, { name: "rbac", ok: true }] } }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const apply = model.nodes[1];
    expect(apply.lamp).toBe("warn");
    expect(apply.line).toBe("applying new configuration…");
    expect(apply.checks?.every((c) => c.state === "run")).toBe(true);
    expect(model.rails).toEqual({ jenkinsToApply: "busy" });
  });

  it("hibernated short-circuits to the quiet model", () => {
    const model = buildDeliveryNodes(baseCtrl({ hibernated: true, phase: "Hibernated" }), NOW);
    expect(model.kind).toBe("quiet");
    if (model.kind === "quiet") {
      expect(model.powerLabel).toBe("Hibernated");
      expect(model.hash).toBe("1ada258a");
      expect(model.jobs).toBe(4);
    }
    expect(isAsleep(baseCtrl({ hibernated: true }))).toBe(true);
    expect(isAsleep(baseCtrl({ phase: "Hibernated" }))).toBe(true);
    expect(isAsleep(baseCtrl({ phase: "Stopped" }))).toBe(true);
    expect(isAsleep(baseCtrl())).toBe(false);
  });

  it("stopped quiet model uses the Stopped label", () => {
    const model = buildDeliveryNodes(baseCtrl({ powerState: "Stopped", phase: "Stopped" }), NOW);
    expect(model.kind).toBe("quiet");
    if (model.kind === "quiet") expect(model.powerLabel).toBe("Stopped");
  });

  it("waking Provisioning: Provisioning now, Running/Connected todo", () => {
    const model = buildDeliveryNodes(baseCtrl({ phase: "Provisioning", miteConnected: false }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.lamp).toBe("warn");
    expect(jenkins.steps).toEqual([
      { label: "Provisioning", state: "now" },
      { label: "Running", state: "todo" },
      { label: "Connected", state: "todo" },
    ]);
    expect(model.rails.jenkinsToApply).toBe("busy");
  });

  it("waking Running: Provisioning done, Running now, Connected todo", () => {
    const model = buildDeliveryNodes(baseCtrl({ phase: "Running", miteConnected: false }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.steps).toEqual([
      { label: "Provisioning", state: "done" },
      { label: "Running", state: "now" },
      { label: "Connected", state: "todo" },
    ]);
  });

  it("waking Pending: warn lamp, all steps not-done with Provisioning upcoming, and NOT 'mite disconnected'", () => {
    const model = buildDeliveryNodes(baseCtrl({ phase: "Pending", miteConnected: false }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    // Pending is an intentional wake phase — amber lamp, never the
    // unexpected-offline red lamp.
    expect(jenkins.lamp).toBe("warn");
    expect(jenkins.line).toBe("waking…");
    expect(jenkins.line).not.toBe("mite disconnected");
    // Nothing has started yet: all three steps are not-done, Provisioning is
    // the upcoming/current step.
    expect(jenkins.steps).toEqual([
      { label: "Provisioning", state: "now" },
      { label: "Running", state: "todo" },
      { label: "Connected", state: "todo" },
    ]);
    expect(jenkins.steps?.every((s) => s.state !== "done")).toBe(true);
    expect(model.rails.jenkinsToApply).toBe("busy");
  });

  it("rail priority: failed apply (upstream bad) breaks the rail to a waking jenkins (downstream warn) as 'off', not 'busy'", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        phase: "Provisioning",
        miteConnected: false,
        lastApplyResult: {
          hash: "1ada258a",
          timestamp: "2026-01-01T00:00:00Z",
          succeeded: false,
          sections: [{ name: "config", ok: true }, { name: "rbac", ok: false, error: "denied" }],
        },
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const [jenkins, apply] = model.nodes;
    expect(apply.lamp).toBe("bad");
    expect(jenkins.lamp).toBe("warn");
    // "off" wins over "busy" for EITHER end: a failed apply must break the
    // path to a waking jenkins as "off", not render a busy rail.
    expect(model.rails).toEqual({ jenkinsToApply: "off" });
  });

  it("stream lost in Running: bad lamp, mite unreachable line, not 'starting pod…'", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        phase: "Running",
        miteConnected: false,
        lastSeen: "2026-07-17T14:20:00Z",
        conditions: [{ type: "MiteConnected", status: "False", reason: "StreamLost", message: "mite my-ns/my-ctrl command stream lost" }],
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.lamp).toBe("bad");
    expect(jenkins.line).toBe("mite unreachable");
    expect(jenkins.sub?.[0].t).toBe("last heartbeat ");
    expect(jenkins.sub?.[1].t).toBe("5m ago");
    expect(jenkins.steps).toBeUndefined();
    expect(model.rails.jenkinsToApply).toBe("off");
  });

  it("boot failed: bad lamp, Jenkins exits during boot, Running step bad", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        phase: "Running",
        version: "2.588",
        conditions: [{ type: "JenkinsBootFailed", status: "True", reason: "JenkinsBootFailed", message: "cause\nstate" }],
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.lamp).toBe("bad");
    expect(jenkins.what).toBe("boot failed");
    expect(jenkins.line).toBe("Jenkins exits during boot");
    expect(jenkins.sub?.[0].t).toBe("2.588 · restarts with back-off");
    expect(jenkins.alert).toBe(true);
    expect(jenkins.steps).toEqual([
      { label: "Provisioning", state: "done" },
      { label: "Running", state: "bad" },
      { label: "Connected", state: "todo" },
    ]);
  });

  it("image pull failure is not a process exit", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        phase: "Running",
        version: "2.588",
        conditions: [{ type: "JenkinsBootFailed", status: "True", reason: "JenkinsBootFailed", message: "ErrImagePull: pull denied" }],
      }),
      NOW,
    );
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.line).toBe("Jenkins image could not be pulled");
    expect(jenkins.sub?.[0].t).toBe("2.588 · image pull failed");
  });

  it("restored stream in Running keeps the waking steps", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        phase: "Running",
        miteConnected: false,
        conditions: [{ type: "MiteConnected", status: "True", reason: "StreamRestored" }],
      }),
      NOW,
    );
    if (model.kind !== "pipeline") throw new Error("expected pipeline");
    expect(model.nodes[0].line).toBe("starting pod…");
  });

  it("unexpected-offline: bad lamp, mite disconnected line", () => {
    const model = buildDeliveryNodes(baseCtrl({ miteConnected: false, lastSeen: "2026-07-17T14:20:00Z" }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.lamp).toBe("bad");
    expect(jenkins.line).toBe("mite disconnected");
    expect(jenkins.sub?.[0].t).toBe("last heartbeat ");
    expect(jenkins.sub?.[1].t).toBe("5m ago");
    expect(model.rails.jenkinsToApply).toBe("off");
  });

  it("bundle line falls back through effectiveBundle → composedBundleRef → starter", () => {
    const viaRef = buildDeliveryNodes(baseCtrl({ effectiveBundle: undefined }), NOW);
    expect(viaRef.kind).toBe("pipeline");
    if (viaRef.kind === "pipeline") expect(viaRef.nodes[1].sub?.[0].t).toBe("getting-started-bundle");

    const starter = buildDeliveryNodes(baseCtrl({ effectiveBundle: undefined, composedBundleRef: undefined }), NOW);
    expect(starter.kind).toBe("pipeline");
    if (starter.kind === "pipeline") expect(starter.nodes[1].sub?.[0].t).toBe("varroa-starter");
  });

  it("apply sub-line renders 'manual' / 'idle' modes instead of 'automatic · every …'", () => {
    const manual = buildDeliveryNodes(
      baseCtrl({ reconciliationPolicy: { mode: "manual", interval: "30s" } }),
      NOW,
    );
    if (manual.kind !== "pipeline") return;
    expect(manual.nodes[1].sub?.[1].t).toBe(" · manual");

    const idle = buildDeliveryNodes(
      baseCtrl({ reconciliationPolicy: { mode: "idle", interval: "30s" } }),
      NOW,
    );
    if (idle.kind !== "pipeline") return;
    expect(idle.nodes[1].sub?.[1].t).toBe(" · idle");

    // automatic mode (and the default when mode is undefined) keeps the interval.
    const auto = buildDeliveryNodes(
      baseCtrl({ reconciliationPolicy: { mode: "automatic", interval: "5m" } }),
      NOW,
    );
    if (auto.kind !== "pipeline") return;
    expect(auto.nodes[1].sub?.[1].t).toBe(" · automatic · every 5m");

    const defaulted = buildDeliveryNodes(baseCtrl({ reconciliationPolicy: undefined }), NOW);
    if (defaulted.kind !== "pipeline") return;
    expect(defaulted.nodes[1].sub?.[1].t).toBe(" · automatic · every 30s");
  });

  it("manual mode with a hash mismatch is 'awaiting manual approval', not 'applying'", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        reconciliationPolicy: { mode: "manual", interval: "30s" },
        desiredStateHash: "8f31bc07",
        lastApplyResult: { hash: "1ada258a", timestamp: "2026-01-01T00:00:00Z", succeeded: true, sections: [{ name: "config", ok: true }, { name: "rbac", ok: true }] },
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const apply = model.nodes[1];
    expect(apply.lamp).toBe("warn");
    expect(apply.line).toBe("awaiting manual approval");
    // A parked (not in-flight) change must not render running checks.
    expect(apply.checks?.every((c) => c.state === "ok")).toBe(true);
  });

  it("manual mode with a hash mismatch still shows the rejection when the apply failed", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        reconciliationPolicy: { mode: "manual", interval: "30s" },
        desiredStateHash: "8f31bc07",
        lastApplyResult: { hash: "1ada258a", timestamp: "2026-01-01T00:00:00Z", succeeded: false, sections: [{ name: "config", ok: true }, { name: "rbac", ok: false, error: "denied" }] },
      }),
      NOW,
    );
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;

    const apply = model.nodes[1];
    expect(apply.lamp).toBe("bad");
    expect(apply.line).toBe("rbac rejected");
    expect(apply.error).toBe("denied");
    expect(model.rails.jenkinsToApply).toBe("off");
  });

  it("apply sub-line has no dangling ' · ' separator when there is no apply hash", () => {
    const model = buildDeliveryNodes(
      baseCtrl({
        desiredStateHash: undefined,
        lastApplyResult: { timestamp: "2026-01-01T00:00:00Z", succeeded: true, sections: [] },
      }),
      NOW,
    );
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].sub?.[1].t).toBe(" · automatic · every 30s");
  });

  it("apply sub-line leads with the bundle name and never shows the applied bundle hash", () => {
    const model = buildDeliveryNodes(baseCtrl({ appliedBundleHash: undefined }), NOW);
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].sub?.[0].t).toBe("getting-started-bundle");
    expect(model.nodes[1].sub?.some((s) => s.t.includes("31ae2452"))).toBe(false);
  });

  it("apply names the bundle as a link, and the badge shows only when the bundle is not Ready", () => {
    const ready = buildDeliveryNodes(baseCtrl(), NOW, { phase: "Ready" });
    if (ready.kind !== "pipeline") return;
    expect(ready.nodes[1].badgePhase).toBeUndefined();

    const drifted = buildDeliveryNodes(baseCtrl(), NOW, { phase: "Drifted" });
    if (drifted.kind !== "pipeline") return;
    expect(drifted.nodes[1].badgePhase).toBe("Drifted");
    expect(drifted.nodes[1].lamp).toBe("ok");
  });

  it("an Invalid bundle before any apply is bad and lists the first two errors", () => {
    const model = buildDeliveryNodes(
      baseCtrl({ lastApplyResult: undefined, desiredStateHash: undefined }),
      NOW,
      { phase: "Invalid", errors: ["e1", "e2", "e3"] },
    );
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].lamp).toBe("bad");
    expect(model.nodes[1].line).toBe("bundle Invalid");
    expect(model.nodes[1].error).toBe("e1; e2");
  });

  it("an Invalid bundle after an apply is warn with the last good apply age", () => {
    const model = buildDeliveryNodes(baseCtrl(), NOW, { phase: "Invalid", errors: ["e1"] });
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].lamp).toBe("warn");
    expect(model.nodes[1].line).toMatch(/^bundle Invalid · last good apply /);
  });

  it("a Pending bundle before any apply waits with bundle Pending", () => {
    const model = buildDeliveryNodes(baseCtrl({ lastApplyResult: undefined }), NOW, { phase: "Pending" });
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].lamp).toBe("wait");
    expect(model.nodes[1].line).toBe("bundle Pending");
  });

  it("apply waits for Jenkins while the mite is not connected", () => {
    const model = buildDeliveryNodes(baseCtrl({ lastApplyResult: undefined, miteConnected: false, phase: "Running" }), NOW);
    if (model.kind !== "pipeline") return;
    expect(model.nodes[1].line).toBe("not applied yet");
    expect(model.nodes[1].what).toBe("waits for Jenkins");
  });
});

describe("DeliveryPipeline", () => {
  it("renders Jenkins then Apply with one rail between them", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl()} />);
    expect(screen.getByTestId("delivery-pipeline")).toBeInTheDocument();
    expect(screen.queryByText("Bundle")).toBeNull();
    const nodes = Array.from(document.querySelectorAll("[data-node]")).map((n) => n.getAttribute("data-node"));
    expect(nodes).toEqual(["jenkins", "apply"]);
    expect(screen.getByTestId("rail-jenkins-apply")).toHaveAttribute("data-rail", "flow");
    expect(screen.queryByTestId("rail-apply-jenkins")).toBeNull();
  });

  it("apply names and links the bundle", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl()} />);
    const link = screen.getByRole("link", { name: "getting-started-bundle" });
    expect(link).toHaveAttribute("href", "/catalog/bundles/my-ns/getting-started-bundle?cluster=core");
  });

  it("the bundle badge shows only when the bundle is not Ready", () => {
    const { unmount } = renderWithRouter(<DeliveryPipeline ctrl={baseCtrl()} bundle={{ phase: "Ready" }} />);
    expect(screen.queryByText(/Ready/)).toBeNull();
    unmount();
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl()} bundle={{ phase: "Invalid", errors: ["bad key"] }} />);
    expect(screen.getByText("Invalid")).toBeInTheDocument();
  });

  it("Invalid bundle before any apply shows the errors on the Apply node", () => {
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({ lastApplyResult: undefined, desiredStateHash: undefined })}
        bundle={{ phase: "Invalid", errors: ["bad key"] }}
      />,
    );
    const apply = document.querySelector('[data-node="apply"]') as HTMLElement;
    expect(within(apply).getByText("bundle Invalid")).toBeInTheDocument();
    expect(within(apply).getByText("bad key")).toBeInTheDocument();
  });

  it("apply waits for Jenkins before the mite connects", () => {
    renderWithRouter(
      <DeliveryPipeline ctrl={baseCtrl({ lastApplyResult: undefined, miteConnected: false, phase: "Running" })} />,
    );
    const apply = document.querySelector('[data-node="apply"]') as HTMLElement;
    expect(within(apply).getByText("waits for Jenkins")).toBeInTheDocument();
  });

  it("an Invalid bundle with a good earlier apply offers no view-diff link", () => {
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({ desiredStateHash: "8f31bc07" })}
        bundle={{ phase: "Invalid", errors: ["bad key"] }}
        onFetchDiff={() => {}}
      />,
    );
    expect(screen.getByText("bad key")).toBeInTheDocument();
    expect(screen.queryByText("view diff")).toBeNull();
  });

  it("renders the jenkins version string from this component only", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl()} />);
    expect(screen.getByText("2.555.3 · healthy")).toBeInTheDocument();
  });

  it("renders the Apply sub-line without a dangling ' · ' separator when there is no apply hash", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl({ desiredStateHash: undefined, lastApplyResult: { timestamp: "2026-01-01T00:00:00Z", succeeded: true, sections: [] } })} />);
    const applyNode = document.querySelector('[data-node="apply"]') as HTMLElement;
    expect(applyNode).toBeTruthy();
    expect(within(applyNode).getByText("getting-started-bundle")).toBeInTheDocument();
    expect(within(applyNode).queryByText(/·\s*$/)).toBeNull();
  });

  it("manual mode with a hash mismatch renders 'awaiting manual approval', not 'applying new configuration…'", () => {
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({
          reconciliationPolicy: { mode: "manual", interval: "30s" },
          desiredStateHash: "8f31bc07",
          lastApplyResult: { hash: "1ada258a", timestamp: "2026-01-01T00:00:00Z", succeeded: true, sections: [{ name: "config", ok: true }, { name: "rbac", ok: true }] },
        })}
      />,
    );
    expect(screen.getByText("awaiting manual approval")).toBeInTheDocument();
    expect(screen.queryByText("applying new configuration…")).not.toBeInTheDocument();
  });

  it("shows failed apply chips and a working view-diff affordance", () => {
    const onFetchDiff = vi.fn();
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({
          lastApplyResult: { hash: "1ada258a", timestamp: "2026-01-01T00:00:00Z", succeeded: false, sections: [{ name: "rbac", ok: false, error: "denied" }] },
        })}
        onFetchDiff={onFetchDiff}
      />,
    );
    expect(screen.getByText(/✗ rbac/)).toBeInTheDocument();
    expect(screen.getByText("denied")).toBeInTheDocument();
    screen.getByRole("button", { name: /view diff/i }).click();
    expect(onFetchDiff).toHaveBeenCalled();
  });

  it("renders the quiet card instead of the pipeline when hibernated", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl({ hibernated: true, phase: "Hibernated" })} />);
    expect(screen.getByTestId("quiet-card")).toBeInTheDocument();
    expect(screen.getByText("Sleeping — scaled to zero")).toBeInTheDocument();
    expect(screen.queryByTestId("delivery-pipeline")).not.toBeInTheDocument();
    expect(screen.getByText(/config preserved at/)).toBeInTheDocument();
    expect(screen.getByText("1ada258a")).toBeInTheDocument();
  });

  it("renders Pending wake phase as an amber 'waking' state, never 'mite disconnected'", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl({ phase: "Pending", miteConnected: false })} />);
    expect(screen.getByText("waking…")).toBeInTheDocument();
    // The unexpected-offline copy must not appear during an intentional wake.
    expect(screen.queryByText("mite disconnected")).not.toBeInTheDocument();
    // Step ticker shows all three steps with Provisioning as the current step.
    const jenkinsNode = document.querySelector('[data-node="jenkins"]') as HTMLElement;
    expect(jenkinsNode).toBeTruthy();
    expect(within(jenkinsNode).getByText("Provisioning")).toBeInTheDocument();
    expect(within(jenkinsNode).getByText("Running")).toBeInTheDocument();
    expect(within(jenkinsNode).getByText("Connected")).toBeInTheDocument();
  });

  it("uses the powered-off copy when stopped", () => {
    renderWithRouter(<DeliveryPipeline ctrl={baseCtrl({ powerState: "Stopped", phase: "Stopped" })} />);
    expect(screen.getByText("Powered off")).toBeInTheDocument();
    expect(screen.getByText("Stopped — not serving. Power on to resume.")).toBeInTheDocument();
  });

  it("quiet card shows '— jobs' (not '0 jobs') when there is no observability data", () => {
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({ hibernated: true, phase: "Hibernated", observability: undefined })}
      />,
    );
    expect(screen.getByTestId("quiet-card")).toBeInTheDocument();
    expect(screen.getByText("— jobs")).toBeInTheDocument();
    expect(screen.queryByText("0 jobs")).not.toBeInTheDocument();
  });

  it("quiet card shows a real '0 jobs' when observability reports a zero total", () => {
    renderWithRouter(
      <DeliveryPipeline
        ctrl={baseCtrl({ hibernated: true, phase: "Hibernated", observability: { summary: { totalJobs: 0 } } })}
      />,
    );
    expect(screen.getByText("0 jobs")).toBeInTheDocument();
  });

  it("provisioning with an image pull names the image in the sub-line", () => {
    const model = buildDeliveryNodes(baseCtrl({
      phase: "Provisioning",
      miteConnected: false,
      provisioningStep: { step: "imagePull", message: "pulling image jenkins/jenkins:2.528 for container plugins-init" },
    }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.line).toBe("pulling image…");
    expect(jenkins.sub?.map((s) => s.t).join("")).toContain("jenkins/jenkins:2.528");
  });

  it("provisioning with a plugin download names the step", () => {
    const model = buildDeliveryNodes(baseCtrl({
      phase: "Provisioning",
      miteConnected: false,
      provisioningStep: { step: "pluginDownload", message: "container plugins-init downloads plugins" },
    }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    const jenkins = model.nodes[0];
    expect(jenkins.line).toBe("downloading plugins…");
    expect(jenkins.sub?.map((s) => s.t).join("")).toContain("plugins-init");
  });

  it("a provisioning step outside Provisioning is ignored", () => {
    const model = buildDeliveryNodes(baseCtrl({
      phase: "Running",
      miteConnected: false,
      provisioningStep: { step: "pluginDownload", message: "container plugins-init downloads plugins" },
    }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    expect(model.nodes[0].line).toBe("starting pod…");
  });

  it("provisioning without an image pull says starting pod", () => {
    const model = buildDeliveryNodes(baseCtrl({ phase: "Provisioning", miteConnected: false }), NOW);
    expect(model.kind).toBe("pipeline");
    if (model.kind !== "pipeline") return;
    expect(model.nodes[0].line).toBe("starting pod…");
  });
});
