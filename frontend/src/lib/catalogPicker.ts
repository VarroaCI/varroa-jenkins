import type { CatalogItemSummary, CatalogItemType } from "../types";
import { UPDATE_CENTER_SOURCE, comparePluginVersions } from "./compat";

/** CATALOG_TYPE_LABEL names each catalog item type in one row. */
export const CATALOG_TYPE_LABEL: Record<CatalogItemType, string> = {
  podtemplate: "Pod template",
  plugin: "Plugin",
  item: "Item",
  jcasc: "JCasC",
  rbac: "RBAC",
  "pipeline-template": "Pipeline template",
  groovy: "Groovy script",
};

/** CATALOG_TYPE_PLURAL names each catalog item type in a filter option. */
export const CATALOG_TYPE_PLURAL: Record<CatalogItemType, string> = {
  podtemplate: "Pod templates",
  plugin: "Plugins",
  item: "Items",
  jcasc: "JCasC",
  rbac: "RBAC",
  "pipeline-template": "Pipeline templates",
  groovy: "Groovy scripts",
};

export interface PickerGroup {
  key: string;
  label: string;
  items: CatalogItemSummary[];
  updateCenter: CatalogItemSummary[];
}

export interface PickerOptions {
  operatorNamespace: string;
  targetNamespace: string;
  query: string;
  type: CatalogItemType | "";
}

export function catalogItemLabel(item: CatalogItemSummary): string {
  return item.displayName || item.name;
}

/** bundleRefusal says why a bundle cannot use the item. It is undefined for an item that a bundle can use. */
export function bundleRefusal(item: CatalogItemSummary): string | undefined {
  if (!item.valid) return item.message || "This item is invalid.";
  if (item.type === "groovy") return "Only executeGroovy runs a Groovy script. A bundle cannot use it.";
  return undefined;
}

export function catalogVersionLabel(item: CatalogItemSummary): string {
  return item.version || "—";
}

/** catalogRowTitle is the full text of a picker row, for the title attribute. */
export function catalogRowTitle(item: CatalogItemSummary): string {
  const parts = [
    catalogItemLabel(item),
    item.namespace ? `${item.namespace}/${item.sourceRef}` : item.sourceRef,
    item.version ?? "",
    item.description ?? "",
  ];
  return parts.filter((p) => p !== "").join(" — ");
}

/** compareCatalogItems sorts by label, then source, then the newest version first. */
export function compareCatalogItems(a: CatalogItemSummary, b: CatalogItemSummary): number {
  const byLabel = catalogItemLabel(a).localeCompare(catalogItemLabel(b), undefined, { sensitivity: "base" });
  if (byLabel !== 0) return byLabel;
  const bySource = a.sourceRef.localeCompare(b.sourceRef);
  if (bySource !== 0) return bySource;
  return comparePluginVersions(b.version ?? "", a.version ?? "");
}

/** matchesCatalogQuery matches the query against name, display name, source, and plugin name. */
export function matchesCatalogQuery(item: CatalogItemSummary, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (q === "") return true;
  return [item.name, item.displayName ?? "", item.sourceRef, item.pluginName ?? ""].some((field) =>
    field.toLowerCase().includes(q),
  );
}

/** catalogTypeCounts counts the items of each type, sorted by the plural label. */
export function catalogTypeCounts(items: CatalogItemSummary[]): { type: CatalogItemType; count: number }[] {
  const counts = new Map<CatalogItemType, number>();
  for (const item of items) {
    counts.set(item.type, (counts.get(item.type) ?? 0) + 1);
  }
  return Array.from(counts.entries())
    .map(([type, count]) => ({ type, count }))
    .sort((a, b) => CATALOG_TYPE_PLURAL[a.type].localeCompare(CATALOG_TYPE_PLURAL[b.type]));
}

/**
 * pickerGroups partitions the filtered catalog items into the picker groups.
 * The platform group comes first, then the target namespace, then each other
 * namespace by name. Update-center versions of the platform group move to
 * their own list, so the group holds one row per platform item.
 */
export function pickerGroups(items: CatalogItemSummary[], opts: PickerOptions): PickerGroup[] {
  const filtered = items.filter(
    (ci) => matchesCatalogQuery(ci, opts.query) && (opts.type === "" || ci.type === opts.type),
  );
  if (!opts.operatorNamespace) {
    return [{ key: "all", label: "", items: [...filtered].sort(compareCatalogItems), updateCenter: [] }];
  }
  const platform: CatalogItemSummary[] = [];
  const platformUpdateCenter: CatalogItemSummary[] = [];
  const tenant: CatalogItemSummary[] = [];
  const rest = new Map<string, CatalogItemSummary[]>();
  for (const ci of filtered) {
    const ns = ci.namespace ?? "";
    if (ns === opts.operatorNamespace) {
      if (ci.sourceRef === UPDATE_CENTER_SOURCE) platformUpdateCenter.push(ci);
      else platform.push(ci);
    } else if (opts.targetNamespace && ns === opts.targetNamespace) {
      tenant.push(ci);
    } else {
      const bucket = rest.get(ns) ?? [];
      bucket.push(ci);
      rest.set(ns, bucket);
    }
  }
  const groups: PickerGroup[] = [];
  const add = (key: string, label: string, rows: CatalogItemSummary[], uc: CatalogItemSummary[] = []) => {
    if (rows.length === 0 && uc.length === 0) return;
    groups.push({
      key,
      label,
      items: [...rows].sort(compareCatalogItems),
      updateCenter: [...uc].sort(compareCatalogItems),
    });
  };
  add("__platform", `Platform / shared (${opts.operatorNamespace})`, platform, platformUpdateCenter);
  if (opts.targetNamespace && opts.targetNamespace !== opts.operatorNamespace) {
    add("__tenant", `${opts.targetNamespace} (this controller)`, tenant);
  }
  for (const ns of Array.from(rest.keys()).sort()) {
    add(ns, ns || "(no namespace)", rest.get(ns) ?? []);
  }
  return groups;
}
