import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, fireEvent, waitFor } from "@testing-library/react";
import { renderWithProviders } from "../test/render-utils";
import { CatalogWebhookDialog } from "./CatalogWebhookDialog";

const mockRead = vi.fn();
vi.mock("../api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/client")>()),
  getCatalogSourceWebhook: (...args: unknown[]) => mockRead(...args),
}));

const ready = { enabled: true, ready: true, path: "/hibernation/tok/clusters/core/ns/tenant-a/catalogsources/src", secretName: "src-catalog-webhook", secretKey: "secret" };
const show = () => renderWithProviders(<CatalogWebhookDialog cluster="core" namespace="tenant-a" name="src" onClose={() => {}} />);

describe("CatalogWebhookDialog", () => {
  beforeEach(() => mockRead.mockReset());
  it("joins the path to the window origin and copies the address", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    mockRead.mockResolvedValue(ready);
    show();
    const want = window.location.origin + ready.path;
    expect(await screen.findByLabelText("Webhook URL")).toHaveValue(want);
    expect(screen.getByText(/kubectl get secret -n tenant-a src-catalog-webhook/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Copy URL" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(want));
  });
  it("shows no address before the operator makes the Secret", async () => {
    mockRead.mockResolvedValue({ enabled: true, ready: false, secretName: "src-catalog-webhook", secretKey: "secret" });
    show();
    expect(await screen.findByText(/not ready/)).toBeInTheDocument();
    expect(screen.queryByLabelText("Webhook URL")).toBeNull();
  });
});
