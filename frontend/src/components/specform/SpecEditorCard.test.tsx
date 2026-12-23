import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, fireEvent, waitFor, act, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ToastProvider } from "../Toast";
import fixture from "../../api/__fixtures__/openapi.json";

// CodeMirror requires browser APIs not available in jsdom — mock it exactly
// like YamlTierEditor.test.tsx does, but capture the doc-change listener so a
// test can simulate typing into a YAML tier (the real EditorView is replaced).
// EditorState.create also records the doc it was handed, so a test can assert
// what a freshly-mounted tier was seeded with (e.g. after a save rebase).
let yamlChangeListener: ((u: {
  docChanged: boolean;
  state: { doc: { toString(): string } };
}) => void) | null = null;
let mountedYamlDoc = "";
vi.mock("@codemirror/state", () => ({
  EditorState: {
    create: vi.fn((cfg: { doc?: string }) => {
      mountedYamlDoc = cfg?.doc ?? "";
      return {};
    }),
    Compartment: vi.fn(),
  },
}));
vi.mock("@codemirror/view", () => ({
  EditorView: Object.assign(
    class MockEditorView {
      constructor() {
        return { destroy: vi.fn(), dispatch: vi.fn(), state: { doc: { toString: () => "" } } };
      }
    },
    {
      updateListener: {
        of: (fn: (u: {
          docChanged: boolean;
          state: { doc: { toString(): string } };
        }) => void) => {
          yamlChangeListener = fn;
          return [];
        },
      },
      theme: vi.fn(() => []),
      baseTheme: vi.fn(() => []),
    },
  ),
  keymap: Object.assign(vi.fn(() => []), { of: vi.fn(() => []) }),
  lineNumbers: vi.fn(() => []),
}));
vi.mock("@codemirror/lang-yaml", () => ({ yaml: vi.fn(() => []), yamlLanguage: {} }));
vi.mock("@codemirror/lint", () => ({ linter: vi.fn(() => vi.fn()), Diagnostic: {} }));
vi.mock("@codemirror/commands", () => ({ defaultKeymap: [] }));

// useOpenAPISchema drives both SpecEditorCard's own schema lookup (for the
// podOverrides YAML tier) and the inner ControllerSpecForm's Tier-1 schema —
// return the fixture synchronously for both.
vi.mock("../../api/openapiSchema", async () => {
  const actual = await vi.importActual<typeof import("../../api/openapiSchema")>("../../api/openapiSchema");
  return {
    useOpenAPISchema: () => ({ data: fixture, isLoading: false, error: null }),
    getControllerSpecSchema: actual.getControllerSpecSchema,
    getPodOverridesSchema: actual.getPodOverridesSchema,
  };
});

// Real YAML parsing everywhere, except for a sentinel token that lets a test
// simulate an unparseable tier without typing into the CodeMirror mock.
vi.mock("yaml", async (importOriginal) => {
  const actual = await importOriginal<typeof import("yaml")>();
  return {
    ...actual,
    stringify: actual.stringify,
    parse: (text: string, ...rest: unknown[]) => {
      if (typeof text === "string" && text.includes("__INVALID__")) {
        throw new Error("bad indentation");
      }
      return (actual.parse as (...a: unknown[]) => unknown)(text, ...rest);
    },
  };
});

const mockUpdateController = vi.fn();
const mockPreviewControllerOverlay = vi.fn();
vi.mock("../../api/client", async () => {
  const actual = await vi.importActual<typeof import("../../api/client")>("../../api/client");
  return {
    BFF_BASE: actual.BFF_BASE,
    updateController: (...args: unknown[]) => mockUpdateController(...args),
    previewControllerOverlay: (...args: unknown[]) => mockPreviewControllerOverlay(...args),
    ControllerConflictError: actual.ControllerConflictError,
  };
});

import SpecEditorCard from "./SpecEditorCard";
import { ControllerConflictError } from "../../api/client";
import { ApiError } from "../../hooks/useApi";
import type { ControllerSpec, PreviewResponse } from "../../types";

type CardProps = React.ComponentProps<typeof SpecEditorCard>;

// Render the card with a query client + toast provider, and expose a `rerender`
// that swaps props while keeping the same component instance — this is how a
// test simulates a background refetch (a new `spec` object) or an identity
// change.
function renderCard(props: Partial<CardProps> = {}) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const base: CardProps = { cluster: "core", ns: "team-a", name: "ci", canUpdate: true };
  const view = render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <SpecEditorCard {...base} {...props} />
      </ToastProvider>
    </QueryClientProvider>,
  );
  return {
    ...view,
    qc,
    rerender: (next: Partial<CardProps>) =>
      view.rerender(
        <QueryClientProvider client={qc}>
          <ToastProvider>
            <SpecEditorCard {...base} {...next} />
          </ToastProvider>
        </QueryClientProvider>,
      ),
  };
}

// Simulate typing into whichever YAML tier is currently mounted (CodeMirror is
// mocked, so this drives its captured doc-change listener straight to the
// tier's onChange).
function typeYaml(text: string) {
  act(() => {
    yamlChangeListener?.({ docChanged: true, state: { doc: { toString: () => text } } });
  });
}

// The doc a freshly-mounted YAML tier was seeded with (via EditorState.create)
// — used to assert what a tier's text is after a rebase remounts it.
function yamlMountedDoc(): string {
  return mountedYamlDoc;
}

function classNameInput(): HTMLInputElement {
  // className's field label is the curated ui:title "Controller class".
  return screen.getByLabelText(/controller class/i) as HTMLInputElement;
}

// Create a `resources.limits.<key>` row via the map editor's Add control and
// rename it to `key` (the key input commits on blur). Used by both the gate
// tests and the section-7 patch tests.
async function addMapRow(key: string): Promise<void> {
  const limitsField = screen.getByText("Limits").closest(".rjsf-field") as HTMLElement;
  fireEvent.click(within(limitsField).getByRole("button", { name: "+ Add" }));
  await waitFor(() =>
    expect(document.getElementById("root_resources_limits_newKey-key")).not.toBeNull(),
  );
  const newKey = document.getElementById("root_resources_limits_newKey-key") as HTMLInputElement;
  fireEvent.change(newKey, { target: { value: key } });
  fireEvent.blur(newKey);
  await waitFor(() =>
    expect(document.getElementById(`root_resources_limits_${key}`)).not.toBeNull(),
  );
}

async function setMapValue(key: string, value: string): Promise<void> {
  const input = document.getElementById(`root_resources_limits_${key}`) as HTMLInputElement;
  fireEvent.change(input, { target: { value } });
}

beforeEach(() => {
  yamlChangeListener = null;
  mountedYamlDoc = "";
  mockUpdateController.mockReset();
  mockUpdateController.mockResolvedValue({});
  mockPreviewControllerOverlay.mockReset();
  mockPreviewControllerOverlay.mockResolvedValue({ merged: {}, diff: {}, warnings: [], baselineUsed: "live", resources: {} });
});

describe("SpecEditorCard tabs", () => {
  it("renders Form, Pod overrides and Resource overlay tabs only", () => {
    renderCard();
    expect(screen.getByText("Form")).toBeInTheDocument();
    expect(screen.getByText("Pod overrides")).toBeInTheDocument();
    expect(screen.getByText("Resource overlay")).toBeInTheDocument();
    expect(screen.queryByText("Mite sidecar (YAML)")).not.toBeInTheDocument();
    expect(screen.queryByText("Ingress (YAML)")).not.toBeInTheDocument();
  });
});

describe("SpecEditorCard hydration", () => {
  it("renders the controller's stored curated values (hydration actually happened)", async () => {
    renderCard({
      spec: {
        className: "my-class",
        persistence: { size: "20Gi" },
        backupSpec: { enabled: true, retentionDays: 7, schedule: "0 1 * * *" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("my-class"));
    expect(classNameInput().value).toBe("my-class");
  });

  it("an untouched save sends nothing for any tier, ingressSpec and miteSpec included", async () => {
    renderCard({
      spec: {
        className: "a",
        podOverrides: { jvmOpts: "-Xmx1g" },
        ingressSpec: { host: "ci.example.com" },
        miteSpec: { image: "mite:1.2" },
        resourceOverlay: { statefulSet: "spec:\n  replicas: 2\n" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    // No tier was edited → the whole editor is pristine.
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).not.toHaveBeenCalled());
  });

  it("renders hydrated map rows that arrive after mount via a props update (Part 1 regression)", async () => {
    // The card ALWAYS mounts the form with {} and hydrates it in a useEffect,
    // so the map rows arrive via a later props update, not at mount. RJSF's
    // ObjectField seeds its additional-property row order once at mount and
    // never re-syncs it; without the formHydrationKey remount these rows would
    // be invisible — the feature did not work. This is the probe: value at
    // mount renders, value arriving after mount must too.
    renderCard({
      spec: {
        className: "a",
        resources: { limits: { cpu: "500m", memory: "1Gi" } },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Key inputs for the hydrated rows are present and carry the keys…
    const cpuKey = document.getElementById(
      "root_resources_limits_cpu-key",
    ) as HTMLInputElement | null;
    const memoryKey = document.getElementById(
      "root_resources_limits_memory-key",
    ) as HTMLInputElement | null;
    expect(cpuKey).not.toBeNull();
    expect(memoryKey).not.toBeNull();
    expect(cpuKey?.value).toBe("cpu");
    expect(memoryKey?.value).toBe("memory");
    // …and the value widgets render the stored quantities.
    expect(screen.getByDisplayValue("500m")).toBeInTheDocument();
    expect(screen.getByDisplayValue("1Gi")).toBeInTheDocument();
  });

  it("does not remount the curated form on a keystroke (focus retained while typing)", async () => {
    // The remount key must change ONLY on hydration. Keying the form on the
    // draft itself (or any keystroke-derived value) would remount on every
    // change and drop focus while the user types.
    renderCard({ spec: { className: "a", resources: { limits: { cpu: "500m" } } } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    const firstNode = classNameInput();
    fireEvent.change(firstNode, { target: { value: "ab" } });
    // The very same DOM node is still mounted — the keystroke did not remount
    // the form (only hydration bumps the key).
    expect(classNameInput()).toBe(firstNode);
  });

  it("does not remount the curated form when a refetch leaves its hydrated value identical", async () => {
    // A focused-but-untyped field is still a PRISTINE tier, so a background
    // refetch re-hydrates it. When the hydrated value is deep-equal to the
    // current draft (only a YAML tier moved), a remount would drop focus for
    // no reason — the remount key must NOT bump on an identical value.
    const { rerender } = renderCard({
      spec: {
        className: "a",
        resources: { limits: { cpu: "500m" } },
        podOverrides: { jvmOpts: "-Xmx1g" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    const firstNode = classNameInput();

    // Refetch: only podOverrides (a YAML tier) changed; the curated value is
    // identical. rerender flushes the hydration effect before returning.
    rerender({
      spec: {
        className: "a",
        resources: { limits: { cpu: "500m" } },
        podOverrides: { jvmOpts: "-Xmx2g" },
      },
    });

    // The same DOM node survived the re-hydration — no remount on an identical
    // draft (the 7.2 hydrated rows are still rendered).
    expect(classNameInput()).toBe(firstNode);
    expect(screen.getByDisplayValue("500m")).toBeInTheDocument();
  });
});

describe("SpecEditorCard save", () => {
  it("aborts the save and surfaces an error when a YAML tier does not parse", async () => {
    renderCard({ initialPodOverrides: { jvmOpts: "__INVALID__" } as never });

    fireEvent.click(screen.getByText("Save spec"));

    // The whole save is abandoned — previously the unparseable tier was
    // silently dropped from the patch and the user still saw "Spec saved".
    await waitFor(() =>
      expect(screen.getByText(/Pod overrides YAML is invalid/)).toBeInTheDocument(),
    );
    expect(mockUpdateController).not.toHaveBeenCalled();
    expect(screen.queryByText("Spec saved")).not.toBeInTheDocument();
  });

  it("issues no request when the save has no differences (8.4)", async () => {
    renderCard();
    fireEvent.click(screen.getByText("Save spec"));
    // Nothing was hydrated and nothing was edited: a pristine editor must not
    // PATCH at all — previously an empty {spec:{}} patch was sent.
    await waitFor(() => expect(mockUpdateController).not.toHaveBeenCalled());
  });

  it("emits an explicit null for a cleared field (8.2)", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "" } });
    fireEvent.click(screen.getByText("Save spec"));

    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ className: null });
  });

  it("leaves an untouched hydrated field (resources) out of the patch", async () => {
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m" }, requests: { memory: "1Gi" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));

    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // Only the edited field is sent — resources now renders editable rows via
    // the map editor but is untouched, so it is neither re-sent nor nulled.
    expect(patch.spec).toEqual({ className: "b" });
    expect(patch.spec).not.toHaveProperty("resources");
  });

  it("preserves an existing endpoint value when an unrelated Tier-1 field is edited (5.3)", async () => {
    // endpoint has zero Go readers/writers and the frontend ControllerSpec type
    // has dropped it, but a Controller created before the field went dead may
    // still carry it in the CRD — simulate that legacy value arriving on the
    // projected spec (hence the cast).
    const spec = {
      className: "a",
      endpoint: "https://ci.example.com/jenkins",
    } as ControllerSpec;
    renderCard({ spec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));

    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // endpoint is excluded (EXCLUDED_FROM_TIER1), so stripExcluded keeps it
    // out of both the hydration snapshot and the curated draft — it never
    // reaches diffValues and is never emitted as a spurious removal. The
    // outgoing PATCH must contain no endpoint key, so the existing value is
    // preserved rather than deleted.
    expect(patch.spec).toEqual({ className: "b" });
    expect(patch.spec).not.toHaveProperty("endpoint");
  });

  it("surfaces unappliedRemovals as a non-blocking notice naming the field(s)", async () => {
    // A blocked removal: the save succeeded (200) but another manager still
    // owns spec.version, so the server reports it in unappliedRemovals.
    mockUpdateController.mockResolvedValue({
      unappliedRemovals: [{ field: "spec.version" }],
    });
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() =>
      expect(screen.getByText(/spec\.version could not be removed/)).toBeInTheDocument(),
    );
    // The unqualified success message is replaced, not shown alongside it.
    expect(screen.queryByText("Spec saved")).not.toBeInTheDocument();
    expect(mockUpdateController).toHaveBeenCalledTimes(1);
  });

  it("shows the unqualified success when no removal was blocked", async () => {
    mockUpdateController.mockResolvedValue({});
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText(/Spec saved/)).toBeInTheDocument());
    expect(screen.queryByText(/could not be removed/)).not.toBeInTheDocument();
    expect(mockUpdateController).toHaveBeenCalledTimes(1);
  });

  it("rebases the baseline from the returned controller after a successful save", async () => {
    mockUpdateController.mockResolvedValue({ spec: { className: "b" } });
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText(/Spec saved/)).toBeInTheDocument());

    // The baseline was rebased to the response (className: "b"), so the draft
    // "b" now equals it. A second save with no further edits must issue NO
    // request — had the baseline stayed "a", it would diff and send again.
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
  });
});

describe("SpecEditorCard YAML formatting preservation", () => {
  // After a successful save the tier is rebased from the response. Re-stringifying
  // the server's JSON would silently drop the user's comments/quoting, so the
  // rebase must keep the existing text when it parses to the same value. The
  // editor is CodeMirror-mocked and never re-syncs its view, so to read the
  // rebased text we switch away from the tier and back — that remounts the
  // editor, which seeds itself from the current tier text (EditorState.create).
  it("keeps the user's comments when the response value matches the edit", async () => {
    mockUpdateController.mockResolvedValue({
      spec: { podOverrides: { jvmOpts: "-Xmx4g" } },
    });
    renderCard({ initialPodOverrides: { jvmOpts: "-Xmx3g" } });
    await waitFor(() => expect(classNameInput().value).toBe(""));

    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("# keep me\njvmOpts: -Xmx4g");
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));

    // Re-mount the tier to read its current text after the rebase.
    fireEvent.click(screen.getByText("Form"));
    fireEvent.click(screen.getByText("Pod overrides"));
    expect(yamlMountedDoc()).toContain("# keep me");
    expect(yamlMountedDoc()).toContain("jvmOpts: -Xmx4g");
  });

  it("replaces the text when the response value differs from the edit", async () => {
    mockUpdateController.mockResolvedValue({
      spec: { podOverrides: { jvmOpts: "-Xmx5g" } },
    });
    renderCard({ initialPodOverrides: { jvmOpts: "-Xmx3g" } });
    await waitFor(() => expect(classNameInput().value).toBe(""));

    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("# keep me\njvmOpts: -Xmx4g");
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByText("Form"));
    fireEvent.click(screen.getByText("Pod overrides"));
    // The server's value actually differs, so the tier converges to it —
    // the comment and the stale value are gone.
    expect(yamlMountedDoc()).not.toContain("# keep me");
    expect(yamlMountedDoc().trim()).toBe("jvmOpts: -Xmx5g");
  });
});

describe("SpecEditorCard refetch during editing", () => {
  it("preserves a dirty draft on a background refetch and updates the baseline (8.3)", async () => {
    const { rerender } = renderCard({
      spec: {
        className: "a",
        podOverrides: { jvmOpts: "-Xmx1g" },
        ingressSpec: { host: "old.example.com" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Dirty the podOverrides YAML tier.
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");

    // Background refetch: new spec object, same controller identity. The dirty
    // podOverrides draft must survive; the pristine ingressSpec draft must be
    // rehydrated to the new baseline.
    rerender({
      spec: {
        className: "b",
        podOverrides: { jvmOpts: "-Xmx2g" },
        ingressSpec: { host: "new.example.com" },
      },
    });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // The dirty draft is sent as the user typed it, not the refetched value.
    expect(patch.spec.podOverrides).toEqual({ jvmOpts: "-Xmx999m" });
    // The pristine tier was rehydrated to the refetched baseline, so it diffs
    // clean and is NOT sent as a spurious revert to "old".
    expect(patch.spec).not.toHaveProperty("ingressSpec");
  });

  it("an edit made while a save is in flight survives the rebase (8.5)", async () => {
    let resolveSave: (v: { spec: Record<string, unknown> }) => void = () => {};
    mockUpdateController.mockImplementation(
      () => new Promise<{ spec: Record<string, unknown> }>((res) => { resolveSave = res; }),
    );
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));

    // Edit the same tier while the save is in flight.
    fireEvent.change(classNameInput(), { target: { value: "c" } });

    // The server applied "b" and returns it as the new spec.
    await act(async () => {
      resolveSave({ spec: { className: "b" } });
    });
    await waitFor(() => expect(screen.getByText(/Spec saved/)).toBeInTheDocument());

    // The mid-flight edit survives the rebase.
    expect(classNameInput().value).toBe("c");
  });

  it("diffs a dirty tier against its own hydration snapshot, not the live baseline (finding 2)", async () => {
    const { rerender } = renderCard({
      spec: {
        className: "a",
        backupSpec: { enabled: true, retentionDays: 7 },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // The user edits className in the curated (form) tier.
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    // Background refetch: the operator changes a DIFFERENT field in the same
    // curated tier (backupSpec.retentionDays). The live baseline advances, but
    // the dirty form tier must keep the snapshot it was hydrated from — a save
    // diffing against the live baseline would see the stale retentionDays=7 as
    // a local edit and re-send it, silently reverting the operator's change.
    rerender({
      spec: {
        className: "a",
        backupSpec: { enabled: true, retentionDays: 30 },
      },
    });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // ONLY the user's edit is sent; the server-changed field is never
    // mentioned (and never reverted to the stale value).
    expect(patch.spec).toEqual({ className: "b" });
    expect(patch.spec).not.toHaveProperty("backupSpec");
  });

  it("never re-emits a field another writer added to a dirty tier as a removal (finding 3)", async () => {
    // The controller originally has NO podOverrides — the podOverrides tier
    // hydrates with a legitimately-undefined snapshot.
    const { rerender } = renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Dirty the podOverrides tier. Its snapshot is `undefined`, but it IS
    // recorded — a save must not read "recorded as undefined" as "never
    // hydrated".
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");

    // Background refetch: another writer has ADDED podOverrides with a field
    // the draft does not have. The dirty tier's draft is preserved, so its
    // snapshot must stay "recorded as undefined" rather than falling back to
    // the live baseline's NEW podOverrides.
    rerender({
      spec: {
        className: "a",
        podOverrides: { jvmOpts: "-Xmx2g", resources: { requests: { memory: "2Gi" } } },
      },
    });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // Exactly the user's edit — the other writer's `resources` field is NOT
    // re-emitted as an explicit null removal.
    expect(patch.spec.podOverrides).toEqual({ jvmOpts: "-Xmx999m" });
    expect(patch.spec.podOverrides).not.toHaveProperty("resources");
  });

  it("a non-conflict save failure leaves baseline and drafts unchanged (8.8)", async () => {
    mockUpdateController.mockRejectedValue(new Error("boom"));
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText(/Save failed: boom/)).toBeInTheDocument());

    // Draft kept the edit; baseline unchanged — a save with no further edits
    // would still send { className: "b" } (it was never rebased).
    expect(classNameInput().value).toBe("b");
  });

  it("preserves an in-flight key rename across a refetch that changes another curated field (finding 2)", async () => {
    // Key text lives only in MapEntry local state until blur, so a typed-but-
    // unblurred key never changes specValue and never bumps the form draft
    // version — the card thinks the tier is pristine. A refetch that changes
    // any OTHER curated field therefore makes hydrateTier see a different
    // value, bump formHydrationKey, remount the form, and drop the typed key
    // AND focus. An ordinary value widget's edits ARE lifted immediately, so
    // the existing focus test cannot catch this.
    const { rerender } = renderCard({
      spec: { className: "a", resources: { limits: { cpu: "500m" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Start renaming cpu → "mem" WITHOUT blurring (the rename commits on blur).
    const cpuKey = document.getElementById(
      "root_resources_limits_cpu-key",
    ) as HTMLInputElement;
    fireEvent.change(cpuKey, { target: { value: "mem" } });
    cpuKey.focus();
    expect(cpuKey.value).toBe("mem");

    // Background refetch: the operator changes className, a different curated
    // field. A remount here would reset the key input to the committed "cpu"
    // and steal focus.
    rerender({
      spec: { className: "b", resources: { limits: { cpu: "500m" } } },
    });

    // The SAME key input survives — no remount — and still shows the typed key.
    const after = document.getElementById(
      "root_resources_limits_cpu-key",
    ) as HTMLInputElement;
    expect(after).toBe(cpuKey);
    expect(after.value).toBe("mem");
    expect(after).toHaveFocus();
  });
});

describe("SpecEditorCard conflict", () => {
  it("Reload resets the baseline and every tier from freshly fetched data (8.6)", async () => {
    mockUpdateController.mockRejectedValue(
      new ControllerConflictError([{ field: "spec.className", message: "owned elsewhere" }]),
    );
    const { rerender } = renderCard({
      spec: {
        className: "a",
        podOverrides: { jvmOpts: "-Xmx1g" },
        ingressSpec: { host: "old.example.com" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Dirty two tiers, then force the conflict.
    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText("Reload latest")).toBeInTheDocument());

    // Reload then refetch with fresh data.
    fireEvent.click(screen.getByText("Reload latest"));
    rerender({
      spec: {
        className: "z",
        podOverrides: { jvmOpts: "-Xmx9g" },
        ingressSpec: { host: "new.example.com" },
      },
    });
    fireEvent.click(screen.getByText("Form"));
    await waitFor(() => expect(classNameInput().value).toBe("z"));

    // Every tier was reset to the fresh baseline: a save with no edits issues
    // no request (the conflict attempt was the only call so far).
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
  });

  it("Reload resets drafts from the query cache even when refetch data is identical", async () => {
    // The structural-sharing case: a refetch whose data equals what we already
    // have reuses the same `spec` reference, so the hydration effect never
    // re-runs. Reload must therefore hydrate from the query cache directly.
    mockUpdateController.mockRejectedValue(
      new ControllerConflictError([{ field: "spec.className", message: "owned elsewhere" }]),
    );
    const { qc } = renderCard({
      spec: { className: "a", podOverrides: { jvmOpts: "-Xmx1g" } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText("Reload latest")).toBeInTheDocument());

    qc.setQueryData(["controller", "core", "team-a", "ci"], {
      spec: { className: "z", podOverrides: { jvmOpts: "-Xmx9g" } },
    });
    fireEvent.click(screen.getByText("Reload latest"));
    // No re-render with a new spec object — the cache hydration alone resets.
    await waitFor(() => expect(classNameInput().value).toBe("z"));

    // Every tier is pristine against the fresh baseline: a save issues no
    // request (the conflict attempt was the only call).
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
  });

  it("Override resends the CAPTURED patch with force, not current state (8.7)", async () => {
    mockUpdateController
      .mockRejectedValueOnce(new ControllerConflictError([{ field: "spec.className", message: "owned elsewhere" }]))
      .mockResolvedValueOnce({
        spec: { className: "b", podOverrides: { jvmOpts: "-Xmx999m" } },
      });
    renderCard({
      spec: { className: "a", podOverrides: { jvmOpts: "-Xmx1g" } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText("Override anyway")).toBeInTheDocument());

    // The user edits again while the conflict dialog is open — Override must
    // ignore this and resend the captured patch.
    fireEvent.click(screen.getByText("Form"));
    fireEvent.change(classNameInput(), { target: { value: "c" } });
    fireEvent.click(screen.getByText("Override anyway"));

    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(2));
    const [, , , overridePatch, opts] = mockUpdateController.mock.calls[1];
    // The captured configuration, not the current draft ("c").
    expect(overridePatch).toEqual({
      spec: { className: "b", podOverrides: { jvmOpts: "-Xmx999m" } },
    });
    expect(opts).toEqual({ force: true });
  });
});

describe("SpecEditorCard validation gate", () => {
  // The curated tier's live validation (§6.1) gates Save by CONTAINMENT against
  // the curated patch (§6.2): an invalid field blocks only when its path is at
  // or below a path actually being sent. An error whose path does not resolve
  // to a real form value blocks unconditionally — fail closed (§6.3).
  //
  // RJSF 6.7.1 seeds additional-property row order once at mount, so a form
  // must mount with its real data for hydrated map rows to render. The card
  // handles that by remounting the form on hydration (formHydrationKey), so a
  // hydrated `resources.limits.cpu` DOES render here. The gate tests below
  // still drive a concrete map path through the Add control + key rename —
  // the resulting formData and error path are identical to an edit on a
  // hydrated row, so the gate is proven the same way.

  it("6.3a-1: type 12qq as resources.limits.cpu, Save is not called and a field-level error is visible", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    await addMapRow("cpu");
    await setMapValue("cpu", "12qq");

    // A field-level error renders under the cpu input (RJSF's own plumbing).
    await waitFor(() =>
      expect(document.getElementById("root_resources_limits_cpu__error")).not.toBeNull(),
    );
    // The Save button is disabled and the adjacent message names the path (§6.4).
    expect(screen.getByText("Save spec")).toBeDisabled();
    expect(
      screen.getByText(/Cannot save: invalid value at resources\.limits\.cpu/),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it('6.3a-2: add a map entry and Save without editing it — not called (the newKey/"New Value" guard)', async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    const limitsField = screen.getByText("Limits").closest(".rjsf-field") as HTMLElement;
    fireEvent.click(within(limitsField).getByRole("button", { name: "+ Add" }));

    // RJSF's add default (`newKey` / "New Value") is invalid against the
    // quantity pattern by construction — an unedited entry must not save.
    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());
    expect(
      screen.getByText(/Cannot save: invalid value at resources\.limits\.newKey/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("6.3a-3: untouched invalid resources.limits.cpu + className-only edit — Save IS called (field-level, not tier-level)", async () => {
    renderCard({ spec: { className: "a", resources: { limits: { cpu: "12qq" } } } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));

    // The className edit surfaces the full-form live validation, so the
    // pre-existing invalid cpu error IS known to the gate — yet it is NOT in
    // the curated patch (only className is), so it must not block. A tier-level
    // dirty-and-invalid rule would wrongly block here; this distinguishes the
    // field-level rule from a tier-level one.
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ className: "b" });
  });

  it("6.3a-4: invalid value under the dotted key nvidia.com/gpu — Save is not called (does-not-resolve)", async () => {
    // The ControllerSpec ResourceRequirements type only names cpu/memory, so a
    // domain-qualified extended-resource key needs a cast to reach the form.
    const spec = {
      className: "a",
      resources: { limits: { "nvidia.com/gpu": "12qq" } },
    } as unknown as ControllerSpec;
    renderCard({ spec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Editing an unrelated field surfaces the full-form live validation, which
    // reports the invalid value at the mangled path .resources.limits.nvidia.com~1gpu.
    // That path never resolves against the real key nvidia.com/gpu, so the
    // does-not-resolve rule blocks even though the invalid value sits outside
    // the curated patch.
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());
    expect(
      screen.getByText(/Cannot save: invalid value at resources\.limits\.nvidia\.com~1gpu/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("6.2: whole-array replacement invalid at a child path blocks (containment, not equality)", async () => {
    renderCard({
      spec: { className: "a", rbacSpec: { groups: [{ name: "dev", role: "admin" }] } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // diffValues emits a changed array wholesale, so the patch carries the path
    // rbacSpec.groups while the error sits at rbacSpec.groups.0.role — an
    // equality test would miss it; containment must not.
    const role = document.getElementById("root_rbacSpec_groups_0_role") as HTMLInputElement;
    fireEvent.change(role, { target: { value: "bogus" } });

    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());
    expect(
      screen.getByText(/Cannot save: invalid value at rbacSpec\.groups\.0\.role/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("fixing the invalid field re-enables Save", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    await addMapRow("cpu");
    await setMapValue("cpu", "12qq");
    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());

    await setMapValue("cpu", "700m");
    await waitFor(() => expect(screen.getByText("Save spec")).toBeEnabled());
    expect(
      screen.queryByText(/Cannot save: invalid value at resources\.limits\.cpu/),
    ).not.toBeInTheDocument();

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
  });

  it("6.3a-5: clearing a hydrated map value to an empty string blocks Save (cleared value is still sent)", async () => {
    // Review claim to pin down: TextField maps "" → undefined, so clearing a
    // map value was claimed to produce NO error, let the gate pass, and send
    // {resources:{limits:{}}} with a success toast. Measured reality: RJSF
    // keeps the empty string in formData, so the quantity pattern still fails,
    // the error path RESOLVES (cpu is present, with ""), and it is at/below a
    // path the curated patch actually carries — the gate blocks.
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "500m" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Clear the hydrated cpu value.
    const cpu = document.getElementById("root_resources_limits_cpu") as HTMLInputElement;
    fireEvent.change(cpu, { target: { value: "" } });

    // A field-level error renders and the gate blocks — the empty string IS in
    // the curated patch (draft cpu:"" vs snapshot cpu:"500m"), so this is the
    // "touched an invalid field" case, not the untouched-exemption.
    await waitFor(() =>
      expect(document.getElementById("root_resources_limits_cpu__error")).not.toBeNull(),
    );
    expect(screen.getByText("Save spec")).toBeDisabled();
    expect(
      screen.getByText(/Cannot save: invalid value at resources\.limits\.cpu/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("6.3a-6: a mount-time unresolved-path error blocks even when only a YAML tier is edited (fail closed)", async () => {
    // §9 fail-closed: the dotted key nvidia.com/gpu reports at the mangled path
    // .resources.limits.nvidia.com~1gpu, which never resolves to a real form
    // value — such an error blocks UNCONDITIONALLY, even when the user never
    // touches the curated form. The error is computed by RJSF at form mount
    // (liveValidate), so it must reach the gate without any curated onChange.
    const spec = {
      className: "a",
      resources: { limits: { "nvidia.com/gpu": "12qq" } },
      podOverrides: { jvmOpts: "-Xmx1g" },
    } as unknown as ControllerSpec;
    renderCard({ spec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Edit ONLY a YAML tier; the curated form is never touched.
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");

    // The unresolved error blocks unconditionally, before any save attempt.
    expect(screen.getByText("Save spec")).toBeDisabled();
    expect(
      screen.getByText(/Cannot save: invalid value at resources\.limits\.nvidia\.com~1gpu/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByText("Save spec"));
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("routes overlay edits to the visible sub-tab, not the first one", async () => {
    renderCard({ spec: { className: "a" } as unknown as ControllerSpec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.click(screen.getByText("Resource overlay"));
    fireEvent.click(screen.getByText("Service overlay"));
    typeYaml("metadata:\n  labels:\n    tier: edge");

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // Overlay tiers are carried as raw YAML text, not parsed objects.
    expect(patch.spec.resourceOverlay?.service).toBe("metadata:\n  labels:\n    tier: edge");
    expect(patch.spec.resourceOverlay?.statefulSet).toBeUndefined();
  });

  it("gates Save on the overlay sub-tab that is actually visible", async () => {
    renderCard({ spec: { className: "a" } as unknown as ControllerSpec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.click(screen.getByText("Resource overlay"));
    fireEvent.click(screen.getByText("Service overlay"));
    typeYaml("metadata: __INVALID__\n  bad: x");

    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());
    expect(
      screen.getByText(/Cannot save: invalid YAML in resourceOverlay\.service/),
    ).toBeInTheDocument();
  });

  it("clears a YAML tier's invalid verdict when the draft is re-hydrated for another controller", async () => {
    const { rerender } = renderCard({ spec: { className: "a" } as unknown as ControllerSpec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("env: __INVALID__");
    await waitFor(() => expect(screen.getByText("Save spec")).toBeDisabled());

    // Switching controllers re-hydrates every draft. A verdict recorded
    // against the discarded text must not keep Save disabled for the
    // controller now on screen.
    rerender({ name: "ci-2", spec: { className: "a" } as unknown as ControllerSpec });
    await waitFor(() => expect(screen.getByText("Save spec")).not.toBeDisabled());
    expect(screen.queryByText(/Cannot save: invalid YAML/)).not.toBeInTheDocument();
  });

  it("disables Save while a YAML tier holds malformed YAML and re-enables when fixed", async () => {
    renderCard({ spec: { className: "a" } as unknown as ControllerSpec });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("env: __INVALID__");

    const save = await screen.findByRole("button", { name: /save spec/i });
    await waitFor(() => expect(save).toBeDisabled());
    expect(screen.getByText(/Cannot save: invalid YAML in podOverrides/)).toBeInTheDocument();

    typeYaml("jvmOpts: -Xmx999m");
    await waitFor(() => expect(save).not.toBeDisabled());
  });
});

describe("SpecEditorCard section 7 request-body tests", () => {
  // Section 7 asserts REQUEST BODIES, not rendered output — driving
  // SpecEditorCard, which owns the patch. 7.4–7.7c live in the
  // "SpecEditorCard validation gate" block above; this block covers the rest.
  // 7.9 lives in mapForm.test.tsx (the readonly map has no card-level path).

  it("7.1: adds cpu to a spec with no resources → patch.spec is exactly {resources:{limits:{cpu:\"500m\"}}}", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    await addMapRow("cpu");
    await setMapValue("cpu", "500m");

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ resources: { limits: { cpu: "500m" } } });
  });

  it("7.2: clearing (removing) a hydrated resources.limits.memory → exactly {resources:{limits:{memory:null}}}", async () => {
    // Depends on Part 1: the memory row must be RENDERED (it arrives via
    // hydration, after mount) for its Remove control to exist.
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m", memory: "512Mi" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    const remove = document.getElementById(
      "root_resources_limits_memory__remove",
    ) as HTMLButtonElement;
    expect(remove).not.toBeNull();
    fireEvent.click(remove);

    // Removing the entry deletes the key from the draft, and diffValues emits
    // an explicit null for the removed key.
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ resources: { limits: { memory: null } } });
  });

  it("7.3: editing className only → patch.spec has no resources key", async () => {
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ className: "b" });
    expect(patch.spec).not.toHaveProperty("resources");
  });

  it("7.7b: untouched invalid curated value + edit ONLY a YAML tier → updateController IS called", async () => {
    renderCard({
      spec: {
        className: "a",
        resources: { limits: { cpu: "12qq" } },
        podOverrides: { jvmOpts: "-Xmx1g" },
      },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // Surface the invalid curated value to the gate WITHOUT editing it: change
    // className and revert it. The live-validation error for cpu stays known,
    // while the curated patch returns to NO_CHANGE (nothing curated is sent).
    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.change(classNameInput(), { target: { value: "a" } });

    // Edit ONLY a YAML tier.
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx999m");

    fireEvent.click(screen.getByText("Save spec"));
    // The YAML edit is sent — the invalid curated value is not in the patch,
    // so the §2 field-level gate must NOT block (pairs with 7.6).
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ podOverrides: { jvmOpts: "-Xmx999m" } });
    expect(patch.spec).not.toHaveProperty("resources");
  });

  it("7.7d: a non-suggested key (hugepages-2Mi) with a valid value submits normally", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    // The datalist suggests cpu/memory/ephemeral-storage — hugepages-2Mi is
    // NOT among them, yet it must be typable and submit (3.4: suggest without
    // restricting).
    await addMapRow("hugepages-2Mi");
    await setMapValue("hugepages-2Mi", "512Mi");

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ resources: { limits: { "hugepages-2Mi": "512Mi" } } });
  });

  it("7.8a: renaming a key onto an existing sibling is rejected — key unchanged, error shown, form data unchanged", async () => {
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m", memory: "512Mi" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    const memoryKey = document.getElementById(
      "root_resources_limits_memory-key",
    ) as HTMLInputElement;
    expect(memoryKey).not.toBeNull();
    fireEvent.change(memoryKey, { target: { value: "cpu" } });
    fireEvent.blur(memoryKey);

    // Rejected: the input reverts and a row-local error is shown.
    expect(memoryKey.value).toBe("memory");
    expect(screen.getByText('"cpu" is already set')).toBeInTheDocument();

    // Form data unchanged: an unrelated className edit saves without touching
    // resources (the rejected rename altered nothing).
    fireEvent.change(classNameInput(), { target: { value: "b" } });
    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ className: "b" });
    expect(patch.spec).not.toHaveProperty("resources");
  });

  it("7.8b: renaming a key to an empty string is rejected — key unchanged, error shown", async () => {
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m", memory: "512Mi" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    const memoryKey = document.getElementById(
      "root_resources_limits_memory-key",
    ) as HTMLInputElement;
    fireEvent.change(memoryKey, { target: { value: "" } });
    fireEvent.blur(memoryKey);

    expect(memoryKey.value).toBe("memory");
    expect(screen.getByText("Key cannot be empty")).toBeInTheDocument();
  });

  it("7.8c: a valid rename moves the entry and removes the old key", async () => {
    renderCard({
      spec: { className: "a", resources: { limits: { cpu: "100m", memory: "512Mi" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("a"));

    const memoryKey = document.getElementById(
      "root_resources_limits_memory-key",
    ) as HTMLInputElement;
    fireEvent.change(memoryKey, { target: { value: "ephemeral-storage" } });
    fireEvent.blur(memoryKey);
    await waitFor(() =>
      expect(document.getElementById("root_resources_limits_ephemeral-storage")).not.toBeNull(),
    );

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    // The old key is emitted as an explicit null (removal) and the new key
    // carries the value that moved with the row.
    expect(patch.spec).toEqual({
      resources: { limits: { memory: null, "ephemeral-storage": "512Mi" } },
    });
  });

  it("7.11a: the ingress routing mode renders read-only in the curated form", async () => {
    renderCard({
      spec: { className: "x", ingressSpec: { host: "ci.example.com", mode: "path" } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));
    const mode = document.getElementById("root_ingressSpec_mode") as HTMLInputElement;
    expect(mode).toBeDisabled();
    expect(mode.value).toBe("path");
  });

  it("7.11b: an ingress host edit in the form emits only the host, never mode", async () => {
    renderCard({
      spec: { className: "x", ingressSpec: { host: "ci.example.com", mode: "path" } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));

    const host = document.getElementById("root_ingressSpec_host") as HTMLInputElement;
    fireEvent.change(host, { target: { value: "new.example.com" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ ingressSpec: { host: "new.example.com" } });
  });

  it("7.11c: a server rejection shows the server message in the card and keeps the draft", async () => {
    mockUpdateController.mockRejectedValue(
      new ApiError(400, "The request could not be completed.", {
        error: "ingressSpec.mode is immutable",
      }),
    );
    renderCard({
      spec: { className: "x", ingressSpec: { host: "ci.example.com", mode: "path" } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));

    const host = document.getElementById("root_ingressSpec_host") as HTMLInputElement;
    fireEvent.change(host, { target: { value: "new.example.com" } });
    fireEvent.click(screen.getByText("Save spec"));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("ingressSpec.mode is immutable");
    expect(screen.queryByText(/The request could not be completed/)).not.toBeInTheDocument();
    expect(
      (document.getElementById("root_ingressSpec_host") as HTMLInputElement).value,
    ).toBe("new.example.com");

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(2));
    expect(mockUpdateController.mock.calls[1][3]).toEqual(mockUpdateController.mock.calls[0][3]);
  });

  it("7.11d: the save-failure banner clears on the next successful save", async () => {
    mockUpdateController.mockRejectedValueOnce(
      new ApiError(400, "The request could not be completed.", { error: "boom" }),
    );
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    expect(await screen.findByRole("alert")).toHaveTextContent("boom");

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText(/Spec saved/)).toBeInTheDocument());
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("a preflight refusal lists the failed and warning checks under the save banner and clears them on the next save", async () => {
    mockUpdateController
      .mockRejectedValueOnce(
        new ApiError(400, "The request could not be completed.", {
          error: "preflight failed",
          checks: [
            { id: "quota", status: "fail", message: "requested cpu 2 exceeds remaining 1" },
            { id: "ingress-host", status: "warn", message: "host claimed elsewhere" },
            { id: "name", status: "pass", message: "name is free" },
          ],
        }),
      )
      .mockResolvedValueOnce({});
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Save failed: Preflight checks failed.");
    expect(screen.getByText("quota: requested cpu 2 exceeds remaining 1")).toBeInTheDocument();
    expect(screen.getByText("ingress-host: host claimed elsewhere")).toBeInTheDocument();
    expect(screen.queryByText(/name is free/)).not.toBeInTheDocument();

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(screen.getByText(/Spec saved/)).toBeInTheDocument());
    expect(screen.queryByText(/quota: requested cpu/)).not.toBeInTheDocument();
  });

  it("an annotation edit in the form emits only that annotation key", async () => {
    renderCard({
      spec: { className: "x", ingressSpec: { annotations: { "a.example.com/one": "1" } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));

    const value = document.getElementById("root_ingressSpec_annotations_a.example.com/one") as HTMLInputElement;
    fireEvent.change(value, { target: { value: "2" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ ingressSpec: { annotations: { "a.example.com/one": "2" } } });
  });

  it("a mite limits edit in the form emits only that quantity", async () => {
    renderCard({
      spec: { className: "x", miteSpec: { resources: { limits: { cpu: "100m" } } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));

    const cpu = document.getElementById("root_miteSpec_resources_limits_cpu") as HTMLInputElement;
    fireEvent.change(cpu, { target: { value: "200m" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ miteSpec: { resources: { limits: { cpu: "200m" } } } });
  });

  it("an invalid mite quantity blocks save", async () => {
    renderCard({
      spec: { className: "x", miteSpec: { resources: { limits: { cpu: "100m" } } } },
    });
    await waitFor(() => expect(classNameInput().value).toBe("x"));

    const cpu = document.getElementById("root_miteSpec_resources_limits_cpu") as HTMLInputElement;
    fireEvent.change(cpu, { target: { value: "12qq" } });

    await waitFor(() =>
      expect(screen.getByText(/Cannot save: invalid value at miteSpec\.resources\.limits\.cpu/)).toBeInTheDocument(),
    );
    expect(mockUpdateController).not.toHaveBeenCalled();
  });

  it("an unrelated edit on a controller with no ingressSpec or miteSpec emits neither", async () => {
    renderCard({ spec: { className: "a" } });
    await waitFor(() => expect(classNameInput().value).toBe("a"));
    fireEvent.change(classNameInput(), { target: { value: "b" } });

    fireEvent.click(screen.getByText("Save spec"));
    await waitFor(() => expect(mockUpdateController).toHaveBeenCalledTimes(1));
    const [, , , patch] = mockUpdateController.mock.calls[0];
    expect(patch.spec).toEqual({ className: "b" });
  });
});

describe("SpecEditorCard live preview", () => {
  // Fake timers drive the 600 ms preview delay, so a loaded runner cannot
  // reorder the reads. shouldAdvanceTime keeps any Testing Library wait alive.
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  async function passPreviewDelay() {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(600);
    });
  }

  function previewNamed(message: string): PreviewResponse {
    return {
      merged: {},
      diff: {},
      warnings: [{ resource: "statefulSet", path: "", message }],
      baselineUsed: "live",
      resources: {},
    };
  }

  type PreviewBody = { podOverrides?: { jvmOpts?: string } };

  it("previews the edited text, not the text the editor mounted with", async () => {
    renderCard({ initialPodOverrides: { jvmOpts: "-Xmx1g" } });
    fireEvent.click(screen.getByText("Pod overrides"));
    await passPreviewDelay();
    mockPreviewControllerOverlay.mockClear();

    typeYaml("jvmOpts: -Xmx2g");
    await passPreviewDelay();

    expect(mockPreviewControllerOverlay).toHaveBeenCalledTimes(1);
    expect(mockPreviewControllerOverlay.mock.calls[0][3]).toMatchObject({
      podOverrides: { jvmOpts: "-Xmx2g" },
    });
  });

  it("keeps the newer preview when a read for older text answers later", async () => {
    let answerOlder!: (res: PreviewResponse) => void;
    mockPreviewControllerOverlay.mockImplementation(
      (_cluster: string, _ns: string, _name: string, body: PreviewBody) =>
        body.podOverrides?.jvmOpts === "-Xmx1g"
          ? new Promise<PreviewResponse>((resolve) => {
              answerOlder = resolve;
            })
          : Promise.resolve(previewNamed("newer preview")),
    );
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));

    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();
    typeYaml("jvmOpts: -Xmx2g");
    await passPreviewDelay();
    expect(mockPreviewControllerOverlay).toHaveBeenCalledTimes(2);
    expect(screen.getByText(/newer preview/)).toBeInTheDocument();

    await act(async () => {
      answerOlder(previewNamed("older preview"));
    });

    expect(screen.queryByText(/older preview/)).not.toBeInTheDocument();
    expect(screen.getByText(/newer preview/)).toBeInTheDocument();
  });

  it("keeps the newer preview when a read for older text fails later", async () => {
    let failOlder!: (e: Error) => void;
    mockPreviewControllerOverlay.mockImplementation(
      (_cluster: string, _ns: string, _name: string, body: PreviewBody) =>
        body.podOverrides?.jvmOpts === "-Xmx1g"
          ? new Promise<PreviewResponse>((_resolve, reject) => {
              failOlder = reject;
            })
          : Promise.resolve(previewNamed("newer preview")),
    );
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));

    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();
    typeYaml("jvmOpts: -Xmx2g");
    await passPreviewDelay();
    expect(screen.getByText(/newer preview/)).toBeInTheDocument();

    await act(async () => {
      failOlder(new Error("older read failed"));
    });

    expect(screen.queryByText("older read failed")).not.toBeInTheDocument();
    expect(screen.getByText(/newer preview/)).toBeInTheDocument();
  });

  it("drops a preview answer for the previous controller", async () => {
    let answerFirst!: (res: PreviewResponse) => void;
    mockPreviewControllerOverlay.mockImplementation(
      (_cluster: string, _ns: string, name: string) =>
        name === "ci"
          ? new Promise<PreviewResponse>((resolve) => {
              answerFirst = resolve;
            })
          : Promise.resolve(previewNamed("second controller preview")),
    );
    const { rerender } = renderCard({ initialPodOverrides: { jvmOpts: "-Xmx1g" } });
    fireEvent.click(screen.getByText("Pod overrides"));
    await passPreviewDelay();

    rerender({ name: "ci-2", initialPodOverrides: { jvmOpts: "-Xmx1g" } });
    await passPreviewDelay();
    expect(screen.getByText(/second controller preview/)).toBeInTheDocument();

    await act(async () => {
      answerFirst(previewNamed("first controller preview"));
    });

    expect(screen.queryByText(/first controller preview/)).not.toBeInTheDocument();
    expect(screen.getByText(/second controller preview/)).toBeInTheDocument();
  });

  it("clears the previewing mark when unparseable text replaces a pending read", async () => {
    mockPreviewControllerOverlay.mockImplementation(() => new Promise<PreviewResponse>(() => {}));
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));

    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();
    expect(screen.getByText(/previewing/)).toBeInTheDocument();

    typeYaml("jvmOpts: __INVALID__");
    await passPreviewDelay();

    expect(screen.queryByText(/previewing/)).not.toBeInTheDocument();
  });

  it("names the baseline of each object", async () => {
    mockPreviewControllerOverlay.mockResolvedValue({
      merged: { statefulSet: "a: 2\n" },
      diff: { statefulSet: "@@ -1 +1 @@\n-a: 1\n+a: 2\n" },
      warnings: [],
      baselineUsed: "base",
      resources: { statefulSet: { state: "unreadable", message: "The operator cannot read the live object." } },
    });
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();

    expect(screen.getByRole("alert")).toHaveTextContent("The operator cannot read the live object.");
    expect(screen.getByText("+a: 2")).toBeInTheDocument();
  });

  it("previews a draft that clears a saved overlay", async () => {
    const spec = { podOverrides: { jvmOpts: "-Xmx1g" } };
    renderCard({ spec, initialPodOverrides: spec.podOverrides });
    fireEvent.click(screen.getByText("Pod overrides"));
    await passPreviewDelay();
    mockPreviewControllerOverlay.mockClear();

    typeYaml("");
    await passPreviewDelay();

    expect(mockPreviewControllerOverlay).toHaveBeenCalledTimes(1);
    expect(mockPreviewControllerOverlay.mock.calls[0][3]).toMatchObject({
      podOverrides: undefined,
      resourceOverlay: {},
    });
  });

  it("starts no preview read after unmount", async () => {
    const { unmount } = renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx1g");
    unmount();

    await passPreviewDelay();

    expect(mockPreviewControllerOverlay).not.toHaveBeenCalled();
  });

  it("hides the card when the preview answers 403", async () => {
    mockPreviewControllerOverlay.mockRejectedValue(
      new ApiError(403, "You do not have access to this page.", { error: "forbidden" }),
    );
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx1g");

    expect(screen.getByText("Spec Editor")).toBeInTheDocument();
    await passPreviewDelay();

    await waitFor(() => expect(screen.queryByText("Spec Editor")).not.toBeInTheDocument());
    expect(screen.queryByText("You do not have access to this page.")).not.toBeInTheDocument();
  });

  it("shows the server reason when the preview answers 400", async () => {
    mockPreviewControllerOverlay.mockRejectedValue(
      new ApiError(400, "The request could not be completed.", { error: "podOverrides: invalid patch: boom" }),
    );
    renderCard();
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();

    expect(await screen.findByText("podOverrides: invalid patch: boom")).toBeInTheDocument();
    expect(screen.queryByText("The request could not be completed.")).not.toBeInTheDocument();
  });

  it("sends no preview read for a caller without update rights", async () => {
    renderCard({ canUpdate: false });
    fireEvent.click(screen.getByText("Pod overrides"));
    typeYaml("jvmOpts: -Xmx1g");
    await passPreviewDelay();

    expect(mockPreviewControllerOverlay).not.toHaveBeenCalled();
    expect(screen.getByText("Spec Editor")).toBeInTheDocument();
    expect(screen.queryByText("Live merge preview")).toBeNull();
  });
});
