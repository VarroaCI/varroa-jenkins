import { beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClientProvider } from "@tanstack/react-query";
import { createTestQueryClient } from "../test/render-utils";
import { FeatureRoute } from "../components/FeatureRoute";
import { FEATURES_OFF, FeaturesProvider, useFeatures } from "./FeaturesContext";

vi.mock("../api/client", () => ({ getFeatures: vi.fn() }));

import { getFeatures } from "../api/client";

const ALL_OFF = { agentTasks: false, secretsEngine: false };

/** seen gives the features that a component below the provider reads. */
function seen(): unknown {
  return JSON.parse(screen.getByTestId("features").textContent ?? "null");
}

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
  expect(seen()).toEqual(ALL_OFF);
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
    expect(seen()).toEqual(ALL_OFF);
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
    vi.mocked(getFeatures).mockResolvedValue(FEATURES_OFF);
    const { queryClient } = renderProbe();
    await waitFor(() => expect(queryClient.getQueryState(["features"])?.status).toBe("success"));
    expectOff();
  });

  it("turns the feature on after the answer, and reads one time", async () => {
    vi.mocked(getFeatures).mockResolvedValue({ agentTasks: true, secretsEngine: false });
    const { ui, rerender } = renderProbe();
    expect(await screen.findByText("task page")).toBeInTheDocument();
    expect(seen()).toEqual({ agentTasks: true, secretsEngine: false });
    expect(screen.queryByRole("heading", { name: "Not found" })).toBeNull();
    rerender(ui);
    expect(getFeatures).toHaveBeenCalledTimes(1);
  });

  it.each([
    { agentTasks: false, secretsEngine: true },
    { agentTasks: true, secretsEngine: false },
  ])("gives each feature of the answer %o", async (answer) => {
    vi.mocked(getFeatures).mockResolvedValue(answer);
    renderProbe();
    await waitFor(() => expect(seen()).toEqual(answer));
  });

  // This is an accepted behavior. With each feature off after a short fault, an open
  // page of a feature becomes the not-found page.
  it("keeps the last answer when a later read fails", async () => {
    const answer = { agentTasks: true, secretsEngine: true };
    vi.mocked(getFeatures).mockResolvedValueOnce(answer).mockRejectedValue(new Error("no answer"));
    const { queryClient } = renderProbe();
    expect(await screen.findByText("task page")).toBeInTheDocument();
    await act(() => queryClient.invalidateQueries());
    await waitFor(() => expect(queryClient.getQueryState(["features"])?.status).toBe("error"));
    expect(getFeatures).toHaveBeenCalledTimes(2);
    expect(seen()).toEqual(answer);
    expect(screen.getByText("task page")).toBeInTheDocument();
  });

  it("answers off outside a provider", () => {
    render(<Probe />);
    expect(seen()).toEqual(ALL_OFF);
  });
});
