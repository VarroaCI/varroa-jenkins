import { Fragment, useState, useCallback, useEffect, useMemo, useRef, type KeyboardEvent } from "react";
import { useNavigate } from "react-router-dom";
import { controllerRoute } from "../routing";
import { parse as parseYAML } from "yaml";
import type {
  ProvisioningConfig,
  ComposedBundleSpec,
  ComposedBundle,
  ComposedInput,
  RBACGroupBinding,
  PreflightCheck,
  CatalogItemSummary,
  CatalogVariable,
  ReconciliationMode,
  PodOverrides,
  ResourceOverlay,
  OverlayResourceKind,
  PreviewResponse,
  ProbeSpec,
  ProbesSpec,
  CatalogItemType,
  ControllerClass,
} from "../types";
import { PROBE_DEFAULTS } from "../types";
import {
  getProvisioningConfig,
  getDeployableNamespaces,
  getController,
  listComposedBundles,
  listCatalogItems,
  listControllerClasses,
  previewComposedBundle,
  previewControllerOverlay,
  preflightController,
  renderController,
  createController,
  controllerEventsUrl,
  listGroups,
} from "../api/client";
import { useClusters } from "../hooks/useClusters";
import { ApiError, bffFetch } from "../hooks/useApi";
import { overlayFieldErrorFrom } from "../lib/overlay";
import { parseChecks, refusalText } from "../lib/preflightRefusal";
import { PreflightCheckList } from "../components/PreflightCheckList";
import { plural } from "../lib/plural";
import {
  CATALOG_TYPE_LABEL,
  CATALOG_TYPE_PLURAL,
  catalogItemLabel,
  catalogRowTitle,
  catalogTypeCounts,
  catalogVersionLabel,
  pickerGroups,
  type PickerGroup,
} from "../lib/catalogPicker";
import { classOptionLabel, classSettings } from "../lib/controllerClass";
import type { GroupEntry, DeployableNamespaces } from "../api/client";
import { OverlayEditor, OverlayPreview, type OverlayFieldError } from "../components/OverlayEditor";
import VersionPicker from "../components/VersionPicker";
import styles from "./ControllerWizard.module.css";

const STEPS = [
  { label: "Basics", sub: "name · namespace · version" },
  { label: "Configuration bundle", sub: "catalog items · JCasC" },
  { label: "Resources & access", sub: "size · RBAC · ingress" },
  { label: "Advanced options", sub: "power · reconciliation · overrides" },
  { label: "Review & deploy", sub: "manifest · checks" },
] as const;

const TOTAL_STEPS = STEPS.length;
const DNS1123_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

const K8S_CPU_RE = /^\d+m?$/;
const K8S_QUANTITY_RE = /^\d+(\.\d+)?(m|[kKMGTPE]i?)?$/;
const BUILTIN_ROLES = ["admin", "operator", "developer", "viewer"];
const INTEGER_RE = /^-?\d+$/;

function isValidOptionalInteger(text: string): boolean {
  return text.trim() === "" || INTEGER_RE.test(text.trim());
}

// Only returns a value when text is a valid integer; NaN/non-numeric input
// (e.g. from a stray Number(...) call) must never reach JSON.stringify, since
// it serializes to null and the Go decoder then silently zeroes the field
// instead of rejecting the request.
function parseOptionalInt(text: string): number | undefined {
  const t = text.trim();
  if (!INTEGER_RE.test(t)) return undefined;
  return Number(t);
}

function isValidOptionalYAML(text: string): boolean {
  if (!text.trim()) return true;
  try {
    parseYAML(text);
    return true;
  } catch {
    return false;
  }
}

const PROBE_KINDS = ["startup", "readiness", "liveness"] as const;
type ProbeKind = (typeof PROBE_KINDS)[number];

interface ProbeFormState {
  enabled: boolean;
  initialDelaySeconds: string;
  periodSeconds: string;
  timeoutSeconds: string;
  failureThreshold: string;
  successThreshold: string;
}

type ProbesFormState = Record<ProbeKind, ProbeFormState>;

function emptyProbeForm(spec?: ProbeSpec): ProbeFormState {
  return {
    enabled: spec?.disabled !== true,
    initialDelaySeconds: spec?.initialDelaySeconds != null ? String(spec.initialDelaySeconds) : "",
    periodSeconds: spec?.periodSeconds != null ? String(spec.periodSeconds) : "",
    timeoutSeconds: spec?.timeoutSeconds != null ? String(spec.timeoutSeconds) : "",
    failureThreshold: spec?.failureThreshold != null ? String(spec.failureThreshold) : "",
    successThreshold: spec?.successThreshold != null ? String(spec.successThreshold) : "",
  };
}

function emptyProbesForm(probes?: ProbesSpec): ProbesFormState {
  return {
    startup: emptyProbeForm(probes?.startup),
    readiness: emptyProbeForm(probes?.readiness),
    liveness: emptyProbeForm(probes?.liveness),
  };
}

function parseOptionalProbeNumber(text: string): number | undefined {
  const trimmed = text.trim();
  if (!trimmed) return undefined;
  const value = Number(trimmed);
  // Probe timing fields are *int32 server-side: reject non-integer/negative
  // input so a stray "1.5" never becomes a 400 on JSON unmarshalling.
  return Number.isInteger(value) && value >= 0 ? value : undefined;
}

function buildProbeSpec(form: ProbeFormState): ProbeSpec | undefined {
  if (!form.enabled) {
    return { disabled: true };
  }
  const probe: ProbeSpec = {};
  const initialDelaySeconds = parseOptionalProbeNumber(form.initialDelaySeconds);
  if (initialDelaySeconds !== undefined) probe.initialDelaySeconds = initialDelaySeconds;
  const periodSeconds = parseOptionalProbeNumber(form.periodSeconds);
  if (periodSeconds !== undefined) probe.periodSeconds = periodSeconds;
  const timeoutSeconds = parseOptionalProbeNumber(form.timeoutSeconds);
  if (timeoutSeconds !== undefined) probe.timeoutSeconds = timeoutSeconds;
  const failureThreshold = parseOptionalProbeNumber(form.failureThreshold);
  if (failureThreshold !== undefined) probe.failureThreshold = failureThreshold;
  const successThreshold = parseOptionalProbeNumber(form.successThreshold);
  if (successThreshold !== undefined) probe.successThreshold = successThreshold;
  return Object.keys(probe).length > 0 ? probe : undefined;
}

function buildProbesSpec(forms: ProbesFormState): ProbesSpec | undefined {
  const probes: ProbesSpec = {};
  for (const kind of PROBE_KINDS) {
    const probe = buildProbeSpec(forms[kind]);
    if (probe) {
      probes[kind] = probe;
    }
  }
  return Object.keys(probes).length > 0 ? probes : undefined;
}

function titleCaseProbe(kind: ProbeKind): string {
  return kind[0].toUpperCase() + kind.slice(1);
}

function ProbePanel({
  kind,
  form,
  onChange,
}: {
  kind: ProbeKind;
  form: ProbeFormState;
  onChange: (next: ProbeFormState) => void;
}) {
  const label = titleCaseProbe(kind);
  const defaults = PROBE_DEFAULTS[kind];
  const update = (patch: Partial<ProbeFormState>) => onChange({ ...form, ...patch });
  return (
    <div className={styles.field}>
      <div className={styles.grpRow}>
        <input
          id={`probe-${kind}-enabled`}
          type="checkbox"
          checked={form.enabled}
          onChange={(e) => update({ enabled: e.target.checked })}
        />
        <label htmlFor={`probe-${kind}-enabled`}>Enable {label.toLowerCase()} probe</label>
      </div>
      <div className={`${styles.frow3} ${styles.mt8}`}>
        <div>
          <label htmlFor={`probe-${kind}-initialDelaySeconds`}>{label} initial delay seconds</label>
          <input
            id={`probe-${kind}-initialDelaySeconds`}
            type="number"
            placeholder={String(defaults.initialDelaySeconds)}
            value={form.initialDelaySeconds}
            onChange={(e) => update({ initialDelaySeconds: e.target.value })}
            disabled={!form.enabled}
            className={styles.input}
          />
        </div>
        <div>
          <label htmlFor={`probe-${kind}-periodSeconds`}>{label} period seconds</label>
          <input
            id={`probe-${kind}-periodSeconds`}
            type="number"
            placeholder={String(defaults.periodSeconds)}
            value={form.periodSeconds}
            onChange={(e) => update({ periodSeconds: e.target.value })}
            disabled={!form.enabled}
            className={styles.input}
          />
        </div>
        <div>
          <label htmlFor={`probe-${kind}-timeoutSeconds`}>{label} timeout seconds</label>
          <input
            id={`probe-${kind}-timeoutSeconds`}
            type="number"
            placeholder={String(defaults.timeoutSeconds)}
            value={form.timeoutSeconds}
            onChange={(e) => update({ timeoutSeconds: e.target.value })}
            disabled={!form.enabled}
            className={styles.input}
          />
        </div>
      </div>
      <div className={`${styles.frow3} ${styles.mt8}`}>
        <div>
          <label htmlFor={`probe-${kind}-failureThreshold`}>{label} failure threshold</label>
          <input
            id={`probe-${kind}-failureThreshold`}
            type="number"
            placeholder={String(defaults.failureThreshold)}
            value={form.failureThreshold}
            onChange={(e) => update({ failureThreshold: e.target.value })}
            disabled={!form.enabled}
            className={styles.input}
          />
        </div>
        <div>
          <label htmlFor={`probe-${kind}-successThreshold`}>{label} success threshold</label>
          <input
            id={`probe-${kind}-successThreshold`}
            type="number"
            placeholder={String(defaults.successThreshold)}
            value={form.successThreshold}
            onChange={(e) => update({ successThreshold: e.target.value })}
            disabled={!form.enabled}
            className={styles.input}
          />
        </div>
      </div>
    </div>
  );
}

const TYPE_ICONS: Record<string, { cls: string; label: string }> = {
  jcasc: { cls: styles.tJcasc, label: "\u2699" },
  plugin: { cls: styles.tPlugin, label: "\u25C6" },
  podtemplate: { cls: styles.tPodtemplate, label: "\u2638" },
  rbac: { cls: styles.tRbac, label: "\u2687" },
  item: { cls: styles.tItem, label: "\u25CB" },
  git: { cls: styles.tGit, label: "\u2387" },
  "pipeline-template": { cls: styles.tItem, label: "\u25B6" },
};

// CatalogPickerRow is one row of the catalog picker. Every row has the same
// fields in the same columns, so a long name or version cannot move the others.
function CatalogPickerRow({ item, onPick }: { item: CatalogItemSummary; onPick: (item: CatalogItemSummary) => void }) {
  const icon = TYPE_ICONS[item.type] ?? TYPE_ICONS.item;
  return (
    <button
      type="button"
      className={`${styles.rowA}${item.valid ? "" : " " + styles.pickInvalid}`}
      aria-disabled={!item.valid || undefined}
      title={item.valid ? catalogRowTitle(item) : item.message || "This item is invalid."}
      onClick={() => {
        // An invalid item fails composition; the picker must not stage it.
        if (item.valid) onPick(item);
      }}
    >
      <span className={`${styles.tIc} ${styles.tIcSm} ${icon.cls}`} aria-hidden="true">
        {icon.label}
      </span>
      <span className={styles.rName}>{catalogItemLabel(item)}</span>
      <span className={styles.rMeta}>
        <span className={styles.rSrc}>
          {`${CATALOG_TYPE_LABEL[item.type] ?? item.type} \u00B7 ${item.sourceRef}`}
        </span>
        <span className={styles.nsSlot}>
          <span className={styles.nsBadge}>{item.namespace}</span>
        </span>
      </span>
      <span className={styles.rVer}>{item.valid ? catalogVersionLabel(item) : "Invalid"}</span>
    </button>
  );
}

// CatalogPickerGroup renders one picker group: its header, its rows, and the
// update-center fold of the platform group.
function CatalogPickerGroup({
  group,
  shown,
  onToggleFold,
  foldDisabled,
  onPick,
}: {
  group: PickerGroup;
  shown: boolean;
  onToggleFold: () => void;
  foldDisabled: boolean;
  onPick: (item: CatalogItemSummary) => void;
}) {
  const ucPlugins = new Set(group.updateCenter.map((i) => i.pluginName || i.name)).size;
  return (
    <div data-testid={`picker-group-${group.key}`}>
      <div className={styles.pickerGroupHead}>
        <span>{group.label}</span>
        <span className={styles.pickerGroupCount}>{group.items.length + group.updateCenter.length}</span>
      </div>
      {group.items.map((ci) => (
        <CatalogPickerRow key={`${ci.namespace}/${ci.sourceRef}/${ci.name}/${ci.version ?? ""}`} item={ci} onPick={onPick} />
      ))}
      {group.updateCenter.length > 0 && (
        <>
          <button
            type="button"
            className={styles.pickerFold}
            aria-expanded={shown}
            disabled={foldDisabled}
            onClick={onToggleFold}
          >
            <span className={styles.pickerFoldCaret} aria-hidden="true">
              {shown ? "\u25BE" : "\u25B8"}
            </span>
            Update-center plugins
            <span className={styles.pickerGroupCount}>
              {`${plural(ucPlugins, "plugin", "plugins")} \u00B7 ${plural(group.updateCenter.length, "version", "versions")}`}
            </span>
          </button>
          {shown &&
            group.updateCenter.map((ci) => (
              <CatalogPickerRow key={`${ci.namespace}/${ci.sourceRef}/${ci.name}/${ci.version ?? ""}`} item={ci} onPick={onPick} />
            ))}
        </>
      )}
    </div>
  );
}

const TIMELINE_STEPS = [
  { event: "provisioning.started", label: "Provisioning", sub: "StatefulSet · PVC · init script · agent RBAC" },
  { event: "provisioning.completed", label: "Bundle delivered", sub: "composed JCasC + plugins mounted, vars resolved" },
  { event: "connected", label: "Mite handshake", sub: "bootstrap token → mTLS cert → command stream" },
  { event: "connected-done", label: "Connected", sub: "heartbeats streaming · Jenkins ready" },
];

// ClassListState is the controller classes of one cluster. A list from another
// cluster never answers for the current one.
type ClassListState =
  | { cluster: string; status: "loading" }
  | { cluster: string; status: "ready"; items: ControllerClass[] }
  | { cluster: string; status: "failed" };

// One listed bundle variable. The list can hold a repeated key or no key while
// a person edits, so the rows become an object only for a request.
// The id is the React key, so a removal does not move the focus to another row.
interface VariableRow {
  id: number;
  key: string;
  value: string;
}

let lastVariableRowId = 0;
const newVariableRow = (key: string, value: string): VariableRow => ({ id: ++lastVariableRowId, key, value });

const repeatedKeyMessage = (key: string) => `"${key}" is already set. Give each variable its own key.`;

// The server trims a variable name, so two keys that differ only in outer
// spaces are one variable.
const variablesOf = (rows: VariableRow[]): Record<string, string> =>
  Object.fromEntries(rows.map((r) => [r.key.trim(), r.value]));

const setVariable = (rows: VariableRow[], key: string, value: string): VariableRow[] => {
  const idx = rows.findIndex((r) => r.key.trim() === key);
  if (idx < 0) return [...rows, newVariableRow(key, value)];
  return rows.map((r, i) => (i === idx ? { ...r, value } : r));
};

export interface WizardDraft {
  cluster: string;
  name: string;
  namespace: string;
  version: string;
  description: string;
  bundleMode: "existing" | "compose" | "none";
  existingBundleName: string | null;
  existingBundleNamespace: string;
  composeSpec: ComposedBundleSpec | null;
  composeVariables: VariableRow[];
  cpu: string;
  memory: string;
  storage: string;
  ingressHost: string;
  ingressMode: "" | "subdomain" | "path";
  ingressTlsSecretName: string;
  ingressAnnotations: Record<string, string>;
  ingressClassName: string;
  rbacGroups: RBACGroupBinding[];
  config: ProvisioningConfig | null;
  powerState: "" | "Stopped";
  reconciliationMode: ReconciliationMode | "";
  reconciliationInterval: string;
  reconciliationMaxDeferSeconds: string;
  reconciliationDrainTimeoutSeconds: string;
  reconciliationRolloutWave: string;
  miteCpu: string;
  miteMemory: string;
  miteImage: string;
  miteImagePullPolicy: string;
  className: string;
  backupEnabled: boolean;
  backupSchedule: string;
  backupRetentionDays: string;
  probes: ProbesFormState;
  podOverridesText: string;
  resourceOverlay: ResourceOverlay;
}

const EMPTY_DRAFT: WizardDraft = {
  cluster: "",
  name: "",
  namespace: "",
  version: "",
  description: "",
  bundleMode: "existing",
  existingBundleName: null,
  existingBundleNamespace: "",
  composeSpec: null,
  composeVariables: [],
  cpu: "",
  memory: "",
  storage: "",
  ingressHost: "",
  ingressMode: "",
  ingressTlsSecretName: "",
  ingressAnnotations: {},
  ingressClassName: "",
  rbacGroups: [],
  config: null,
  powerState: "",
  reconciliationMode: "",
  reconciliationInterval: "",
  reconciliationMaxDeferSeconds: "",
  reconciliationDrainTimeoutSeconds: "",
  reconciliationRolloutWave: "",
  miteCpu: "",
  miteMemory: "",
  miteImage: "",
  miteImagePullPolicy: "",
  className: "",
  backupEnabled: false,
  backupSchedule: "",
  backupRetentionDays: "",
  probes: emptyProbesForm(),
  podOverridesText: "",
  resourceOverlay: {},
};

export default function ControllerWizard() {
  const navigate = useNavigate();
  const { data: clusters, isError: clustersError } = useClusters();
  const activeClusters = clusters?.filter((c) => c.state === "active");
  const [step, setStep] = useState(1);
  const [draft, setDraft] = useState<WizardDraft>(EMPTY_DRAFT);
  const [configLoading, setConfigLoading] = useState(true);
  const [deployableNs, setDeployableNs] = useState<DeployableNamespaces | null>(null);
  const [bundles, setBundles] = useState<ComposedBundle[]>([]);
  const [bundleSearch, setBundleSearch] = useState("");
  const [groups, setGroups] = useState<GroupEntry[]>([]);
  const [nameCollision, setNameCollision] = useState(false);
  const [previewOutput, setPreviewOutput] = useState<string>("");
  const [previewError, setPreviewError] = useState<string | null>(null);
  const [unresolvedVars, setUnresolvedVars] = useState<string[]>([]);
  const [previewMissing, setPreviewMissing] = useState<string[]>([]);
  const [previewDrifted, setPreviewDrifted] = useState<string[]>([]);
  const [previewWarnings, setPreviewWarnings] = useState<string[]>([]);
  const [previewFaults, setPreviewFaults] = useState<string[]>([]);
  // The draft fields that the shown preview result belongs to.
  const [previewedFor, setPreviewedFor] = useState<Pick<WizardDraft, "composeSpec" | "cluster" | "namespace"> | null>(null);
  const [preflightChecks, setPreflightChecks] = useState<PreflightCheck[]>([]);
  const [preflightLoading, setPreflightLoading] = useState(false);
  const [deploying, setDeploying] = useState(false);
  const [deployed, setDeployed] = useState(false);
  const [deployError, setDeployError] = useState<string | null>(null);
  const [timelineIdx, setTimelineIdx] = useState(-1);
  const [catalogItems, setCatalogItems] = useState<CatalogItemSummary[]>([]);
  const [catalogOperatorNs, setCatalogOperatorNs] = useState<string>("");
  const [catalogSearch, setCatalogSearch] = useState("");
  const [catalogType, setCatalogType] = useState<CatalogItemType | "">("");
  const [ucOpen, setUcOpen] = useState(false);
  const [showCatalogPicker, setShowCatalogPicker] = useState(false);
  const [classList, setClassList] = useState<ClassListState | null>(null);
  const [showGitForm, setShowGitForm] = useState(false);
  const [gitUrl, setGitUrl] = useState("");
  const [gitPath, setGitPath] = useState("");
  const [gitRevision, setGitRevision] = useState("");
  const [groupTypeahead, setGroupTypeahead] = useState("");
  const [showGroupDropdown, setShowGroupDropdown] = useState(false);

  const [overlayPreview, setOverlayPreview] = useState<PreviewResponse | null>(null);
  const [overlayPreviewError, setOverlayPreviewError] = useState<string | null>(null);
  const [overlayFieldError, setOverlayFieldError] = useState<OverlayFieldError | null>(null);
  const [overlayPreviewing, setOverlayPreviewing] = useState(false);
  const [annotationKeyDraft, setAnnotationKeyDraft] = useState("");
  const [annotationValueDraft, setAnnotationValueDraft] = useState("");
  // The text of the blank variable row. It is not in the draft until a commit.
  const [variableKeyDraft, setVariableKeyDraft] = useState("");
  const [variableValueDraft, setVariableValueDraft] = useState("");
  const variableKeyRef = useRef<HTMLInputElement>(null);

  const updateDraft = useCallback((patch: Partial<WizardDraft>) => {
    setDraft((prev) => ({ ...prev, ...patch }));
  }, []);

  // The picker groups read the search and the type filter of this render.
  // Until the operator namespace is known, the groups hold one ungrouped list.
  const catalogGroups = useMemo(
    () =>
      pickerGroups(catalogItems, {
        operatorNamespace: catalogOperatorNs,
        targetNamespace: draft.namespace,
        query: catalogSearch,
        type: catalogType,
      }),
    [catalogItems, catalogOperatorNs, draft.namespace, catalogSearch, catalogType],
  );
  const catalogFilterActive = catalogSearch.trim() !== "" || catalogType !== "";

  // The class list of the draft cluster. A failed read falls back to a text field.
  useEffect(() => {
    const cluster = draft.cluster;
    if (!cluster) return;
    let cancelled = false;
    setClassList({ cluster, status: "loading" });
    listControllerClasses(cluster)
      .then((items) => {
        if (cancelled) return;
        const sorted = [...items].sort((a, b) => a.metadata.name.localeCompare(b.metadata.name));
        setClassList({ cluster, status: "ready", items: sorted });
      })
      .catch(() => {
        if (!cancelled) setClassList({ cluster, status: "failed" });
      });
    return () => {
      cancelled = true;
    };
  }, [draft.cluster]);

  // The list counts only when it belongs to the draft cluster. A stale answer
  // from a previous cluster reads as loading.
  const classItems =
    classList && classList.cluster === draft.cluster && classList.status === "ready" ? classList.items : null;
  const classFailed = classList !== null && classList.cluster === draft.cluster && classList.status === "failed";
  const chosenClass = classItems?.find((c) => c.metadata.name === draft.className);
  // A chosen class that the loaded list does not hold blocks Continue.
  const classMissing = classItems !== null && draft.className !== "" && !chosenClass;

  // A request holds one value for each key. A repeated key or an empty key
  // blocks the preview and each later step, so no value is lost without notice.
  // The typed key of the blank row counts, because these actions add it.
  const typedVariableKey = variableKeyDraft.trim();
  const variableKeys = draft.composeVariables.map((r) => r.key.trim());
  if (typedVariableKey) variableKeys.push(typedVariableKey);
  const repeatedVariableKey = variableKeys.find((k, i) => k !== "" && variableKeys.indexOf(k) !== i);
  let variableKeyError = "";
  if (repeatedVariableKey !== undefined) {
    variableKeyError = repeatedKeyMessage(repeatedVariableKey);
  } else if (variableKeys.includes("")) {
    variableKeyError = "A variable has no key. Enter a key or remove the variable.";
  }
  const variableKeyInvalid = (key: string) =>
    repeatedVariableKey !== undefined ? key.trim() === repeatedVariableKey : key.trim() === "";

  const canProceed = useCallback((): boolean => {
    switch (step) {
      case 1:
        return DNS1123_RE.test(draft.name) && draft.namespace.trim().length > 0 && draft.cluster.trim().length > 0;
      case 2:
        if (draft.bundleMode === "existing") return draft.existingBundleName !== null;
        if (draft.bundleMode === "compose") return (draft.composeSpec?.inputs?.length ?? 0) > 0 && !variableKeyError;
        return true;
      case 3:
        return (
          K8S_CPU_RE.test(draft.cpu.trim()) &&
          K8S_QUANTITY_RE.test(draft.memory.trim()) &&
          K8S_QUANTITY_RE.test(draft.storage.trim())
        );
      case 4:
        return (
          isValidOptionalYAML(draft.podOverridesText) &&
          isValidOptionalInteger(draft.reconciliationMaxDeferSeconds) &&
          isValidOptionalInteger(draft.reconciliationDrainTimeoutSeconds) &&
          isValidOptionalInteger(draft.reconciliationRolloutWave) &&
          isValidOptionalInteger(draft.backupRetentionDays) &&
          !classMissing
        );
      case 5:
        return preflightChecks.length > 0 && !preflightChecks.some((c) => c.status === "fail");
      default:
        return false;
    }
  }, [step, draft, preflightChecks, classMissing, variableKeyError]);

  const canProceedForStep = useCallback(
    (s: number): boolean => {
      switch (s) {
        case 1:
          return DNS1123_RE.test(draft.name) && draft.namespace.trim().length > 0 && draft.cluster.trim().length > 0;
        case 2:
          if (draft.bundleMode === "existing") return draft.existingBundleName !== null;
          if (draft.bundleMode === "compose") return (draft.composeSpec?.inputs?.length ?? 0) > 0 && !variableKeyError;
          return true;
        case 3:
          return draft.cpu.trim().length > 0 && draft.memory.trim().length > 0 && draft.storage.trim().length > 0;
        case 4:
          return !classMissing;
        default:
          return true;
      }
    },
    [draft, classMissing, variableKeyError]
  );

  // Moves the pair of the blank variable row into the draft. Returns the
  // variables with that pair, because the draft of this render does not hold it.
  // A repeated key gets its own row, so the listed value stays.
  const commitTypedVariable = (): VariableRow[] => {
    if (!typedVariableKey) return draft.composeVariables;
    const composeVariables = [...draft.composeVariables, newVariableRow(typedVariableKey, variableValueDraft)];
    updateDraft({ composeVariables });
    setVariableKeyDraft("");
    setVariableValueDraft("");
    return composeVariables;
  };

  const updateVariableRow = (idx: number, patch: Partial<VariableRow>) =>
    updateDraft({ composeVariables: draft.composeVariables.map((r, i) => (i === idx ? { ...r, ...patch } : r)) });

  // The focus goes to the blank key field. A repeated Enter then removes no other row.
  const removeVariableRow = (idx: number) => {
    updateDraft({ composeVariables: draft.composeVariables.filter((_, i) => i !== idx) });
    variableKeyRef.current?.focus();
  };

  const addTypedVariable = () => {
    commitTypedVariable();
    variableKeyRef.current?.focus();
  };

  // An Enter of an input method editor confirms its text. It adds no variable.
  const addOnEnter = (e: KeyboardEvent) => {
    if (e.key === "Enter" && !e.nativeEvent.isComposing) addTypedVariable();
  };

  const handleNext = () => {
    commitTypedVariable();
    if (step < TOTAL_STEPS) setStep((s) => s + 1);
  };

  const handleBack = () => {
    if (step > 1) setStep((s) => s - 1);
  };

  const canReachStep = useCallback(
    (n: number): boolean => {
      if (n <= step) return true;
      for (let s = step; s < n; s++) {
        if (!canProceedForStep(s)) return false;
      }
      return true;
    },
    [step, canProceedForStep]
  );

  const goStep = (n: number) => {
    if (n < 1 || n > TOTAL_STEPS) return;
    if (!canReachStep(n)) return;
    commitTypedVariable();
    setStep(n);
  };

  useEffect(() => {
    let cancelled = false;
    const cluster = draft.cluster || "core";
    getProvisioningConfig(cluster)
      .then((cfg) => {
        if (cancelled) return;
        setDraft((prev) => ({
          ...prev,
          config: cfg,
          version: prev.version || cfg.defaultVersion,
        }));
      })
      .catch(() => {})
      .finally(() => {
        if (!cancelled) setConfigLoading(false);
      });

    listComposedBundles(cluster)
      .then((data) => {
        if (!cancelled) setBundles(data.items ?? []);
      })
      .catch(() => {});

    listGroups()
      .then((data) => {
        if (!cancelled) setGroups(data);
      })
      .catch(() => {});

    listCatalogItems(cluster, {})
      .then((data) => {
        if (cancelled) return;
        // A bundle refuses a groovy item, so the picker does not offer it.
        setCatalogItems((data.items ?? []).filter((i) => i.type !== "groovy"));
        setCatalogOperatorNs(data.operatorNamespace ?? "");
      })
      .catch(() => {});

    return () => {
      cancelled = true;
    };
  }, [draft.cluster]);

  // Seed cluster from useClusters when it resolves; only active clusters.
  useEffect(() => {
    if (activeClusters && !draft.cluster) {
      const h = activeClusters.find((c) => c.core);
      if (h) {
        setDraft((prev) => ({ ...prev, cluster: h.name }));
      }
    }
  }, [activeClusters, draft.cluster]);

  // Fetch deployable namespaces when cluster changes.
  useEffect(() => {
    if (!draft.cluster) return;
    let cancelled = false;
    setDeployableNs(null); // disable the field while loading
    getDeployableNamespaces(draft.cluster)
      .then((dns) => {
        if (cancelled) return;
        setDeployableNs(dns);
        // Reseed on cluster switch: keep a still-valid selection; replace an
        // empty or now-invalid one. Freeform text survives when allowed.
        setDraft((prev) => {
          const keep = prev.namespace !== "" &&
            (dns.allowFreeform || dns.namespaces.includes(prev.namespace));
          return keep ? prev : { ...prev, namespace: dns.defaultNamespace };
        });
      })
      .catch(() => {
        if (!cancelled) {
          setDeployableNs({ namespaces: [], defaultNamespace: "", allowFreeform: false, degraded: true });
        }
      });
    return () => {
      cancelled = true;
    };
  }, [draft.cluster]);

  // The check reads the cluster, namespace, and name of this render.
  // The cleanup drops the answer of a check that a newer value replaced.
  useEffect(() => {
    const cluster = draft.cluster;
    const namespace = draft.namespace;
    const name = draft.name;
    setNameCollision(false);
    if (!cluster || !namespace || !DNS1123_RE.test(name)) return;
    let cancelled = false;
    const timer = setTimeout(() => {
      getController(cluster, name, namespace)
        .then(() => {
          if (!cancelled) setNameCollision(true);
        })
        .catch(() => {
          if (!cancelled) setNameCollision(false);
        });
    }, 400);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [draft.cluster, draft.namespace, draft.name]);

  const filteredBundles = useMemo(() => {
    if (!bundleSearch.trim()) return bundles;
    const q = bundleSearch.toLowerCase();
    return bundles.filter(
      (b) =>
        b.metadata.name.toLowerCase().includes(q) ||
        (b.spec.displayName ?? "").toLowerCase().includes(q)
    );
  }, [bundles, bundleSearch]);

  const filteredGroups = useMemo(() => {
    if (!groupTypeahead.trim()) return groups;
    const q = groupTypeahead.toLowerCase();
    return groups.filter((g) => g.name.toLowerCase().includes(q));
  }, [groups, groupTypeahead]);

  const derivedHost = useMemo(() => {
    if (draft.ingressHost.trim()) return draft.ingressHost;
    // Path mode routes through the dashboard's own host — the BFF rejects any
    // other value — so the subdomain derivation never applies to it.
    if (draft.ingressMode === "path") return draft.config?.dashboardHost ?? "";
    const root = draft.config?.rootDomain;
    if (draft.name && root) return `${draft.name}.${root}`;
    return "";
  }, [draft.name, draft.ingressHost, draft.ingressMode, draft.config]);

  // A result for other inputs, another cluster, or another namespace is out of
  // date, also when its answer arrives after the change.
  const previewCurrent =
    previewedFor !== null &&
    previewedFor.composeSpec === draft.composeSpec &&
    previewedFor.cluster === draft.cluster &&
    previewedFor.namespace === draft.namespace;

  const handlePreviewBundle = async () => {
    if (!draft.composeSpec) return;
    const { composeSpec, cluster, namespace } = draft;
    const allVariables = commitTypedVariable();
    setPreviewError(null);
    setPreviewOutput("");
    setUnresolvedVars([]);
    setPreviewMissing([]);
    setPreviewDrifted([]);
    setPreviewWarnings([]);
    setPreviewFaults([]);
    try {
      // The compose counts a variable with an empty value as set. Leave it out,
      // so the preview still reports it. The create sends it.
      const variables = Object.fromEntries(Object.entries(variablesOf(allVariables)).filter(([, v]) => v !== ""));
      const result = await previewComposedBundle(cluster || "core", namespace || "default", { ...composeSpec, variables });
      const combined = [
        result.jenkinsYaml && `# --- jenkins.yaml ---\n${result.jenkinsYaml}`,
        result.pluginsYaml && `# --- plugins.yaml ---\n${result.pluginsYaml}`,
        result.itemsYaml && `# --- items.yaml ---\n${result.itemsYaml}`,
        result.rbacYaml && `# --- rbac.yaml ---\n${result.rbacYaml}`,
      ]
        .filter(Boolean)
        .join("\n\n");
      setPreviewOutput(combined || "(empty)");
      // client.ts already normalizes an absent list to [].
      setPreviewMissing(result.missing);
      setPreviewDrifted(result.drifted);
      setPreviewWarnings(result.warnings ?? []);
      setPreviewFaults(result.errors ?? []);
      if ((result as unknown as Record<string, unknown>).unresolvedVariables) {
        setUnresolvedVars((result as unknown as Record<string, unknown>).unresolvedVariables as string[]);
      }
    } catch (e: unknown) {
      setPreviewError(e instanceof Error ? e.message : "Preview failed");
    }
    setPreviewedFor({ composeSpec, cluster, namespace });
  };

  const addComposeInput = (item: CatalogItemSummary) => {
    const input: ComposedInput = {
      itemRef: { name: item.name, namespace: item.namespace },
    };
    setDraft((prev) => ({
      ...prev,
      composeSpec: {
        ...(prev.composeSpec ?? {}),
        inputs: [...(prev.composeSpec?.inputs ?? []), input],
      },
    }));
    setShowCatalogPicker(false);
    setCatalogSearch("");
    setCatalogType("");
    setUcOpen(false);
  };

  const addGitInput = () => {
    if (!gitUrl.trim()) return;
    const input: ComposedInput = {
      gitSource: {
        repoURL: gitUrl.trim(),
        path: gitPath.trim() || "/",
        ...(gitRevision.trim() ? { revision: gitRevision.trim() } : {}),
      },
    };
    setDraft((prev) => ({
      ...prev,
      composeSpec: {
        ...(prev.composeSpec ?? {}),
        inputs: [...(prev.composeSpec?.inputs ?? []), input],
      },
    }));
    setShowGitForm(false);
    setGitUrl("");
    setGitPath("");
    setGitRevision("");
  };

  const removeComposeInput = (idx: number) => {
    setDraft((prev) => ({
      ...prev,
      composeSpec: {
        ...(prev.composeSpec ?? {}),
        inputs: (prev.composeSpec?.inputs ?? []).filter((_, i) => i !== idx),
      },
    }));
  };

  const addRbacGroup = (groupName: string) => {
    if (draft.rbacGroups.some((g) => g.name === groupName)) return;
    setDraft((prev) => ({
      ...prev,
      rbacGroups: [...prev.rbacGroups, { name: groupName, role: "viewer" }],
    }));
    setGroupTypeahead("");
    setShowGroupDropdown(false);
  };

  const removeRbacGroup = (idx: number) => {
    setDraft((prev) => ({
      ...prev,
      rbacGroups: prev.rbacGroups.filter((_, i) => i !== idx),
    }));
  };

  const updateRbacRole = (idx: number, role: string) => {
    setDraft((prev) => ({
      ...prev,
      rbacGroups: prev.rbacGroups.map((g, i) => (i === idx ? { ...g, role } : g)),
    }));
  };

  const addIngressAnnotation = () => {
    const key = annotationKeyDraft.trim();
    if (!key) return;
    setDraft((prev) => ({
      ...prev,
      ingressAnnotations: { ...prev.ingressAnnotations, [key]: annotationValueDraft },
    }));
    setAnnotationKeyDraft("");
    setAnnotationValueDraft("");
  };

  const removeIngressAnnotation = (key: string) => {
    setDraft((prev) => {
      const next = { ...prev.ingressAnnotations };
      delete next[key];
      return { ...prev, ingressAnnotations: next };
    });
  };

  // Explicit "Preview merge" button — unlike ControllerDetail's debounced live
  // preview, the wizard's controller doesn't exist yet, so there's no "live"
  // baseline to diff against; always preview against the base (overlay-stripped)
  // rendering.
  const handlePreviewOverlay = useCallback(async () => {
    setOverlayFieldError(null);
    setOverlayPreviewError(null);
    let podOverrides: PodOverrides | undefined;
    if (draft.podOverridesText.trim()) {
      try {
        podOverrides = parseYAML(draft.podOverridesText) as PodOverrides;
      } catch (e) {
        setOverlayFieldError({
          field: "podOverrides",
          message: `invalid YAML: ${e instanceof Error ? e.message : "parse error"}`,
        });
        return;
      }
    }
    setOverlayPreviewing(true);
    try {
      const res = await previewControllerOverlay(draft.cluster, draft.namespace, draft.name, {
        podOverrides,
        resourceOverlay: draft.resourceOverlay,
        baseline: "base",
      });
      setOverlayPreview(res);
    } catch (e) {
      // A 400 answer names the request field that did not parse. The reason
      // goes under that field. Any other failure shows the server text.
      const fieldError =
        e instanceof ApiError && e.status === 400 ? overlayFieldErrorFrom(e.serverMessage) : null;
      if (fieldError) {
        setOverlayFieldError(fieldError);
      } else if (e instanceof ApiError) {
        setOverlayPreviewError(e.serverMessage || e.message);
      } else {
        setOverlayPreviewError(e instanceof Error ? e.message : "preview failed");
      }
    } finally {
      setOverlayPreviewing(false);
    }
  }, [draft.cluster, draft.namespace, draft.name, draft.podOverridesText, draft.resourceOverlay]);

  const handleRunPreflight = useCallback(async () => {
    setPreflightLoading(true);
    const body = buildSubmitBody();
    try {
      const result = await preflightController(draft.cluster, draft.namespace, body);
      setPreflightChecks(result.checks ?? []);
    } catch (e: unknown) {
      setPreflightChecks([]);
    } finally {
      setPreflightLoading(false);
    }
  }, [draft]);

  useEffect(() => {
    if (step === 5) {
      handleRunPreflight();
    }
  }, [step]);

  const buildSubmitBody = (): Record<string, unknown> => {
    const ingressSpec: Record<string, unknown> = {};
    if (draft.ingressHost) ingressSpec.host = draft.ingressHost;
    else if (draft.ingressMode === "path" && draft.config?.dashboardHost) ingressSpec.host = draft.config.dashboardHost;
    if (draft.ingressMode) ingressSpec.mode = draft.ingressMode;
    if (draft.ingressTlsSecretName.trim()) ingressSpec.tlsSecretName = draft.ingressTlsSecretName.trim();
    if (draft.ingressClassName.trim()) ingressSpec.ingressClassName = draft.ingressClassName.trim();
    if (Object.keys(draft.ingressAnnotations).length > 0) ingressSpec.annotations = draft.ingressAnnotations;

    const reconciliationPolicy: Record<string, unknown> = {};
    if (draft.reconciliationMode) reconciliationPolicy.mode = draft.reconciliationMode;
    if (draft.reconciliationInterval.trim()) reconciliationPolicy.interval = draft.reconciliationInterval.trim();
    const maxDeferSeconds = parseOptionalInt(draft.reconciliationMaxDeferSeconds);
    if (maxDeferSeconds !== undefined) reconciliationPolicy.maxDeferSeconds = maxDeferSeconds;
    const drainTimeoutSeconds = parseOptionalInt(draft.reconciliationDrainTimeoutSeconds);
    if (drainTimeoutSeconds !== undefined) reconciliationPolicy.drainTimeoutSeconds = drainTimeoutSeconds;
    const rolloutWave = parseOptionalInt(draft.reconciliationRolloutWave);
    if (rolloutWave !== undefined) reconciliationPolicy.rolloutWave = rolloutWave;

    const miteSpec: Record<string, unknown> = {};
    if (draft.miteCpu.trim() || draft.miteMemory.trim()) {
      miteSpec.resources = {
        requests: {
          ...(draft.miteCpu.trim() ? { cpu: draft.miteCpu.trim() } : {}),
          ...(draft.miteMemory.trim() ? { memory: draft.miteMemory.trim() } : {}),
        },
      };
    }
    if (draft.miteImage.trim()) {
      miteSpec.image = draft.miteImage.trim();
    }
    if (draft.miteImagePullPolicy) {
      miteSpec.imagePullPolicy = draft.miteImagePullPolicy;
    }

    const backupSpec: Record<string, unknown> = {};
    if (draft.backupEnabled) backupSpec.enabled = true;
    if (draft.backupSchedule.trim()) backupSpec.schedule = draft.backupSchedule.trim();
    const retentionDays = parseOptionalInt(draft.backupRetentionDays);
    if (retentionDays !== undefined) backupSpec.retentionDays = retentionDays;

    const resourceOverlay: ResourceOverlay = {};
    if (draft.resourceOverlay.statefulSet?.trim()) resourceOverlay.statefulSet = draft.resourceOverlay.statefulSet;
    if (draft.resourceOverlay.service?.trim()) resourceOverlay.service = draft.resourceOverlay.service;
    if (draft.resourceOverlay.ingress?.trim()) resourceOverlay.ingress = draft.resourceOverlay.ingress;

    let podOverrides: PodOverrides | undefined;
    if (draft.podOverridesText.trim()) {
      try {
        // YAML is a JSON superset, so this accepts both JSON and YAML input.
        podOverrides = parseYAML(draft.podOverridesText) as PodOverrides;
      } catch {
        // Surfaced as a field error in the Advanced options step; omitted here.
      }
    }

    const probes = buildProbesSpec(draft.probes);

    const body: Record<string, unknown> = {
      apiVersion: "varroa.dev/v1alpha1",
      kind: "Controller",
      metadata: {
        name: draft.name,
        namespace: draft.namespace,
      },
      spec: {
        ...(draft.version ? { version: draft.version } : {}),
        ...(draft.bundleMode === "existing" && draft.existingBundleName
          ? { composedBundleRef: { name: draft.existingBundleName, namespace: draft.existingBundleNamespace } }
          : {}),
        resources: {
          requests: {
            ...(draft.cpu ? { cpu: draft.cpu } : {}),
            ...(draft.memory ? { memory: draft.memory } : {}),
          },
        },
        persistence: {
          size: draft.storage,
        },
        ...(Object.keys(ingressSpec).length > 0 ? { ingressSpec } : {}),
        ...(draft.rbacGroups.length > 0
          ? { rbacSpec: { groups: draft.rbacGroups } }
          : {}),
        ...(draft.powerState ? { powerState: draft.powerState } : {}),
        ...(draft.className ? { className: draft.className } : {}),
        ...(Object.keys(reconciliationPolicy).length > 0 ? { reconciliationPolicy } : {}),
        ...(Object.keys(miteSpec).length > 0 ? { miteSpec } : {}),
        ...(Object.keys(backupSpec).length > 0 ? { backupSpec } : {}),
        ...(podOverrides ? { podOverrides } : {}),
        ...(probes ? { probes } : {}),
        ...(Object.keys(resourceOverlay).length > 0 ? { resourceOverlay } : {}),
      },
    };
    if (draft.bundleMode === "compose" && draft.composeSpec) {
      body["bundle"] = {
        ...draft.composeSpec,
        variables: variablesOf(draft.composeVariables),
      };
    }
    return body;
  };

  const handleDeploy = async () => {
    if (deploying || deployed) return;
    setDeploying(true);
    setDeployError(null);
    try {
      const body = buildSubmitBody();
      await createController(draft.cluster, draft.namespace, {
        metadata: { name: draft.name },
        spec: (body["spec"] as Record<string, unknown>) ?? {},
        ...(body["bundle"] ? { bundle: body["bundle"] as ComposedBundleSpec } : {}),
      });
      setDeployed(true);
      setTimelineIdx(0);

      const baseUrl = controllerEventsUrl(draft.cluster, draft.namespace, draft.name);
      // Mint a short-lived, scoped stream ticket instead of putting a session token
      // in the URL. EventSource cannot set an Authorization header.
      const { ticket } = await bffFetch<{ ticket: string; expiresInSeconds: number }>(
        "/stream/ticket",
        { method: "POST", body: JSON.stringify({ scope: `controller:${draft.cluster}/${draft.namespace}/${draft.name}` }) },
      );
      const sep = baseUrl.includes("?") ? "&" : "?";
      const es = new EventSource(`${baseUrl}${sep}ticket=${encodeURIComponent(ticket)}`);
      es.onmessage = (event) => {
        try {
          const data = JSON.parse(event.data);
          if (data.event === "provisioning.started") setTimelineIdx((prev) => Math.max(prev, 1));
          if (data.event === "provisioning.completed") setTimelineIdx((prev) => Math.max(prev, 2));
          if (data.event === "connected") setTimelineIdx((prev) => Math.max(prev, 3));
          if (data.event === "phase" && data.phase === "Connected") setTimelineIdx((prev) => Math.max(prev, 4));
          if (data.event === "provisioning.failed") {
            setDeployError(data.reason || data.message || "Provisioning failed");
            es.close();
          }
        } catch {
          // ignore parse errors
        }
      };
      es.onerror = () => {
        es.close();
      };
      setTimeout(() => es.close(), 120000);
    } catch (e: unknown) {
      // A refused create carries its preflight checks. The review list shows them,
      // and a failed check disables Deploy.
      const checks = parseChecks(e);
      if (checks.length > 0) setPreflightChecks(checks);
      setDeployError(refusalText(e));
    } finally {
      setDeploying(false);
    }
  };

  const handleDownloadYaml = async () => {
    try {
      const y = await renderController(draft.cluster, draft.namespace, buildSubmitBody());
      const blob = new Blob([y], { type: "application/yaml" });
      const a = document.createElement("a");
      a.href = URL.createObjectURL(blob);
      a.download = `${draft.name}.yaml`;
      a.click();
    } catch {
      // ignore
    }
  };

  const resolveCatalogItem = (
    ref: { name: string; namespace?: string },
  ): CatalogItemSummary | undefined => {
    if (ref.namespace) {
      return catalogItems.find(
        (ci) => ci.name === ref.name && ci.namespace === ref.namespace,
      );
    }
    // Unset ref: mirror backend S1 order — draft's target namespace first, then operator namespace.
    const targetNs = draft.namespace;
    return (
      catalogItems.find(
        (ci) => ci.name === ref.name && ci.namespace === targetNs,
      ) ??
      (catalogOperatorNs
        ? catalogItems.find(
            (ci) => ci.name === ref.name && ci.namespace === catalogOperatorNs,
          )
        : undefined) ??
      catalogItems.find((ci) => ci.name === ref.name)
    );
  };

  // Resolves an unresolved ${var} name to the CatalogVariable that declares
  // it, by iterating draft.composeSpec.inputs in array order (the order the
  // user added inputs — stable/deterministic) and searching each resolved
  // item summary's variables for a name match. First match wins on duplicates;
  // this only decides which widget shape renders, never which value wins —
  // the wire-level rawVars precedence in composer.go is unaffected.
  const declaredVar = (name: string): CatalogVariable | undefined => {
    for (const input of draft.composeSpec?.inputs ?? []) {
      if (!input.itemRef) continue;
      const item = resolveCatalogItem(input.itemRef);
      const match = item?.variables?.find((v) => v.name === name);
      if (match) return match;
    }
    return undefined;
  };

  const hasFail = preflightChecks.some((c) => c.status === "fail");

  if (configLoading) {
    return (
      <div className={styles.page}>
        <div className={styles.loading}>Loading configuration...</div>
      </div>
    );
  }

  return (
    <div className={styles.page}>
      <button className={styles.backLink} onClick={() => navigate("/controllers")}>
        &larr; Back to controllers
      </button>

      <div className={styles.pageHead}>
        <div>
          <div className={styles.pageTitle}>New controller</div>
        </div>
        <span className={styles.note}>
          Creates a <span className={styles.mono}>varroa.dev/v1alpha1 · Controller</span> resource
        </span>
      </div>

      <div className={styles.stepper}>
        {STEPS.map((s, i) => {
          const n = i + 1;
          const isOn = n === step;
          const isDone = n < step;
          const reachable = canReachStep(n);
          return (
            <div className={styles.stepTrack} key={n} style={{ flex: i < TOTAL_STEPS - 1 ? 1 : "none" }}>
              <button
                className={`${styles.step} ${isOn ? styles.stepOn : ""} ${isDone ? styles.stepDone : ""}`}
                onClick={() => goStep(n)}
                disabled={!reachable}
                aria-disabled={!reachable}
                title={reachable ? undefined : "Complete previous steps first"}
              >
                <span className={styles.hex}>
                  <svg viewBox="0 0 32 32">
                    <polygon points="16,2 28,9 28,23 16,30 4,23 4,9" />
                  </svg>
                  <span className={styles.hexIndex}>{isDone ? "\u2713" : n}</span>
                </span>
                <div>
                  <div className={styles.sLabel}>{s.label}</div>
                  <div className={styles.sSub}>{s.sub}</div>
                </div>
              </button>
              {i < TOTAL_STEPS - 1 && (
                <div className={`${styles.stepLine} ${isDone ? styles.stepLineDone : ""}`} />
              )}
            </div>
          );
        })}
      </div>

      <div className={`${styles.wizard} ${step === 5 ? styles.wizardWithRail : styles.wizardSolo}`}>
        <div className={styles.card}>
          {/* === STEP 1: BASICS === */}
          {step === 1 && (
            <div className={styles.pane}>
              <div className={styles.paneTitle}>Basics</div>

              {clustersError || (clusters && clusters.length === 0) ? (
                <div className={styles.errorBanner}>
                  Cluster information is unavailable.
                </div>
              ) : null}

              {clusters && clusters.length >= 2 ? (
                <div className={styles.field}>
                  <label>Cluster</label>
                  <select
                    className={styles.select}
                    value={draft.cluster}
                    onChange={(e) => updateDraft({ cluster: e.target.value })}
                  >
                    {clusters
                      .filter((c) => c.healthy && c.state === "active")
                      .map((c) => (
                        <option key={c.name} value={c.name}>
                          {c.core ? `${c.name} (core)` : c.name}
                        </option>
                      ))}
                  </select>
                </div>
              ) : null}

              <div className={styles.frow}>
                <div className={styles.field}>
                  <label>
                    Controller name <span className={styles.req}>*</span>
                  </label>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="tenant-web-builds"
                    value={draft.name}
                    onChange={(e) => {
                      const v = e.target.value.trim().toLowerCase();
                      updateDraft({ name: v });
                    }}
                    spellCheck={false}
                  />
                  <div className={styles.hint}>Lowercase DNS-1123 name.</div>
                  {nameCollision && (
                    <div className={styles.collisionWarn}>
                      A controller with this name already exists in {draft.namespace || "this namespace"}.
                    </div>
                  )}
                </div>
                <div className={styles.field}>
                  <label>
                    Namespace <span className={styles.req}>*</span>
                  </label>
                  {deployableNs?.degraded && (
                    <div className={styles.warnBanner}>
                      Cluster {draft.cluster} is unreachable. Deploy can fail until it reconnects.
                    </div>
                  )}
                  {deployableNs?.allowFreeform ? (
                    <>
                      <input
                        className={`${styles.input} ${styles.inputMono}`}
                        placeholder="varroa-tenants"
                        value={draft.namespace}
                        onChange={(e) => {
                          updateDraft({ namespace: e.target.value.trim() });
                        }}
                        list="deployable-ns-suggestions"
                      />
                      {deployableNs.namespaces.length > 0 && (
                        <datalist id="deployable-ns-suggestions">
                          {deployableNs.namespaces.map((ns) => (
                            <option key={ns} value={ns} />
                          ))}
                        </datalist>
                      )}
                    </>
                  ) : (
                    <>
                      <select
                        className={styles.select}
                        value={draft.namespace}
                        onChange={(e) => {
                          updateDraft({ namespace: e.target.value });
                        }}
                        disabled={!deployableNs || deployableNs.namespaces.length === 0}
                      >
                        {(deployableNs?.namespaces ?? []).length === 0 ? (
                          <option value="">—</option>
                        ) : (
                          (deployableNs?.namespaces ?? []).map((ns) => (
                            <option key={ns} value={ns}>
                              {ns}
                            </option>
                          ))
                        )}
                      </select>
                      {deployableNs && deployableNs.namespaces.length === 0 && (
                        <div className={`${styles.muted} ${styles.mutedNotice}`}>
                          You are not authorized to create controllers in any namespace.
                        </div>
                      )}
                    </>
                  )}
                </div>
              </div>

              <div className={styles.field}>
                <label>Jenkins version</label>
                <VersionPicker
                  versions={draft.config?.versions ?? []}
                  value={draft.version}
                  onChange={(v) => updateDraft({ version: v })}
                />
              </div>

              <div className={styles.field}>
                <label>
                  Description <span className={`${styles.muted} ${styles.medium}`}>(optional)</span>
                </label>
                <input
                  className={styles.input}
                  placeholder="CI for the web frontend tenant"
                  value={draft.description}
                  onChange={(e) => updateDraft({ description: e.target.value })}
                />
              </div>

              <div className={styles.paneFoot}>
                <span className={`${styles.muted} ${styles.stepCount}`}>
                  Step 1 of {TOTAL_STEPS}
                </span>
                <span className={styles.spacer} />
                <button className={`${styles.btn} ${styles.btnPrimary}`} disabled={!canProceed()} onClick={handleNext}>
                  Continue to bundle
                </button>
              </div>
            </div>
          )}

          {/* === STEP 2: BUNDLE === */}
          {step === 2 && (
            <div className={styles.pane}>
              <div className={styles.paneTitle}>Configuration bundle</div>

              <div className={styles.bundleModeRow}>
                <div className={styles.seg}>
                  <button
                    className={draft.bundleMode === "existing" ? styles.segBtnOn : ""}
                    onClick={() => updateDraft({ bundleMode: "existing", composeSpec: null })}
                  >
                    Use existing
                  </button>
                  <button
                    className={draft.bundleMode === "compose" ? styles.segBtnOn : ""}
                    onClick={() =>
                      updateDraft({
                        bundleMode: "compose",
                        existingBundleName: null,
                        existingBundleNamespace: "",
                        composeSpec: draft.composeSpec ?? { inputs: [] },
                      })
                    }
                  >
                    Compose new
                  </button>
                  <button
                    className={draft.bundleMode === "none" ? styles.segBtnOn : ""}
                    onClick={() => updateDraft({ bundleMode: "none", existingBundleName: null, existingBundleNamespace: "", composeSpec: null })}
                  >
                    None
                  </button>
                </div>
              </div>

              {draft.bundleMode === "existing" && (
                <div>
                  <div className={styles.field}>
                    <input
                      className={styles.input}
                      placeholder="Search bundles..."
                      value={bundleSearch}
                      onChange={(e) => setBundleSearch(e.target.value)}
                    />
                  </div>
                  <div className={styles.bundleGrid}>
                    {filteredBundles.map((b) => {
                      const hash = b.status?.resolvedHash ?? "";
                      const shortHash = hash ? hash.slice(0, 7) : "\u2014";
                      const summary = b.status?.inputSummary;
                      return (
                        <div
                          key={b.metadata.name}
                          className={`${styles.bundleCard} ${draft.existingBundleName === b.metadata.name ? styles.bundleCardOn : ""}`}
                          onClick={() => updateDraft({ existingBundleName: b.metadata.name, existingBundleNamespace: b.metadata.namespace })}
                        >
                          {draft.existingBundleName === b.metadata.name && <span className={styles.oCheck}>&#10003;</span>}
                          <div className={styles.bCardTop}>
                            <div className={styles.bCardIc}>&#9670;</div>
                            <div>
                              <div className={styles.bCardName}>{b.spec.displayName || b.metadata.name}</div>
                              <div className={styles.bCardNs}>{b.metadata.namespace}</div>
                            </div>
                          </div>
                          <div className={styles.bCardDesc}>{b.spec.description || ""}</div>
                          <div className={styles.bCardFoot}>
                            <span className={styles.hash}>
                              {b.status?.phase === "Ready" ? "Ready" : b.status?.phase ?? "Pending"}
                            </span>
                            <span className={styles.hash}>rev {shortHash}</span>
                            {summary && summary.length > 0 && (
                              <div className={styles.bCardInputs}>
                                {summary.slice(0, 4).map((s, i) => {
                                  const icon = TYPE_ICONS[s.type] ?? TYPE_ICONS.git;
                                  return (
                                    <i key={i} className={icon.cls}>
                                      {icon.label}
                                    </i>
                                  );
                                })}
                                {summary.length > 4 && (
                                  <span className={styles.bCardInputsMore}>+{summary.length - 4}</span>
                                )}
                              </div>
                            )}
                          </div>
                        </div>
                      );
                    })}
                  </div>
                  {filteredBundles.length === 0 && (
                    <div className={`${styles.muted} ${styles.emptyState}`}>
                      No bundles. Compose one in Catalog.
                    </div>
                  )}
                </div>
              )}

              {draft.bundleMode === "compose" && (
                <div>
                  <div className={styles.field}>
                    <label>Bundle inputs</label>
                    <div className={styles.composeList}>
                      {(draft.composeSpec?.inputs ?? []).map((input, idx) => {
                        if (input.itemRef) {
                          const item = resolveCatalogItem(input.itemRef);
                          const type = item?.type ?? "item";
                          const icon = TYPE_ICONS[type] ?? TYPE_ICONS.item;
                          return (
                            <div key={idx} className={styles.inputRow}>
                              <span className={styles.drag}>&#8942;&#8942;</span>
                              <span className={`${styles.tIc} ${icon.cls}`}>{icon.label}</span>
                              <div>
                                <div className={styles.iName}>
                                  {item?.displayName || input.itemRef.name}
                                  {input.itemRef.namespace && (
                                    <span className={styles.nsBadge}>{input.itemRef.namespace}</span>
                                  )}
                                </div>
                                <div className={styles.iSub}>
                                  {type} {item?.version ? `· ${item.version}` : ""}
                                </div>
                              </div>
                              <span className={styles.iKind}>catalog item</span>
                              <button className={styles.rm} onClick={() => removeComposeInput(idx)} title="Remove">
                                &#10005;
                              </button>
                            </div>
                          );
                        }
                        if (input.gitSource) {
                          return (
                            <div key={idx} className={styles.inputRow}>
                              <span className={styles.drag}>&#8942;&#8942;</span>
                              <span className={`${styles.tIc} ${TYPE_ICONS.git.cls}`}>{TYPE_ICONS.git.label}</span>
                              <div>
                                <div className={styles.iName}>{input.gitSource.repoURL}</div>
                                <div className={styles.iSub}>
                                  {input.gitSource.path} · {input.gitSource.revision ?? "main"}
                                </div>
                              </div>
                              <span className={styles.iKind}>git source</span>
                              <button className={styles.rm} onClick={() => removeComposeInput(idx)} title="Remove">
                                &#10005;
                              </button>
                            </div>
                          );
                        }
                        return null;
                      })}
                    </div>
                    <div className={styles.addRow}>
                      <button className={styles.dashedBtn} onClick={() => setShowCatalogPicker(!showCatalogPicker)}>
                        &#xFF0B; Add catalog item
                      </button>
                      <button className={styles.dashedBtn} onClick={() => setShowGitForm(!showGitForm)}>
                        &#x2387; Add git source
                      </button>
                    </div>
                    {showCatalogPicker && (
                      <div className={styles.catalogPicker}>
                        <div className={styles.pickerBar}>
                          <input
                            placeholder="Search name or source"
                            aria-label="Search catalog items"
                            value={catalogSearch}
                            onChange={(e) => setCatalogSearch(e.target.value)}
                            className={styles.input}
                          />
                          <select
                            aria-label="Item type"
                            value={catalogType}
                            onChange={(e) => setCatalogType(e.target.value as CatalogItemType | "")}
                            className={`${styles.select} ${styles.pickerTypeSelect}`}
                          >
                            <option value="">All types ({catalogItems.length})</option>
                            {catalogTypeCounts(catalogItems).map((t) => (
                              <option key={t.type} value={t.type}>
                                {CATALOG_TYPE_PLURAL[t.type]} ({t.count})
                              </option>
                            ))}
                          </select>
                        </div>
                        <div className={styles.pickerList}>
                          {catalogGroups.map((group) => (
                            <CatalogPickerGroup
                              key={group.key}
                              group={group}
                              shown={ucOpen || catalogFilterActive}
                              foldDisabled={catalogFilterActive}
                              onToggleFold={() => setUcOpen((o) => !o)}
                              onPick={addComposeInput}
                            />
                          ))}
                          {catalogGroups.length === 0 && (
                            <div className={`${styles.muted} ${styles.emptyState}`}>No catalog item matches.</div>
                          )}
                        </div>
                      </div>
                    )}
                    {showGitForm && (
                      <div className={styles.gitForm}>
                        <div className={styles.field}>
                          <label>Repo URL</label>
                          <input className={`${styles.input} ${styles.inputMono}`} value={gitUrl} onChange={(e) => setGitUrl(e.target.value)} placeholder="git@github.com:acme/tenant-jenkins" />
                        </div>
                        <div className={styles.gitFormRow}>
                          <div className={`${styles.field} ${styles.grow}`}>
                            <label>Path</label>
                            <input className={`${styles.input} ${styles.inputMono}`} value={gitPath} onChange={(e) => setGitPath(e.target.value)} placeholder="/" />
                          </div>
                          <div className={`${styles.field} ${styles.grow}`}>
                            <label>Revision (optional)</label>
                            <input className={`${styles.input} ${styles.inputMono}`} value={gitRevision} onChange={(e) => setGitRevision(e.target.value)} placeholder="main" />
                          </div>
                        </div>
                        <button className={`${styles.btn} ${styles.addButton}`} onClick={addGitInput}>
                          Add
                        </button>
                        <button className={`${styles.btn} ${styles.btnGhost}`} onClick={() => setShowGitForm(false)}>
                          Cancel
                        </button>
                      </div>
                    )}
                  </div>

                  <div className={styles.field}>
                    <label>
                      Bundle variables{" "}
                      <span className={`${styles.muted} ${styles.medium}`}>
                        (Varroa sets <span className={styles.mono}>varroa_*</span>)
                      </span>
                    </label>
                    <div className={styles.vars}>
                      {draft.composeVariables.map((row, idx) => (
                        <div key={row.id} className={styles.varRow}>
                          <input
                            value={row.key}
                            onChange={(e) => updateVariableRow(idx, { key: e.target.value })}
                            aria-invalid={variableKeyInvalid(row.key) || undefined}
                            placeholder="key"
                            spellCheck={false}
                          />
                          <input
                            value={row.value}
                            onChange={(e) => updateVariableRow(idx, { value: e.target.value })}
                            placeholder="value"
                            spellCheck={false}
                          />
                          <button
                            className={styles.rm}
                            onClick={() => removeVariableRow(idx)}
                          >
                            &#10005;
                          </button>
                        </div>
                      ))}
                      <div className={styles.varRow}>
                        <input
                          ref={variableKeyRef}
                          value={variableKeyDraft}
                          onChange={(e) => setVariableKeyDraft(e.target.value)}
                          aria-invalid={(typedVariableKey !== "" && variableKeyInvalid(typedVariableKey)) || undefined}
                          placeholder="key"
                          spellCheck={false}
                          onKeyDown={addOnEnter}
                        />
                        <input
                          value={variableValueDraft}
                          onChange={(e) => setVariableValueDraft(e.target.value)}
                          placeholder="value"
                          spellCheck={false}
                          onKeyDown={addOnEnter}
                        />
                        <button
                          className={styles.varAdd}
                          title="Add variable"
                          aria-label="Add variable"
                          disabled={!variableKeyDraft.trim()}
                          onClick={addTypedVariable}
                        >
                          +
                        </button>
                      </div>
                    </div>
                    {variableKeyError && (
                      <div className={styles.inlineError} role="alert">{variableKeyError}</div>
                    )}
                  </div>

                  <div className={styles.previewAction}>
                    <button
                      className={`${styles.btn} ${styles.btnSm}`}
                      disabled={variableKeyError !== ""}
                      onClick={handlePreviewBundle}
                    >
                      Preview merged JCasC
                    </button>
                  </div>

                  {previewCurrent && previewError && <div className={styles.errorBanner} role="alert">{previewError}</div>}

                  {previewCurrent && previewFaults.length > 0 && (
                    <div className={styles.errorBanner} role="alert">
                      {previewFaults.map((text, i) => (
                        <div key={i}>{text}</div>
                      ))}
                    </div>
                  )}

                  {previewCurrent && previewMissing.length > 0 && (
                    <div className={styles.errorBanner}>Missing items: {previewMissing.join(", ")}</div>
                  )}

                  {previewCurrent && previewDrifted.length > 0 && (
                    <div className={styles.warnBanner}>Drifted items: {previewDrifted.join(", ")}</div>
                  )}

                  {previewCurrent && previewWarnings.length > 0 && (
                    <div className={styles.warnBanner}>
                      {previewWarnings.map((w, i) => (
                        <div key={i}>{w}</div>
                      ))}
                    </div>
                  )}

                  {previewCurrent && previewOutput && (
                    <div className={styles.previewOutput}>
                      <div className={styles.yaml}>{previewOutput}</div>
                    </div>
                  )}

                  {unresolvedVars.length > 0 && (
                    <div className={styles.field}>
                      <label>Unresolved variables (required)</label>
                      <div className={styles.unresolvedList}>
                        {unresolvedVars.map((v) => {
                          const decl = declaredVar(v);
                          const effectiveType = decl?.type || "string";
                          const rows = draft.composeVariables.filter((r) => r.key.trim() === v);
                          const value = rows[0]?.value ?? "";
                          // With two rows of this key, the field cannot know which row it edits.
                          const lock = rows.length > 1 ? { disabled: true, title: repeatedKeyMessage(v) } : {};
                          const setValue = (val: string) =>
                            updateDraft({ composeVariables: setVariable(draft.composeVariables, v, val) });

                          if (decl && effectiveType === "boolean") {
                            return (
                              <label
                                key={v}
                                className={`${styles.unresolvedPill} ${styles.varPill}`}
                              >
                                <input
                                  type="checkbox"
                                  {...lock}
                                  checked={value === "true"}
                                  onChange={(e) => setValue(e.target.checked ? "true" : "false")}
                                />
                                {v}
                              </label>
                            );
                          }

                          if (decl && effectiveType === "credentials") {
                            return (
                              <span
                                key={v}
                                className={`${styles.unresolvedPill} ${styles.varPill}`}
                              >
                                {v}
                                <input
                                  className={`${styles.input} ${styles.varInput160}`}
                                  {...lock}
                                  value={value}
                                  onChange={(e) => setValue(e.target.value)}
                                  placeholder="Jenkins credentials ID"
                                />
                              </span>
                            );
                          }

                          if (
                            decl &&
                            decl.allowedValues &&
                            decl.allowedValues.length > 0 &&
                            (effectiveType === "string" || effectiveType === "number")
                          ) {
                            return (
                              <span
                                key={v}
                                className={`${styles.unresolvedPill} ${styles.varPill}`}
                              >
                                {v}
                                <select
                                  className={`${styles.input} ${styles.varInput140}`}
                                  {...lock}
                                  value={value}
                                  onChange={(e) => setValue(e.target.value)}
                                >
                                  <option value="" disabled>
                                    select…
                                  </option>
                                  {decl.allowedValues.map((av) => (
                                    <option key={av} value={av}>
                                      {av}
                                    </option>
                                  ))}
                                </select>
                              </span>
                            );
                          }

                          if (decl && effectiveType === "number") {
                            return (
                              <span
                                key={v}
                                className={`${styles.unresolvedPill} ${styles.varPill}`}
                              >
                                {v}
                                <input
                                  type="number"
                                  {...lock}
                                  className={`${styles.input} ${styles.varInput100}`}
                                  value={value}
                                  onChange={(e) => setValue(e.target.value)}
                                />
                              </span>
                            );
                          }

                          // No declared match, or a declared plain string with no
                          // allowedValues — existing raw key/value fallback, unchanged.
                          return (
                            <span
                              key={v}
                              className={`${styles.unresolvedPill} ${styles.varPill} ${styles.varPillClickable}`}
                              onClick={() => {
                                if (!value) setValue("");
                              }}
                            >
                              {v} &#x2795;
                            </span>
                          );
                        })}
                      </div>
                    </div>
                  )}

                  <div className={styles.mergeNote}>
                    Saves as ComposedBundle <span className={styles.mono}>{draft.name || "controller"}-bundle</span> in{" "}
                    <span className={styles.mono}>{draft.namespace || "default"}</span>
                  </div>
                </div>
              )}

              {draft.bundleMode === "none" && (
                <div className={`${styles.muted} ${styles.emptyState}`}>
                  The controller uses the built-in starter bundle.
                </div>
              )}

              <div className={styles.paneFoot}>
                <button className={`${styles.btn} ${styles.btnGhost}`} onClick={handleBack}>
                  &larr; Back
                </button>
                <span className={`${styles.muted} ${styles.stepCount}`}>
                  Step 2 of {TOTAL_STEPS}
                </span>
                <span className={styles.spacer} />
                <button className={`${styles.btn} ${styles.btnPrimary}`} disabled={!canProceed()} onClick={handleNext}>
                  Continue to resources
                </button>
              </div>
            </div>
          )}

          {/* === STEP 3: RESOURCES & ACCESS === */}
          {step === 3 && (
            <div className={styles.pane}>
              <div className={styles.paneTitle}>Resources &amp; access</div>

              {draft.config?.sizePresets && draft.config.sizePresets.length > 0 && (
                <div className={styles.field}>
                  <label>Controller size</label>
                  <div className={styles.optGrid}>
                    {draft.config.sizePresets.map((sp) => {
                      const selected =
                        draft.cpu === sp.cpu && draft.memory === sp.memory && draft.storage === sp.storage;
                      return (
                        <div
                          key={sp.name}
                          className={`${styles.opt} ${selected ? styles.optOn : ""}`}
                          onClick={() =>
                            updateDraft({ cpu: sp.cpu, memory: sp.memory, storage: sp.storage })
                          }
                        >
                          <span className={styles.oCheck}>&#10003;</span>
                          <div className={styles.oName}>{sp.name}</div>
                          <div className={`${styles.oSub} ${styles.mono}`}>
                            {sp.cpu} cpu · {sp.memory} · {sp.storage}
                          </div>
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}

              <div className={styles.frow3}>
                <div className={styles.field}>
                  <label>CPU</label>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="2"
                    value={draft.cpu}
                    onChange={(e) => updateDraft({ cpu: e.target.value })}
                  />
                </div>
                <div className={styles.field}>
                  <label>Memory</label>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="4Gi"
                    value={draft.memory}
                    onChange={(e) => updateDraft({ memory: e.target.value })}
                  />
                </div>
                <div className={styles.field}>
                  <label>Storage</label>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="20Gi"
                    value={draft.storage}
                    onChange={(e) => updateDraft({ storage: e.target.value })}
                  />
                </div>
              </div>

              <div className={styles.field}>
                <label>Routing mode</label>
                <div className={styles.optGrid}>
                  {[
                    { value: "" as const, label: "Subdomain (default)", sub: "name.rootDomain" },
                    { value: "path" as const, label: "Path-based", sub: "shared host, /jenkins/<ns>/<name>" },
                  ].map((opt) => (
                    <div
                      key={opt.value || "subdomain"}
                      className={`${styles.opt} ${draft.ingressMode === opt.value ? styles.optOn : ""}`}
                      onClick={() => updateDraft({ ingressMode: opt.value })}
                    >
                      <span className={styles.oCheck}>&#10003;</span>
                      <div className={styles.oName}>{opt.label}</div>
                      <div className={`${styles.oSub} ${styles.mono}`}>{opt.sub}</div>
                    </div>
                  ))}
                </div>
              </div>

              <div className={styles.field}>
                <label>Ingress host</label>
                <input
                  className={`${styles.input} ${styles.inputMono}`}
                  placeholder={derivedHost || "auto-derived"}
                  value={draft.ingressHost}
                  onChange={(e) => updateDraft({ ingressHost: e.target.value.trim() })}
                />
                {draft.ingressMode === "path" ? (
                  <div className={styles.hint}>
                    {draft.config?.dashboardHost ? (
                      <>
                        Path mode uses the dashboard host{" "}
                        <span className={styles.hash}>{draft.config.dashboardHost}</span>. Leave blank
                        to use it.
                      </>
                    ) : (
                      <>
                        Path mode needs the shared brood dashboard host. Ask your cluster admin for it.
                      </>
                    )}{" "}
                    The path prefix{" "}
                    <span className={styles.hash}>/jenkins/{draft.namespace || "ns"}/{draft.name || "name"}</span>.
                  </div>
                ) : (
                  <div className={styles.hint}>
                    Leave blank for{" "}
                    <span className={styles.hash}>{draft.name || "name"}.{draft.config?.rootDomain || "..."}</span>
                  </div>
                )}
              </div>

              <div className={styles.field}>
                <label>TLS secret name (optional)</label>
                <input
                  className={`${styles.input} ${styles.inputMono}`}
                  placeholder="e.g. jenkins-tls"
                  value={draft.ingressTlsSecretName}
                  onChange={(e) => updateDraft({ ingressTlsSecretName: e.target.value })}
                />
              </div>

              <div className={styles.field}>
                <label>RBAC groups</label>
                {draft.rbacGroups.map((g, idx) => {
                  const groupInfo = groups.find((gr) => gr.name === g.name);
                  const memberCount = groupInfo?.memberCount;
                  return (
                    <div key={idx} className={styles.grpRow}>
                      <span className={styles.gIc}>&#x2687;</span>
                      <b>{g.name}</b>
                      {memberCount !== undefined && memberCount === 0 && (
                        <span className={styles.warnInline} title="No members seen yet">
                          &#x26A0; no members seen yet
                        </span>
                      )}
                      <select
                        className={styles.grpSelect}
                        value={g.role}
                        onChange={(e) => updateRbacRole(idx, e.target.value)}
                      >
                        {BUILTIN_ROLES.map((r) => (
                          <option key={r} value={r}>
                            {r}
                          </option>
                        ))}
                      </select>
                      <button className={styles.rm} onClick={() => removeRbacGroup(idx)} title="Remove">
                        &#10005;
                      </button>
                    </div>
                  );
                })}
                <div className={styles.addRow}>
                  <div className={`${styles.typeaheadWrap} ${styles.typeaheadGrow}`}>
                    <input
                      className={`${styles.input} ${styles.dashedBtn} ${styles.typeaheadButton}`}
                      placeholder="+ Add group (type to search)"
                      value={groupTypeahead}
                      onChange={(e) => {
                        setGroupTypeahead(e.target.value);
                        setShowGroupDropdown(true);
                      }}
                      onFocus={() => setShowGroupDropdown(true)}
                      onBlur={() => setTimeout(() => setShowGroupDropdown(false), 200)}
                    />
                    {showGroupDropdown && filteredGroups.length > 0 && (
                      <div className={styles.typeaheadOptions}>
                        {filteredGroups
                          .filter((g) => !draft.rbacGroups.some((rg) => rg.name === g.name))
                          .slice(0, 10)
                          .map((g) => (
                            <div
                              key={g.name}
                              className={styles.typeaheadOption}
                              onMouseDown={() => addRbacGroup(g.name)}
                            >
                              <span>&#x2687;</span>
                              <span>{g.name}</span>
                              <span className={styles.memberCount}>
                                {g.memberCount ?? "?"} members
                              </span>
                            </div>
                          ))}
                      </div>
                    )}
                  </div>
                </div>
                <div className={`${styles.hint} ${styles.mt8}`}>
                  Varroa adds <span className={styles.mono}>varroa:system-mite</span> and the built-in roles.
                </div>
              </div>

              <div className={styles.paneFoot}>
                <button className={`${styles.btn} ${styles.btnGhost}`} onClick={handleBack}>
                  &larr; Back
                </button>
                <span className={`${styles.muted} ${styles.stepCount}`}>
                  Step 3 of {TOTAL_STEPS}
                </span>
                <span className={styles.spacer} />
                <button className={`${styles.btn} ${styles.btnPrimary}`} disabled={!canProceed()} onClick={handleNext}>
                  Continue to advanced options
                </button>
              </div>
            </div>
          )}

          {/* === STEP 4: ADVANCED OPTIONS === */}
          {step === 4 && (
            <div className={styles.pane}>
              <div className={styles.paneTitle}>Advanced options</div>

              <div className={styles.field}>
                <label>Ingress class name (optional)</label>
                <input
                  className={`${styles.input} ${styles.inputMono}`}
                  placeholder="cluster default"
                  value={draft.ingressClassName}
                  onChange={(e) => updateDraft({ ingressClassName: e.target.value })}
                />
              </div>

              <div className={styles.field}>
                <label>Ingress annotations</label>
                {Object.entries(draft.ingressAnnotations).map(([k, v]) => (
                  <div key={k} className={styles.grpRow}>
                    <span className={styles.mono}>{k}</span>
                    <span className={styles.muted}>=</span>
                    <span className={styles.mono}>{v}</span>
                    <button className={styles.rm} onClick={() => removeIngressAnnotation(k)} title="Remove">
                      &#10005;
                    </button>
                  </div>
                ))}
                <div className={styles.addRow}>
                  <input
                    className={`${styles.input} ${styles.inputMono} ${styles.grow}`}
                    placeholder="annotation key"
                    value={annotationKeyDraft}
                    onChange={(e) => setAnnotationKeyDraft(e.target.value)}
                  />
                  <input
                    className={`${styles.input} ${styles.inputMono} ${styles.grow}`}
                    placeholder="value"
                    value={annotationValueDraft}
                    onChange={(e) => setAnnotationValueDraft(e.target.value)}
                  />
                  <button className={`${styles.btn} ${styles.btnGhost}`} onClick={addIngressAnnotation}>
                    + Add
                  </button>
                </div>
                <div className={styles.hint}>
                  This controller&apos;s value wins over the cluster default for the same key.
                </div>
              </div>

              <div className={styles.field}>
                <label>Power state</label>
                <select
                  className={styles.input}
                  value={draft.powerState}
                  onChange={(e) => updateDraft({ powerState: e.target.value as WizardDraft["powerState"] })}
                >
                  <option value="">Running (default)</option>
                  <option value="Stopped">Stopped</option>
                </select>
              </div>

              <div className={styles.field}>
                <label>Reconciliation policy</label>
                <div className={styles.frow3}>
                  <select
                    className={styles.input}
                    value={draft.reconciliationMode}
                    onChange={(e) =>
                      updateDraft({ reconciliationMode: e.target.value as WizardDraft["reconciliationMode"] })
                    }
                  >
                    <option value="">Mode: cluster default</option>
                    <option value="automatic">automatic</option>
                    <option value="manual">manual</option>
                    <option value="idle">idle</option>
                  </select>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="interval, e.g. 30s"
                    value={draft.reconciliationInterval}
                    onChange={(e) => updateDraft({ reconciliationInterval: e.target.value })}
                  />
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="rolloutWave"
                    value={draft.reconciliationRolloutWave}
                    onChange={(e) => updateDraft({ reconciliationRolloutWave: e.target.value })}
                  />
                </div>
                <div className={`${styles.frow3} ${styles.mt8}`}>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="maxDeferSeconds"
                    value={draft.reconciliationMaxDeferSeconds}
                    onChange={(e) => updateDraft({ reconciliationMaxDeferSeconds: e.target.value })}
                  />
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="drainTimeoutSeconds"
                    value={draft.reconciliationDrainTimeoutSeconds}
                    onChange={(e) => updateDraft({ reconciliationDrainTimeoutSeconds: e.target.value })}
                  />
                </div>
                {!isValidOptionalInteger(draft.reconciliationRolloutWave) ||
                !isValidOptionalInteger(draft.reconciliationMaxDeferSeconds) ||
                !isValidOptionalInteger(draft.reconciliationDrainTimeoutSeconds) ? (
                  <div className={styles.inlineError}>
                    rolloutWave, maxDeferSeconds, and drainTimeoutSeconds must be whole numbers
                  </div>
                ) : null}
              </div>

              <div className={styles.field}>
                <label htmlFor="wizard-class-name">Controller class</label>
                {classFailed ? (
                  <>
                    <input
                      id="wizard-class-name"
                      className={`${styles.input} ${styles.inputMono}`}
                      placeholder="class name (optional)"
                      value={draft.className}
                      onChange={(e) => updateDraft({ className: e.target.value.trim() })}
                    />
                    <div className={styles.hint}>
                      Varroa cannot list the classes of cluster {draft.cluster}. Type a class name, or leave the field empty.
                    </div>
                  </>
                ) : (
                  <>
                    <select
                      id="wizard-class-name"
                      className={styles.select}
                      disabled={classItems === null || (classItems.length === 0 && !classMissing)}
                      value={draft.className}
                      onChange={(e) => updateDraft({ className: e.target.value })}
                    >
                      <option value="">Default (no class)</option>
                      {classMissing && (
                        <option value={draft.className}>{draft.className} (not on this cluster)</option>
                      )}
                      {(classItems ?? []).map((c) => (
                        <option key={c.metadata.name} value={c.metadata.name}>
                          {classOptionLabel(c)}
                        </option>
                      ))}
                    </select>
                    {classItems === null && <div className={styles.hint}>Loading classes…</div>}
                    {classItems !== null && classItems.length === 0 && !classMissing && (
                      <div className={styles.hint}>No controller class exists on cluster {draft.cluster}.</div>
                    )}
                    {classMissing && (
                      <div className={styles.inlineError}>
                        This class is not on cluster {draft.cluster}. Choose a listed class or Default to continue.
                      </div>
                    )}
                    {chosenClass && (
                      <>
                        <dl className={styles.classSets}>
                          {classSettings(chosenClass.spec).map((s) => (
                            <Fragment key={s.field}>
                              <dt>{s.field}</dt>
                              <dd>
                                {s.value}
                                {s.replacedByWizard && (
                                  <span className={styles.classReplaced}>step 3 value replaces it</span>
                                )}
                              </dd>
                            </Fragment>
                          ))}
                        </dl>
                        {classSettings(chosenClass.spec).some((s) => s.replacedByWizard) && (
                          <div className={styles.hint}>
                            Step 3 sets CPU, memory, and storage for this controller. Those values replace the class
                            resources and storage.
                          </div>
                        )}
                      </>
                    )}
                    {draft.className === "" && (
                      <div className={styles.hint}>
                        The controller takes the cluster provisioning defaults.
                      </div>
                    )}
                  </>
                )}
              </div>

              <div className={styles.field}>
                <label>Mite sidecar (optional)</label>
                <div className={styles.frow}>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="image (optional)"
                    value={draft.miteImage}
                    onChange={(e) => updateDraft({ miteImage: e.target.value })}
                  />
                  <select
                    className={styles.select}
                    value={draft.miteImagePullPolicy}
                    onChange={(e) => updateDraft({ miteImagePullPolicy: e.target.value })}
                  >
                    <option value="">Unset (default)</option>
                    <option value="Always">Always</option>
                    <option value="Never">Never</option>
                    <option value="IfNotPresent">IfNotPresent</option>
                  </select>
                </div>
                <div className={styles.frow}>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="cpu"
                    value={draft.miteCpu}
                    onChange={(e) => updateDraft({ miteCpu: e.target.value })}
                  />
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="memory"
                    value={draft.miteMemory}
                    onChange={(e) => updateDraft({ miteMemory: e.target.value })}
                  />
                </div>
              </div>

              <div className={styles.field}>
                <label>Backup</label>
                <div className={styles.grpRow}>
                  <input
                    type="checkbox"
                    aria-label="Enable backup"
                    checked={draft.backupEnabled}
                    onChange={(e) => updateDraft({ backupEnabled: e.target.checked })}
                  />
                  <span>Enabled</span>
                </div>
                <div className={`${styles.frow3} ${styles.mt8}`}>
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="schedule, e.g. 0 2 * * *"
                    value={draft.backupSchedule}
                    onChange={(e) => updateDraft({ backupSchedule: e.target.value })}
                  />
                  <input
                    className={`${styles.input} ${styles.inputMono}`}
                    placeholder="retentionDays"
                    value={draft.backupRetentionDays}
                    onChange={(e) => updateDraft({ backupRetentionDays: e.target.value })}
                  />
                </div>
                {!isValidOptionalInteger(draft.backupRetentionDays) ? (
                  <div className={styles.inlineError}>retentionDays must be a whole number</div>
                ) : null}
              </div>

              <details open className={styles.field}>
                <summary className={styles.detailsSummary}>Health probes</summary>
                <div className={`${styles.muted} ${styles.probeDescription}`}>
                  Leave a field blank to keep its default.
                </div>
                {PROBE_KINDS.map((kind) => (
                  <ProbePanel
                    key={kind}
                    kind={kind}
                    form={draft.probes[kind]}
                    onChange={(next) => updateDraft({ probes: { ...draft.probes, [kind]: next } })}
                  />
                ))}
              </details>

              <div className={styles.field}>
                <label>Resource overrides (optional)</label>
                <OverlayEditor
                  values={{
                    statefulSet: draft.resourceOverlay.statefulSet ?? "",
                    service: draft.resourceOverlay.service ?? "",
                    ingress: draft.resourceOverlay.ingress ?? "",
                  }}
                  onChange={(key: OverlayResourceKind, value: string) =>
                    updateDraft({ resourceOverlay: { ...draft.resourceOverlay, [key]: value } })
                  }
                  podOverridesText={draft.podOverridesText}
                  onPodOverridesChange={(value: string) => updateDraft({ podOverridesText: value })}
                  fieldError={
                    overlayFieldError ??
                    (!isValidOptionalYAML(draft.podOverridesText)
                      ? { field: "podOverrides", message: "invalid YAML" }
                      : null)
                  }
                  warnings={overlayPreview?.warnings}
                />
                <div className={styles.mt12}>
                  <button
                    className={`${styles.btn} ${styles.btnGhost}`}
                    disabled={overlayPreviewing}
                    onClick={handlePreviewOverlay}
                  >
                    {overlayPreviewing ? "Previewing…" : "Preview merge"}
                  </button>
                </div>
                {overlayPreviewError && <div className={styles.hint}>{overlayPreviewError}</div>}
                {overlayPreview && (
                  <div className={styles.mt12}>
                    <OverlayPreview preview={overlayPreview} />
                  </div>
                )}
              </div>

              <div className={styles.paneFoot}>
                <button className={`${styles.btn} ${styles.btnGhost}`} onClick={handleBack}>
                  &larr; Back
                </button>
                <span className={`${styles.muted} ${styles.stepCount}`}>
                  Step 4 of {TOTAL_STEPS}
                </span>
                <span className={styles.spacer} />
                <button className={`${styles.btn} ${styles.btnPrimary}`} disabled={!canProceed()} onClick={handleNext}>
                  Continue to review
                </button>
              </div>
            </div>
          )}

          {/* === STEP 5: REVIEW & DEPLOY === */}
          {step === 5 && (
            <div className={styles.pane}>
              <div className={styles.paneTitle}>Review &amp; deploy</div>

              {deployed && (
                <div className={styles.deployedBanner}>
                  <span className={`${styles.pulse} ${timelineIdx >= 0 ? styles.pulseOn : ""}`}>
                    <i />
                  </span>
                  <div>
                    <div className={styles.strong}>
                      Controller <span className={styles.mono}>{draft.name}</span> created
                    </div>
                  </div>
                  <button
                    className={`${styles.backLink} ${styles.deployedLink}`}
                    onClick={() => navigate(controllerRoute(draft.cluster, draft.namespace, draft.name))}
                  >
                    Open controller &rarr;
                  </button>
                </div>
              )}

              {deployError && <div className={styles.errorBanner}>{deployError}</div>}

              <div className={styles.reviewKv}>
                <div className="row">
                  <div className="k">Controller</div>
                  <div className={`${styles.mono} v`}>{draft.name}</div>
                </div>
                <div className="row">
                  <div className="k">Namespace</div>
                  <div className={`${styles.mono} v`}>{draft.namespace}</div>
                </div>
                <div className="row">
                  <div className="k">Jenkins</div>
                  <div className={`${styles.mono} v`}>{draft.version || draft.config?.defaultVersion || "default"}</div>
                </div>
                <div className="row">
                  <div className="k">Bundle</div>
                  <div className={`${styles.mono} v`}>
                    {draft.bundleMode === "existing"
                      ? `${draft.existingBundleName}`
                      : draft.bundleMode === "compose"
                        ? `${draft.name || "controller"}-bundle (new)`
                        : "none"}
                  </div>
                </div>
                <div className="row">
                  <div className="k">Resources</div>
                  <div className={`${styles.mono} v`}>
                    {draft.cpu} cpu · {draft.memory} · {draft.storage}
                  </div>
                </div>
                <div className="row">
                  <div className="k">Ingress</div>
                  <div className={`${styles.mono} v`}>{derivedHost || "none"}</div>
                </div>
              </div>

              {preflightLoading && (
                <div className={`${styles.muted} ${styles.preflightStatus}`}>
                  Running preflight checks...
                </div>
              )}

              {!preflightLoading && <PreflightCheckList checks={preflightChecks} />}

              <div className={`${styles.paneFoot} ${styles.paneFootFlush}`}>
                <button className={`${styles.btn} ${styles.btnGhost}`} onClick={handleBack}>
                  &larr; Back
                </button>
                <span className={styles.spacer} />
                <button className={styles.btn} onClick={handleDownloadYaml}>
                  &#x2913; Download YAML
                </button>
                <button
                  className={`${styles.btn} ${styles.btnPrimary} ${styles.deployButton}`}
                  disabled={deploying || deployed || hasFail}
                  onClick={handleDeploy}
                >
                  {deploying ? "Deploying..." : deployed ? "Deployed" : "Deploy controller"}
                </button>
              </div>
            </div>
          )}
        </div>

        {/* Right rail — rendered only when it has content; an empty grid child
            still reserves its column. */}
        {step === 5 && (
          <div className={styles.rail}>
            <div className={`${styles.card} ${styles.cardFlush}`}>
              <div className={styles.cardHead}>
                <div className={styles.cardTitle}>Timeline</div>
              </div>
              <div className={`${styles.cardBody} ${styles.flow}`}>
                {TIMELINE_STEPS.map((ts, i) => {
                  const isDone = i < timelineIdx;
                  const isActive = i === timelineIdx;
                  return (
                    <div
                      key={i}
                      className={`${styles.flowStep} ${isDone ? styles.flowDone : ""} ${isActive ? styles.flowActive : ""}`}
                    >
                      <span className={styles.flowIc}>
                        {isDone ? "\u2713" : isActive ? "\u25C7" : ["\u25C7", "]", "\u25C7", "\u2713"][i]}
                      </span>
                      <div>
                        <div className={styles.fName}>{ts.label}</div>
                        <div className={styles.fSub}>{ts.sub}</div>
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
