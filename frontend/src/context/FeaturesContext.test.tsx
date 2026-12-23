import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClientProvider } from "@tanstack/react-query";
import { createTestQueryClient } from "../test/render-utils";
import { FeatureRoute } from "../components/FeatureRoute";
import { FeaturesProvider, useFeatures } from "./FeaturesContext";

vi.mock("../api/client", () => ({ getFeatures: vi.fn() }));

import { getFeatures } from "../api/client";

function Probe() {
  return <p data-testid="features">{JSON.stringify(useFeatures())}</p>;
}

function renderProbe() {
  const queryClient = createTestQueryClient();
  const ui = (
    <MemoryRouter initialEntries={["/pipelines/tenant-a/tasks"]}>
      <QueryClientProvider client={queryClient}>
        <FeaturesProvider>
          <Probe />
          <FeatureRoute feature="agentTasks"><p>task page</p></FeatureRoute>
        </FeaturesProvider>
      </QueryClientProvider>
    </MemoryRouter>
  );
  return { queryClient, ui, ...render(ui) };
}

function expectOff() {
  expect(screen.getByTestId("features").textContent).toBe('{"agentTasks":false}');
  expect(screen.getByRole("heading", { name: "Not found" })).toBeInTheDocument();
  expect(screen.queryByText("task page")).toBeNull();
}

describe("FeaturesProvider", () => {
  beforeEach(() => {
    vi.mocked(getFeatures).mockReset();
  });

  it("treats each feature as off while the read is pending, and a route shows a loading state", () => {
    vi.mocked(getFeatures).mockReturnValue(new Promise(() => {}));
    renderProbe();
    expect(screen.getByTestId("features").textContent).toBe('{"agentTasks":false}');
    expect(screen.getByRole("status").textContent).toBe("Loading…");
    expect(screen.queryByRole("heading", { name: "Not found" })).toBeNull();
    expect(screen.queryByText("task page")).toBeNull();
  });

  it("treats each feature as off when the read fails", async () => {
    vi.mocked(getFeatures).mockRejectedValue(new Error("no answer"));
    const { queryClient } = renderProbe();
    await waitFor(() => expect(queryClient.getQueryState(["features"])?.status).toBe("error"));
    expectOff();
  });

  it("shows the not-found page on a route of a feature that is off", async () => {
    vi.mocked(getFeatures).mockResolvedValue({ agentTasks: false });
    const { queryClient } = renderProbe();
    await waitFor(() => expect(queryClient.getQueryState(["features"])?.status).toBe("success"));
    expectOff();
  });

  it("turns the feature on after the answer, and reads one time", async () => {
    vi.mocked(getFeatures).mockResolvedValue({ agentTasks: true });
    const { ui, rerender } = renderProbe();
    expect(await screen.findByText("task page")).toBeInTheDocument();
    expect(screen.getByTestId("features").textContent).toBe('{"agentTasks":true}');
    expect(screen.queryByRole("heading", { name: "Not found" })).toBeNull();
    rerender(ui);
    expect(getFeatures).toHaveBeenCalledTimes(1);
  });

  it("answers off outside a provider", () => {
    render(<Probe />);
    expect(screen.getByTestId("features").textContent).toBe('{"agentTasks":false}');
  });
});
