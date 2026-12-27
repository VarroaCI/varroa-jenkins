import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClientProvider } from "@tanstack/react-query";
import { createTestQueryClient } from "../test/render-utils";
import Agents from "./Agents";

const mockList = vi.fn();
const mockPut = vi.fn();
const mockCanToggle = vi.fn();
const mockListTasks = vi.fn();
const mockFeatures = vi.fn();
vi.mock("../api/client", () => ({
  listAgents: (...a: unknown[]) => mockList(...a),
  putAgentUnattended: (...a: unknown[]) => mockPut(...a),
  listAllAgentTasks: (...a: unknown[]) => mockListTasks(...a),
}));
vi.mock("../context/FeaturesContext", () => ({ useFeatures: () => mockFeatures() }));
vi.mock("../hooks/usePermissions", () => ({
  usePermissions: () => ({ data: undefined }),
  canDoGlobal: (...a: unknown[]) => mockCanToggle(...a),
}));

function renderAgents(route = "/agents") {
  return render(
    <MemoryRouter initialEntries={[route]}>
      <QueryClientProvider client={createTestQueryClient()}>
        <Agents />
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

const item = {
  namespace: "varroa-system", name: "ta-one", tenant: "acme", cluster: "core", enabled: true,
  paused: null, sessionsToday: 3, spendToday: 12, failedToday: 1, conditions: [],
  unattendedRequested: ["restart_run"], unattendedGranted: [],
};

beforeEach(() => {
  mockList.mockReset();
  mockPut.mockReset();
  mockCanToggle.mockReset();
  mockListTasks.mockReset();
  mockListTasks.mockResolvedValue({ items: [] });
  mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
  mockList.mockResolvedValue({ items: [item] });
  mockPut.mockResolvedValue({ namespace: "varroa-system", name: "ta-one", enabled: true, unattendedGranted: ["restart_run"] });
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe("Agents", () => {
  it("hides the unattended toggle without the tenantagents:unattended grant", async () => {
    mockCanToggle.mockReturnValue(false);
    renderAgents();
    expect(await screen.findByText("varroa-system/ta-one")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Grant" })).not.toBeInTheDocument();
  });

  it("asks before it grants, and does nothing when the operator declines", async () => {
    mockCanToggle.mockReturnValue(true);
    vi.spyOn(window, "confirm").mockReturnValue(false);
    renderAgents();
    fireEvent.click(await screen.findByRole("button", { name: "Grant" }));
    expect(window.confirm).toHaveBeenCalled();
    expect(mockPut).not.toHaveBeenCalled();
  });

  it("grants after the operator confirms", async () => {
    mockCanToggle.mockReturnValue(true);
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderAgents();
    fireEvent.click(await screen.findByRole("button", { name: "Grant" }));
    await waitFor(() => expect(mockPut).toHaveBeenCalledWith("varroa-system", "ta-one", true));
  });
});

describe("Agents tabs", () => {
  it("shows no tab and reads no task with the feature off, also at the address of the tab", async () => {
    renderAgents("/agents?tab=tasks");
    expect(await screen.findByText("varroa-system/ta-one")).toBeInTheDocument();
    expect(screen.queryByRole("tab")).not.toBeInTheDocument();
    expect(screen.queryByText("Tasks")).not.toBeInTheDocument();
    expect(mockListTasks).not.toHaveBeenCalled();
  });

  it("opens the Tasks tab with the feature on", async () => {
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    renderAgents();
    expect(await screen.findByText("varroa-system/ta-one")).toBeInTheDocument();
    expect(mockListTasks).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("tab", { name: "Tasks" }));
    expect(await screen.findByText("No agent tasks yet.")).toBeInTheDocument();
    expect(screen.queryByText("varroa-system/ta-one")).not.toBeInTheDocument();
  });
});

describe("Agents scroll wrapper", () => {
  it("wraps the table in the scroll wrapper", async () => {
    mockCanToggle.mockReturnValue(false);
    renderAgents();
    const table = await screen.findByRole("table");
    expect(table.parentElement?.className).toMatch(/tableScroll/);
  });
});
