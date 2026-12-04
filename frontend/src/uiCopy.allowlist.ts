// Exceptions to the UI copy rules that `uiCopy.test.ts` checks.
// Each entry names one file, the exact text, the rule id, and the reason.
// The test fails on a hit without an entry, and on an entry that matches no hit.

export interface UiCopyAllowlistEntry {
  file: string;
  text: string;
  rule: string;
  reason: string;
}

export const UI_COPY_ALLOWLIST: UiCopyAllowlistEntry[] = [
  {
    file: "components/specform/SpecEditorCard.tsx",
    text: "Spec Editor",
    rule: "title-case",
    reason: "Product name of the Spec Editor card. It keeps its case.",
  },
  {
    file: "pages/AdministrationPages.tsx",
    text: "Update Center",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/CatalogSources.tsx",
    text: "Catalog Sources",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/CatalogBrowser.tsx",
    text: "Catalog Items",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/ComposedBundles.tsx",
    text: "Composed Bundles",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/RoleBindings.tsx",
    text: "Varroa Role Bindings",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/CellTab.tsx",
    text: "Varroa Role Bindings",
    rule: "title-case",
    reason: "Link text that names the nav row. It keeps the nav case.",
  },
  {
    file: "pages/JenkinsRoleBindings.tsx",
    text: "Jenkins Role Bindings",
    rule: "title-case",
    reason: "Page title equal to the nav label. Page names keep the nav case.",
  },
  {
    file: "pages/pipelines/DismissedLine.tsx",
    text: "Failure shows in Needs attention again",
    rule: "title-case",
    reason: "Names the Overview panel title, which keeps its case.",
  },
];
