// These tests render the page below the real FeaturesProvider. The tests of
// AssistantAdmin.test.tsx set the features directly, so they do not prove that
// the answer of GET /features reaches the page.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen } from "@testing-library/react";
import * as client from "../api/client";
import { FeaturesProvider } from "../context/FeaturesContext";
import { createAssistantConfig, createAssistantSettings } from "../test/assistantFactories";
import { renderWithProviders } from "../test/render-utils";
import { AssistantAdmin } from "./AssistantAdmin";

vi.mock("../api/client", async (orig) => {
  const actual = await orig<typeof import("../api/client")>();
  return {
    ...actual,
    getFeatures: vi.fn(),
    getAssistantSettings: vi.fn(),
    getAssistantConfig: vi.fn(),
    listAssistantApprovals: vi.fn(async () => ({ items: [], nextCursor: null })),
  };
});

const perms = { global: { "*": { "*": true } }, scopes: [] };

describe("AssistantAdmin below FeaturesProvider", () => {
  beforeEach(() => {
    const base = createAssistantConfig();
    const engineRef = { engine: "main", role: "varroa-models", path: "secret/models/smoke", field: "key" };
    vi.mocked(client.getAssistantSettings).mockResolvedValue(createAssistantSettings());
    vi.mocked(client.getAssistantConfig).mockResolvedValue(createAssistantConfig({
      spec: { ...base.spec, providers: [{ ...base.spec.providers[0], auth: "apiKey", engineRef }] },
      status: { providers: [{ name: "smoke", keySet: false }] },
    }));
  });

  it("names the secrets engine as the source of a key when GET /features has it on", async () => {
    vi.mocked(client.getFeatures).mockResolvedValue({ agentTasks: false, secretsEngine: true });
    renderWithProviders(<FeaturesProvider><AssistantAdmin /></FeaturesProvider>, { permissions: perms, route: "/administration/assistant" });
    expect(await screen.findByRole("cell", { name: "secrets engine" })).toBeInTheDocument();
    expect(screen.queryByRole("cell", { name: "not set" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Provider keys" })).toBeInTheDocument();
    expect(screen.getByText(/The key comes from the secrets engine main, with the role varroa-models\./)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Edit smoke" }));
    expect(screen.getByLabelText("Auth")).toBeDisabled();
    expect(screen.getByText("The key comes from the secrets engine, so the auth stays apiKey.")).toBeInTheDocument();
  });
});
