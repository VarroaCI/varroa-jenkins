import { describe, it, expect } from "vitest";
import type { CatalogItemSummary } from "../types";
import {
  catalogRowTitle,
  catalogTypeCounts,
  catalogVersionLabel,
  compareCatalogItems,
  matchesCatalogQuery,
  pickerGroups,
} from "./catalogPicker";

function item(over: Partial<CatalogItemSummary>): CatalogItemSummary {
  return {
    name: "x",
    namespace: "varroa-system",
    type: "item",
    sourceRef: "platform-catalog",
    valid: true,
    ...over,
  };
}

const OPS = "varroa-system";

describe("compareCatalogItems", () => {
  it("sorts rows by label, then source, then newest version", () => {
    const rows = [
      item({ name: "b", version: "1.0.0" }),
      item({ name: "a", sourceRef: "z-source", version: "1.0.0" }),
      item({ name: "a", sourceRef: "a-source", version: "1.0.0" }),
      item({ name: "a", sourceRef: "a-source", version: "2.0.0" }),
    ];
    const sorted = [...rows].sort(compareCatalogItems);
    expect(sorted.map((r) => `${r.name}/${r.sourceRef}/${r.version}`)).toEqual([
      "a/a-source/2.0.0",
      "a/a-source/1.0.0",
      "a/z-source/1.0.0",
      "b/platform-catalog/1.0.0",
    ]);
  });
});

describe("pickerGroups", () => {
  it("moves update-center items of the operator namespace out of the platform rows", () => {
    const groups = pickerGroups(
      [
        item({ name: "cfg", sourceRef: "varroa-update-center", type: "plugin", version: "2.1" }),
        item({ name: "agent", sourceRef: "platform-catalog", type: "podtemplate" }),
      ],
      { operatorNamespace: OPS, targetNamespace: "varroa", query: "", type: "" },
    );
    expect(groups).toHaveLength(1);
    expect(groups[0].key).toBe("__platform");
    expect(groups[0].items.map((i) => i.name)).toEqual(["agent"]);
    expect(groups[0].updateCenter.map((i) => i.name)).toEqual(["cfg"]);
  });

  it("groups platform first, then the target namespace, then each namespace by name", () => {
    const groups = pickerGroups(
      [
        item({ name: "z", namespace: "zeta" }),
        item({ name: "t", namespace: "varroa" }),
        item({ name: "p" }),
        item({ name: "a", namespace: "alpha" }),
      ],
      { operatorNamespace: OPS, targetNamespace: "varroa", query: "", type: "" },
    );
    expect(groups.map((g) => g.key)).toEqual(["__platform", "__tenant", "alpha", "zeta"]);
    expect(groups[1].label).toBe("varroa (this controller)");
  });

  it("matches the search on name, display name, source, and plugin name", () => {
    const i = item({ name: "cfg", displayName: "Config Plugin", sourceRef: "varroa-update-center", pluginName: "config-file-provider" });
    expect(matchesCatalogQuery(i, "config")).toBe(true);
    expect(matchesCatalogQuery(i, "UPDATE-CENTER")).toBe(true);
    expect(matchesCatalogQuery(i, "file-provider")).toBe(true);
    expect(matchesCatalogQuery(i, "nomatch")).toBe(false);
    expect(matchesCatalogQuery(i, "  ")).toBe(true);
  });

  it("filters by type", () => {
    const groups = pickerGroups(
      [item({ name: "a", type: "item" }), item({ name: "b", type: "plugin", sourceRef: "varroa-update-center" })],
      { operatorNamespace: OPS, targetNamespace: "varroa", query: "", type: "plugin" },
    );
    expect(groups.flatMap((g) => [...g.items, ...g.updateCenter]).map((i) => i.name)).toEqual(["b"]);
  });

  it("counts each type", () => {
    const counts = catalogTypeCounts([item({ type: "plugin" }), item({ type: "item" }), item({ type: "plugin" })]);
    expect(counts).toEqual([
      { type: "item", count: 1 },
      { type: "plugin", count: 2 },
    ]);
  });

  it("returns one ungrouped list until the operator namespace is known", () => {
    const groups = pickerGroups([item({ name: "a" })], { operatorNamespace: "", targetNamespace: "", query: "", type: "" });
    expect(groups).toEqual([{ key: "all", label: "", items: [expect.objectContaining({ name: "a" })], updateCenter: [] }]);
  });
});

describe("row text", () => {
  it("shows a dash for a missing version", () => {
    expect(catalogVersionLabel(item({ version: undefined }))).toBe("—");
    expect(catalogVersionLabel(item({ version: "1.2.3" }))).toBe("1.2.3");
  });

  it("builds the row title from label, source, version, and description", () => {
    const title = catalogRowTitle(
      item({ name: "agent", displayName: "Go Agent", namespace: "varroa", sourceRef: "tc", version: "2.0", description: "Builds Go." }),
    );
    expect(title).toBe("Go Agent — varroa/tc — 2.0 — Builds Go.");
    expect(catalogRowTitle(item({ name: "bare", version: undefined }))).toBe("bare — varroa-system/platform-catalog");
  });
});
