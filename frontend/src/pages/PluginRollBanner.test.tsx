import fs from "fs";
import path from "path";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { PluginRollBanner } from "./PluginRollBanner";
import { approvePluginRoll } from "../api/client";
import { ApiError } from "../hooks/useApi";
import type { ControllerDetail } from "../hooks/useControllers";
import type { PluginRoll, PluginRollWait } from "../types";

vi.mock("../api/client", () => ({ approvePluginRoll: vi.fn() }));
vi.mock("../context/AuthContext", () => ({ useAuth: () => ({ permissions: { global: {}, scopes: [] } }) }));
const mockToast = vi.fn();
vi.mock("../components/Toast", () => ({ useToast: () => ({ toast: mockToast }) }));
const mockCanDo = vi.fn((..._args: unknown[]) => true);
vi.mock("../hooks/usePermissions", () => ({ canDoInNamespace: (...args: unknown[]) => mockCanDo(...args) }));

const PENDING = { targetChecksum: "aaa", since: "2026-12-25T10:00:00Z" };
const ROLL: PluginRoll = { wait: "approval", needsApproval: true, changes: ["+git:5.8", "-git:5.7"], since: PENDING.since };
const WAITS = { pendingPluginRoll: PENDING, pluginRoll: ROLL };
const RESTART = { wait: "approval" as const, detectedAt: "2026-12-25T10:00:00Z", desiredStateHash: "h", changes: ["config"] };

function ctrl(over: Partial<ControllerDetail>): ControllerDetail {
  return {
    cluster: "core", namespace: "my-ns", name: "my-ctrl", phase: "Connected", endpoint: "", version: "2.555.1",
    miteConnected: true, kind: "stateful", reconcileBlocked: { blocked: false }, ...over,
  } as ControllerDetail;
}

const client = new QueryClient();
const wrap = (over: Partial<ControllerDetail>) => (
  <QueryClientProvider client={client}><PluginRollBanner ctrl={ctrl(over)} /></QueryClientProvider>
);
const show = (over: Partial<ControllerDetail>) => render(wrap(over));
const approve = () => screen.queryByRole("button", { name: "Approve plugin roll" });

beforeEach(() => {
  vi.mocked(approvePluginRoll).mockReset();
  mockToast.mockReset();
  mockCanDo.mockReset().mockReturnValue(true);
});

describe("PluginRollBanner", () => {
  it("shows nothing when no roll is due", () => {
    show({});
    expect(screen.queryByTestId("plugin-roll-banner")).not.toBeInTheDocument();
  });

  it("shows the changed lines and the cause of a roll that waits for an approval", () => {
    show(WAITS);
    expect(screen.getByText("Plugin changes detected")).toBeInTheDocument();
    expect(screen.getByText(/Changed: \+git:5\.8, -git:5\.7/)).toBeInTheDocument();
    expect(screen.getByText("The roll waits for an approval.")).toBeInTheDocument();
    expect(mockCanDo).toHaveBeenCalledWith(expect.anything(), "my-ns", "controllers", "approve-restart");
  });

  it("sends the approval only after the confirm step and reads the controller again", async () => {
    const user = userEvent.setup();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    vi.mocked(approvePluginRoll).mockResolvedValueOnce({ status: "approved", action: "plugin-roll" });
    show(WAITS);

    await user.click(approve()!);
    expect(approvePluginRoll).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Yes, approve" }));

    expect(approvePluginRoll).toHaveBeenCalledWith("core", "my-ns", "my-ctrl", "aaa");
    await waitFor(() => expect(mockToast).toHaveBeenCalledWith("Plugin roll approved"));
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["controller", "core", "my-ns", "my-ctrl"] });
    invalidate.mockRestore();
  });

  it.each([
    [409, "no plugin roll is pending"],
    [403, "forbidden"],
  ])("shows the %i refusal of the server and reads the controller again", async (status, text) => {
    const user = userEvent.setup();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    vi.mocked(approvePluginRoll).mockRejectedValueOnce(new ApiError(status, "refused", { error: text }));
    show(WAITS);

    await user.click(approve()!);
    await user.click(screen.getByRole("button", { name: "Yes, approve" }));

    await waitFor(() => expect(mockToast).toHaveBeenCalledWith(`Plugin roll approval failed: ${text}`));
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["controller", "core", "my-ns", "my-ctrl"] });
    invalidate.mockRestore();
  });

  it("drops the open confirm step when the pending roll changes", async () => {
    const user = userEvent.setup();
    const { rerender } = show(WAITS);
    await user.click(approve()!);
    rerender(wrap({
      pendingPluginRoll: { ...PENDING, targetChecksum: "bbb" }, pluginRoll: { ...ROLL, changes: ["+git:5.9", "-git:5.7"] },
    }));

    expect(screen.queryByRole("button", { name: "Yes, approve" })).not.toBeInTheDocument();
    expect(screen.getByText(/\+git:5\.9/)).toBeInTheDocument();
    expect(approve()).toBeInTheDocument();
  });

  it("shows the banner and no control without the right", () => {
    mockCanDo.mockReturnValue(false);
    show(WAITS);
    expect(screen.getByText("The roll waits for an approval.")).toBeInTheDocument();
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });

  it("names the start of a sleeping controller as the next step", () => {
    show({ ...WAITS, phase: "Stopped", powerState: "Stopped" });
    expect(screen.getByText("Start the controller before you approve the change.")).toBeInTheDocument();
    expect(approve()).not.toBeInTheDocument();
  });

  it.each<[PluginRollWait, string]>([
    ["pause", "The roll waits until the rollout of the bundle resumes."],
    ["wave", "The roll waits for the earlier rollout waves: ns/canary."],
    ["gate", "The roll waits until the rollout gates can be read."],
    ["version", "The roll waits until the Jenkins version is accepted."],
    ["conflict", "The roll waits until the plugin lock conflict is fixed."],
    ["bundle", "The roll waits until the bundle resolves. The Diagnostics tab names the cause."],
    ["updateCenter", "The roll waits until the update center serves the plugins."],
    ["blocked", "The roll waits until the reconcile block ends."],
    ["connect", "The roll waits until the mite connects."],
  ])("names the cause of the wait %s and shows no control", (wait, text) => {
    const rollout = { blocked: true, waitingOn: ["ns/canary"] };
    const automatic = show({ rollout, pluginRoll: { ...ROLL, wait, needsApproval: false } });
    expect(screen.getByText("Plugin changes detected")).toBeInTheDocument();
    expect(screen.getByText(text)).toBeInTheDocument();
    expect(approve()).not.toBeInTheDocument();
    automatic.unmount();

    show({ rollout, pluginRoll: { ...ROLL, wait } });
    expect(screen.getByText(`${text} Then it needs an approval.`)).toBeInTheDocument();
    expect(approve()).not.toBeInTheDocument();
  });

  it("shows a roll that runs with no control", () => {
    show({ pendingPluginRoll: PENDING, pluginRoll: { ...ROLL, wait: "none", needsApproval: false } });
    expect(screen.getByText("Plugin roll in progress")).toBeInTheDocument();
    expect(screen.getByText(/Changed: \+git:5\.8, -git:5\.7$/)).toBeInTheDocument();
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });

  it("names the plugin roll as the next approval after a cell refused the configuration", () => {
    show({
      kind: "cell", ...WAITS, pendingRestart: RESTART,
      lastApplyResult: { hash: "h", timestamp: "", succeeded: false, sections: [{ name: "config", ok: false }] },
    });
    expect(screen.getByText("Jenkins refused the configuration change. If a plugin is missing, approve the plugin roll next.")).toBeInTheDocument();
  });

  it("names no line for a cell whose operator records only that the list changed", () => {
    show({ kind: "cell", pluginRoll: { ...ROLL, changes: undefined } });
    expect(screen.getByText(/The plugin list changed$/)).toBeInTheDocument();
  });

  it("folds a long list", () => {
    show({ pluginRoll: { ...ROLL, changes: Array.from({ length: 9 }, (_, i) => `+p${i}:1`) } });
    expect(screen.getByText(/9 changed plugin lines/).closest("details")).not.toHaveAttribute("open");
  });

  it.each<[string, Partial<ControllerDetail>, RegExp]>([
    ["the plugin roll for a new version", {}, /^Approve the plugin roll first\./],
    ["the configuration for a removed plugin", { pluginRoll: { ...ROLL, changes: ["-sonar:2.17"] } }, /^The roll removes a plugin\..*approve that change first\.$/],
    ["the plugin roll for both changes on a cell", { kind: "cell" }, /^Approve the plugin roll to apply both changes\./],
  ])("names the first approval when both changes wait: %s", (_name, over, text) => {
    const alone = show({ ...WAITS, ...over });
    expect(screen.queryByText(text)).not.toBeInTheDocument();
    alone.unmount();
    show({ ...WAITS, pendingRestart: RESTART, ...over });
    expect(screen.getByText(text)).toBeInTheDocument();
    expect(approve()).toBeInTheDocument();
  });

  it("names no order while no approval acts on the configuration change", () => {
    show({ ...WAITS, pendingRestart: { ...RESTART, wait: "connect" } });
    expect(approve()).toBeInTheDocument();
    expect(screen.queryByText(/^Approve the plugin roll first\./)).not.toBeInTheDocument();
  });

  it("wraps the control below the text on a phone, and a long plugin line wraps", () => {
    const css = fs.readFileSync(path.join(__dirname, "ControllerDetail.module.css"), "utf-8");
    const phone = css.slice(css.indexOf("@media (max-width: 639.98px)"));
    expect(phone).toMatch(/^[^}]*\.pendingBanner \{ flex-wrap: wrap; \}\s*\.pendingActions \{ flex-basis: 100%;/);
    expect(css).toMatch(/\.pendingMeta \{[^}]*overflow-wrap: anywhere;/);
  });
});
