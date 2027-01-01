import { useState, useEffect } from "react";
import { ApiError } from "../hooks/useApi";
import { useNavigate, useParams } from "react-router-dom";
import { getTenant, createTenant, updateTenant, listRoles, listComposedBundles } from "../api/client";
import type { TenantEntry } from "../api/client";
import type { ComposedBundle, TenantPipelines } from "../types";
import { tenantMemberLabel } from "../types";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import { useFeatures } from "../context/FeaturesContext";
import { useClusters } from "../hooks/useClusters";
import styles from "./TenantForm.module.css";

const TENANT_CONFLICT_NOTE =
  "Another user or tool changed this tenant after you opened it. Reload the page, then make the change again.";

interface SubjectRef {
  kind: "Group" | "User";
  name: string;
}

/**
 * ExportFormEntry is the form's own shape for one spec.pipelines.exports
 * entry. kind picks which of job/locks/tasks the entry submits; the others
 * are dropped on save. locks, tasks, and callers always keep at least one
 * editable row, matching the members/namespaces array editors above.
 */
interface ExportFormEntry extends ExportFormValues {
  kind: "job" | "locks" | "tasks";
  /** The value of each field and row when the form read it. A new row has none. */
  stored: ExportFormValues;
}

interface ExportFormValues {
  job: string;
  locks: string[];
  tasks: string[];
  callers: string[];
}

function emptyExport(): ExportFormEntry {
  return { kind: "job", job: "", locks: [""], tasks: [""], callers: [""], stored: { job: "", locks: [], tasks: [], callers: [] } };
}

/** The values of a list that have outer white space and differ from the stored value of the same row. */
function badSpace(values: string[], stored: string[]): string[] {
  return values.filter((v, i) => v !== v.trim() && v !== stored[i]);
}

/** The values that an entry sends. An empty row is no value. */
function exportValues(exp: ExportFormEntry): { names: string[]; callers: string[] } {
  const names = exp.kind === "job" ? [exp.job] : exp[exp.kind];
  return { names: names.filter((n) => n !== ""), callers: exp.callers.filter((c) => c !== "") };
}

const DEFAULT_ROLE = "developer";

/** The option value of a bundle. It holds the namespace, so two bundles with one name stay apart. */
function bundleValue(namespace: string | undefined, name: string): string {
  return `${namespace || ""}::${name}`;
}

interface FormData {
  name: string;
  displayName: string;
  members: string[];
  subjects: SubjectRef[];
  namespaces: string[];
  roleRef: string;
  provisionNamespaces: boolean;
  pipelinesEnabled: boolean;
  pipelinesProfile: string;
  pipelinesCellPool: string;
  pipelinesAgentNamespace: string;
  /** The ServiceAccounts of the agent namespace that the pipelines may use. */
  pipelinesServiceAccounts: string[];
  pipelinesBundleName: string;
  pipelinesBundleNamespace: string;
  pipelinesMembers: string;
  pipelinesStandby: string;
  pipelinesRehydrateBuilds: string;
  pipelinesRehydrateDeadline: string;
  pipelinesInterruptedRetry: "manual" | "automatic";
  pipelinesConcurrency: "allow" | "cancelInProgress";
  pipelinesCronBackstop: boolean;
  pipelinesCronCatchUp: "one" | "none";
  pipelinesCronGrace: string;
  pipelinesExports: ExportFormEntry[];
  /** Kept only so a UI save does not erase a retention set with kubectl. */
  pipelinesRetention?: TenantPipelines["retention"];
  /** Kept so a UI save does not erase the limits a tenant admin set. */
  pipelinesConcurrencyLimits?: TenantPipelines["concurrencyLimits"];
  /** The anonymous build badge switch. A tenant pipelines admin may change it. */
  pipelinesBadgeEnabled: boolean;
}

function emptyForm(): FormData {
  return {
    name: "",
    displayName: "",
    members: [""],
    subjects: [{ kind: "Group" as const, name: "" }],
    namespaces: [""],
    roleRef: DEFAULT_ROLE,
    provisionNamespaces: false,
    pipelinesEnabled: false,
    pipelinesProfile: "",
    pipelinesCellPool: "",
    pipelinesAgentNamespace: "",
    pipelinesServiceAccounts: [""],
    pipelinesBundleName: "",
    pipelinesBundleNamespace: "",
    pipelinesMembers: "",
    pipelinesStandby: "",
    pipelinesRehydrateBuilds: "",
    pipelinesRehydrateDeadline: "",
    pipelinesInterruptedRetry: "manual",
    pipelinesConcurrency: "allow",
    pipelinesCronBackstop: true,
    pipelinesCronCatchUp: "one",
    pipelinesCronGrace: "",
    pipelinesExports: [],
    pipelinesBadgeEnabled: false,
  };
}

function formFromTenant(tenant: TenantEntry): FormData {
  return {
    name: tenant.name,
    displayName: tenant.displayName || "",
    members: tenant.members && tenant.members.length > 0 ? tenant.members : [""],
    subjects: tenant.subjects && tenant.subjects.length > 0 ? tenant.subjects : [{ kind: "Group", name: "" }],
    namespaces: tenant.namespaces.length > 0 ? tenant.namespaces : [""],
    roleRef: tenant.roleRef || DEFAULT_ROLE,
    provisionNamespaces: tenant.provisionNamespaces || false,
    pipelinesEnabled: !!tenant.pipelines,
    pipelinesProfile: tenant.pipelines?.profile || "",
    pipelinesCellPool: tenant.pipelines?.cellPool || "",
    pipelinesAgentNamespace: tenant.pipelines?.agentNamespace || "",
    pipelinesServiceAccounts:
      tenant.pipelines?.serviceAccounts && tenant.pipelines.serviceAccounts.length > 0
        ? tenant.pipelines.serviceAccounts
        : [""],
    pipelinesBundleName: tenant.pipelines?.composedBundleRef?.name || "",
    pipelinesBundleNamespace: tenant.pipelines?.composedBundleRef?.namespace || "",
    pipelinesMembers: tenant.pipelines?.members !== undefined ? String(tenant.pipelines.members) : "",
    pipelinesStandby: tenant.pipelines?.standby !== undefined ? String(tenant.pipelines.standby) : "",
    pipelinesRehydrateBuilds:
      tenant.pipelines?.rehydrateBuilds !== undefined ? String(tenant.pipelines.rehydrateBuilds) : "",
    pipelinesRehydrateDeadline: tenant.pipelines?.rehydrateDeadline || "",
    pipelinesInterruptedRetry: tenant.pipelines?.interruptedRetry || "manual",
    pipelinesConcurrency: tenant.pipelines?.concurrency || "allow",
    pipelinesCronBackstop: tenant.pipelines?.cronBackstop !== false,
    pipelinesCronCatchUp: tenant.pipelines?.cronCatchUp || "one",
    pipelinesCronGrace: tenant.pipelines?.cronGrace || "",
    pipelinesExports: (tenant.pipelines?.exports ?? []).map((exp) => ({
      kind: exp.tasks?.length ? ("tasks" as const) : exp.locks?.length ? ("locks" as const) : ("job" as const),
      job: exp.job || "",
      locks: exp.locks && exp.locks.length > 0 ? exp.locks : [""],
      tasks: exp.tasks?.length ? exp.tasks : [""],
      callers: exp.callers && exp.callers.length > 0 ? exp.callers : [""],
      stored: { job: exp.job ?? "", locks: exp.locks ?? [], tasks: exp.tasks ?? [], callers: exp.callers ?? [] },
    })),
    pipelinesRetention: tenant.pipelines?.retention,
    pipelinesConcurrencyLimits: tenant.pipelines?.concurrencyLimits,
    pipelinesBadgeEnabled: tenant.pipelines?.badge?.enabled === true,
  };
}

/** Reads one condition of the given type off a Tenant, or undefined if absent. */
function condition(tenant: TenantEntry | null, type: string) {
  return tenant?.conditions?.find((c) => c.type === type);
}

/** The names of a lock export or of a task export, one row for each. */
function ExportNames(props: {
  names: string[];
  placeholder: string;
  addLabel: string;
  onChange: (index: number, value: string) => void;
  onRemove: (index: number) => void;
  onAdd: () => void;
}) {
  return (
    <div className={styles.arrayEditor}>
      {props.names.map((name, i) => (
        <div key={i} className={styles.arrayRow}>
          <input
            type="text"
            value={name}
            onChange={(e) => props.onChange(i, e.target.value)}
            placeholder={props.placeholder}
          />
          <button className={styles.removeBtn} onClick={() => props.onRemove(i)}>
            ×
          </button>
        </div>
      ))}
      <button className={styles.addBtn} onClick={props.onAdd}>
        {props.addLabel}
      </button>
    </div>
  );
}

export default function TenantForm() {
  // A task export stays in the form state while the feature is off, so a save keeps it.
  const { agentTasks } = useFeatures();
  const navigate = useNavigate();
  const { name } = useParams<{ name: string }>();
  const isEdit = !!name;

  const [form, setForm] = useState<FormData>(emptyForm);
  const [tenant, setTenant] = useState<TenantEntry | null>(null);
  const [availableRoles, setAvailableRoles] = useState<string[]>(["developer", "viewer", "editor"]);
  const [loading, setLoading] = useState(isEdit);
  const [saving, setSaving] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);

  const { data: clusters } = useClusters();
  const [bundleCluster, setBundleCluster] = useState("");
  const [bundles, setBundles] = useState<ComposedBundle[]>([]);

  useEffect(() => {
    listRoles()
      .then((data: { items: Array<{ metadata: { name: string } }> }) => {
        const roles = (data.items || [])
          .map((r) => r.metadata.name)
          .filter((n) => n !== "admin");
        if (roles.length > 0) setAvailableRoles(roles);
      })
      .catch(() => {
        // fallback to defaults
      });
  }, []);

  useEffect(() => {
    if (isEdit) {
      getTenant(name!)
        .then((t) => {
          setTenant(t);
          setForm(formFromTenant(t));
          setLoading(false);
        })
        .catch(() => {
          setErrors(["Tenant not found"]);
          setLoading(false);
        });
    }
  }, [isEdit, name]);

  // The bundle picker lists a cluster's ComposedBundles so the admin can
  // choose one for spec.pipelines.composedBundleRef; the namespace comes
  // from the chosen bundle's own metadata, never guessed.
  useEffect(() => {
    if (!bundleCluster) {
      setBundles([]);
      return;
    }
    let cancelled = false;
    listComposedBundles(bundleCluster)
      .then((data) => {
        if (!cancelled) setBundles(data.items ?? []);
      })
      .catch(() => {
        if (!cancelled) setBundles([]);
      });
    return () => {
      cancelled = true;
    };
  }, [bundleCluster]);

  const updateField = <K extends keyof FormData>(key: K, value: FormData[K]) => {
    setForm((prev) => ({ ...prev, [key]: value }));
  };

  const updateArrayItem = (
    field: "members" | "namespaces" | "pipelinesServiceAccounts",
    index: number,
    value: string,
  ) => {
    setForm((prev) => {
      const arr = [...prev[field]];
      arr[index] = value;
      return { ...prev, [field]: arr };
    });
  };

  const addArrayItem = (field: "members" | "namespaces" | "pipelinesServiceAccounts") => {
    setForm((prev) => ({ ...prev, [field]: [...prev[field], ""] }));
  };

  const removeArrayItem = (
    field: "members" | "namespaces" | "pipelinesServiceAccounts",
    index: number,
  ) => {
    setForm((prev) => {
      const arr = prev[field].filter((_, i) => i !== index);
      return { ...prev, [field]: arr.length === 0 ? [""] : arr };
    });
  };

  const updateSubject = (index: number, field: "kind" | "name", value: string) => {
    setForm((prev) => {
      const subjects = [...prev.subjects];
      subjects[index] = { ...subjects[index], [field]: value };
      return { ...prev, subjects };
    });
  };

  const addSubject = () => {
    setForm((prev) => ({
      ...prev,
      subjects: [...prev.subjects, { kind: "Group" as const, name: "" }],
    }));
  };

  const removeSubject = (index: number) => {
    setForm((prev) => {
      const subjects = prev.subjects.filter((_, i) => i !== index);
      return { ...prev, subjects: subjects.length === 0 ? [{ kind: "Group", name: "" }] : subjects };
    });
  };

  const addExport = () => {
    setForm((prev) => ({ ...prev, pipelinesExports: [...prev.pipelinesExports, emptyExport()] }));
  };

  const removeExport = (index: number) => {
    setForm((prev) => ({
      ...prev,
      pipelinesExports: prev.pipelinesExports.filter((_, i) => i !== index),
    }));
  };

  const updateExportKind = (index: number, kind: ExportFormEntry["kind"]) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      exports[index] = { ...exports[index], kind };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const updateExportJob = (index: number, value: string) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      exports[index] = { ...exports[index], job: value };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const updateExportName = (index: number, kind: "locks" | "tasks", nameIndex: number, value: string) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      const names = [...exports[index][kind]];
      names[nameIndex] = value;
      exports[index] = { ...exports[index], [kind]: names };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const addExportName = (index: number, kind: "locks" | "tasks") => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      exports[index] = { ...exports[index], [kind]: [...exports[index][kind], ""] };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const removeExportName = (index: number, kind: "locks" | "tasks", nameIndex: number) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      const names = exports[index][kind].filter((_, i) => i !== nameIndex);
      const stored = { ...exports[index].stored, [kind]: exports[index].stored[kind].filter((_, i) => i !== nameIndex) };
      exports[index] = { ...exports[index], [kind]: names.length === 0 ? [""] : names, stored };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const updateExportCaller = (index: number, callerIndex: number, value: string) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      const callers = [...exports[index].callers];
      callers[callerIndex] = value;
      exports[index] = { ...exports[index], callers };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const addExportCaller = (index: number) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      exports[index] = { ...exports[index], callers: [...exports[index].callers, ""] };
      return { ...prev, pipelinesExports: exports };
    });
  };

  const removeExportCaller = (index: number, callerIndex: number) => {
    setForm((prev) => {
      const exports = [...prev.pipelinesExports];
      const callers = exports[index].callers.filter((_, i) => i !== callerIndex);
      const stored = { ...exports[index].stored, callers: exports[index].stored.callers.filter((_, i) => i !== callerIndex) };
      exports[index] = { ...exports[index], callers: callers.length === 0 ? [""] : callers, stored };
      return { ...prev, pipelinesExports: exports };
    });
  };

  // The list holds the bundles of the selected cluster only. The stored reference and the selected
  // one stay in the options, because a select with no option for its value shows "No bundle".
  const selectedBundle = form.pipelinesBundleName
    ? bundleValue(form.pipelinesBundleNamespace, form.pipelinesBundleName)
    : "";
  const storedRef = tenant?.pipelines?.composedBundleRef;
  const bundleOptions = [
    ...new Set([
      ...bundles.map((b) => bundleValue(b.metadata.namespace, b.metadata.name)),
      storedRef?.name ? bundleValue(storedRef.namespace, storedRef.name) : "",
      selectedBundle,
    ]),
  ].filter(Boolean);

  // The list goes with its cluster, so no bundle of the earlier cluster is an option during the next read.
  const onBundleClusterChange = (cluster: string) => {
    setBundleCluster(cluster);
    setBundles([]);
  };

  const onBundleChange = (value: string) => {
    if (!value) {
      updateField("pipelinesBundleName", "");
      updateField("pipelinesBundleNamespace", "");
      return;
    }
    const [ns, ...rest] = value.split("::");
    setForm((prev) => ({ ...prev, pipelinesBundleName: rest.join("::"), pipelinesBundleNamespace: ns }));
  };

  const validate = (): string[] => {
    const errs: string[] = [];
    if (!isEdit && !form.name.trim()) errs.push("Name is required");
    const hasNs = form.namespaces.some((n) => n.trim());
    if (!hasNs) errs.push("At least one namespace is required");
    if (form.roleRef === "admin") errs.push("Role 'admin' is not permitted");
    if (form.pipelinesEnabled && !form.pipelinesProfile.trim()) errs.push("Version profile is required");
    if (form.pipelinesEnabled && !form.pipelinesAgentNamespace.trim()) errs.push("Agent namespace is required");
    if (form.pipelinesEnabled && form.pipelinesAgentNamespace) {
      const managed = form.namespaces.map((n) => n.trim()).filter(Boolean);
      if (!managed.includes(form.pipelinesAgentNamespace)) {
        errs.push("Agent namespace must be one of this tenant's namespaces");
      }
    }
    if (form.pipelinesEnabled && form.pipelinesMembers.trim()) {
      const n = Number(form.pipelinesMembers);
      if (!Number.isInteger(n) || n < 1 || n > 16) {
        errs.push("Active slots must be a whole number between 1 and 16");
      }
    }
    if (form.pipelinesEnabled && form.pipelinesStandby.trim()) {
      const n = Number(form.pipelinesStandby);
      if (!Number.isInteger(n) || n < 0 || n > 8) {
        errs.push("Standby members must be a whole number between 0 and 8");
      }
    }
    if (form.pipelinesEnabled && form.pipelinesRehydrateBuilds.trim()) {
      const n = Number(form.pipelinesRehydrateBuilds);
      if (!Number.isInteger(n) || n < 0 || n > 100) {
        errs.push("Rehydrate builds must be a whole number between 0 and 100");
      }
    }
    if (form.pipelinesEnabled) {
      form.pipelinesExports.forEach((exp, i) => {
        const { names, callers } = exportValues(exp);
        if (callers.length === 0) {
          errs.push(`Export ${i + 1}: at least one caller is required`);
        }
        if (names.length === 0) {
          const missing = { job: "a job pattern", locks: "at least one lock pattern", tasks: "at least one task name" };
          errs.push(`Export ${i + 1}: ${missing[exp.kind]} is required`);
        } else if (exp.kind === "job" && exp.job.startsWith("/")) {
          errs.push(`Export ${i + 1}: job pattern must not start with /`);
        }
        // A stored value goes back as it is, because a trim would give the grant to another name.
        const bad = exp.kind === "job" ? badSpace([exp.job], [exp.stored.job]) : badSpace(exp[exp.kind], exp.stored[exp.kind]);
        for (const value of [...bad, ...badSpace(exp.callers, exp.stored.callers)]) {
          errs.push(`Export ${i + 1}: remove the white space at the start or the end of "${value}"`);
        }
      });
    }
    return errs;
  };

  const handleSubmit = async () => {
    const errs = validate();
    setErrors(errs);
    if (errs.length > 0) return;
    const serviceAccounts = form.pipelinesServiceAccounts.map((n) => n.trim()).filter(Boolean);

    setSaving(true);
    try {
      const body = {
        name: form.name,
        // The version of the read fences the save.
        ...(isEdit && tenant?.metadata?.resourceVersion
          ? { metadata: { resourceVersion: tenant.metadata.resourceVersion } }
          : {}),
        displayName: form.displayName || undefined,
        members: form.members.filter((m) => m.trim()),
        subjects: form.subjects.filter((s) => s.name.trim()),
        namespaces: form.namespaces.filter((n) => n.trim()),
        // The form shows the default role for a tenant with no roleRef, and a save adds none.
        roleRef: isEdit && !tenant?.roleRef && form.roleRef === DEFAULT_ROLE ? undefined : form.roleRef || undefined,
        provisionNamespaces: form.provisionNamespaces,
        pipelines: form.pipelinesEnabled
          ? {
              profile: form.pipelinesProfile.trim(),
              cellPool: form.pipelinesCellPool.trim() || undefined,
              agentNamespace: form.pipelinesAgentNamespace.trim(),
              serviceAccounts: serviceAccounts.length > 0 ? serviceAccounts : undefined,
              composedBundleRef: form.pipelinesBundleName
                ? { name: form.pipelinesBundleName, namespace: form.pipelinesBundleNamespace }
                : undefined,
              rehydrateBuilds: form.pipelinesRehydrateBuilds.trim()
                ? Number(form.pipelinesRehydrateBuilds)
                : undefined,
              rehydrateDeadline: form.pipelinesRehydrateDeadline.trim() || undefined,
              interruptedRetry: form.pipelinesInterruptedRetry,
              concurrency: form.pipelinesConcurrency,
              cronBackstop: form.pipelinesCronBackstop,
              cronCatchUp: form.pipelinesCronCatchUp,
              cronGrace: form.pipelinesCronGrace.trim() || undefined,
              members: form.pipelinesMembers.trim()
                ? Number(form.pipelinesMembers)
                : tenant?.pipelines?.members,
              standby: form.pipelinesStandby.trim()
                ? Number(form.pipelinesStandby)
                : tenant?.pipelines?.standby,
              exports:
                form.pipelinesExports.length > 0
                  ? form.pipelinesExports.map((exp) => {
                      const { names, callers } = exportValues(exp);
                      return { [exp.kind]: exp.kind === "job" ? exp.job : names, callers };
                    })
                  : undefined,
              // The form has no notifications control. The saved value
              // passes through, so an edit never drops the webhook.
              notifications: tenant?.pipelines?.notifications,
              // The form has no triggers control. The saved value passes
              // through, so an edit never drops the re-run settings.
              triggers: tenant?.pipelines?.triggers,
              // The form has no control for the declarations of the secrets
              // engine. The saved value passes through.
              secrets: tenant?.pipelines?.secrets,
              retention: form.pipelinesRetention,
              concurrencyLimits: form.pipelinesConcurrencyLimits,
              badge: { enabled: form.pipelinesBadgeEnabled },
            }
          : undefined,
      };

      if (isEdit) {
        await updateTenant(name!, body);
      } else {
        await createTenant(body);
      }
      navigate("/access/tenants");
    } catch (err: unknown) {
      if (err instanceof ApiError && err.status === 409) {
        setErrors([isEdit ? TENANT_CONFLICT_NOTE : "A tenant with this name already exists."]);
      } else {
        setErrors([err instanceof Error ? err.message : "Save failed"]);
      }
    } finally {
      setSaving(false);
    }
  };

  if (loading) return <p>Loading...</p>;

  const placedCond = condition(tenant, "Placed");
  const warningsCond = condition(tenant, "TenantWarnings");
  const rehydratedCond = condition(tenant, "Rehydrated");

  return (
    <div className={styles.page}>
      <div className={styles.pageHead}>
        <div>
          <h1 className={styles.pageTitle}>{isEdit ? "Edit tenant" : "Create tenant"}</h1>
        </div>
      </div>

      {errors.length > 0 && (
        <div className={styles.errors}>
          {errors.map((e, i) => (
            <p key={i}>{e}</p>
          ))}
        </div>
      )}

      <Card>
      <div className={styles.form}>
        {!isEdit && (
          <div className={styles.field}>
            <label>Name</label>
            <input
              type="text"
              value={form.name}
              onChange={(e) => updateField("name", e.target.value)}
            />
          </div>
        )}

        <div className={styles.field}>
          <label>Display name</label>
          <input
            type="text"
            value={form.displayName}
            onChange={(e) => updateField("displayName", e.target.value)}
          />
        </div>

        <div className={styles.field}>
          <label>Members (local usernames)</label>
          <div className={styles.arrayEditor}>
            {form.members.map((m, i) => (
              <div key={i} className={styles.arrayRow}>
                <input
                  type="text"
                  value={m}
                  onChange={(e) => updateArrayItem("members", i, e.target.value)}
                  placeholder="Username"
                />
                <button
                  className={styles.removeBtn}
                  onClick={() => removeArrayItem("members", i)}
                >
                  ×
                </button>
              </div>
            ))}
            <button className={styles.addBtn} onClick={() => addArrayItem("members")}>
              + Add member
            </button>
          </div>
        </div>

        <div className={styles.field}>
          <label>Subjects (IdP groups/users)</label>
          <div className={styles.arrayEditor}>
            {form.subjects.map((s, i) => (
              <div key={i} className={styles.subjectRow}>
                <select
                  value={s.kind}
                  onChange={(e) => updateSubject(i, "kind", e.target.value)}
                >
                  <option value="Group">Group</option>
                  <option value="User">User</option>
                </select>
                <input
                  type="text"
                  value={s.name}
                  onChange={(e) => updateSubject(i, "name", e.target.value)}
                  placeholder="Name"
                />
                <button
                  className={styles.removeBtn}
                  onClick={() => removeSubject(i)}
                >
                  ×
                </button>
              </div>
            ))}
            <button className={styles.addBtn} onClick={addSubject}>
              + Add subject
            </button>
          </div>
        </div>

        <div className={styles.field}>
          <label>Namespaces (at least one required)</label>
          <div className={styles.arrayEditor}>
            {form.namespaces.map((ns, i) => (
              <div key={i} className={styles.arrayRow}>
                <input
                  type="text"
                  value={ns}
                  onChange={(e) => updateArrayItem("namespaces", i, e.target.value)}
                  placeholder="Namespace"
                />
                <button
                  className={styles.removeBtn}
                  onClick={() => removeArrayItem("namespaces", i)}
                >
                  ×
                </button>
              </div>
            ))}
            <button className={styles.addBtn} onClick={() => addArrayItem("namespaces")}>
              + Add namespace
            </button>
          </div>
        </div>

        <div className={styles.field}>
          <label>Role</label>
          <select
            value={form.roleRef}
            onChange={(e) => updateField("roleRef", e.target.value)}
          >
            {availableRoles.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
        </div>

        <div className={styles.toggleRow}>
          <input
            type="checkbox"
            id="provisionNamespaces"
            checked={form.provisionNamespaces}
            onChange={(e) => updateField("provisionNamespaces", e.target.checked)}
          />
          <label htmlFor="provisionNamespaces">Provision namespaces (create if missing)</label>
        </div>

        <div className={styles.toggleRow}>
          <input
            type="checkbox"
            id="pipelinesEnabled"
            checked={form.pipelinesEnabled}
            onChange={(e) => updateField("pipelinesEnabled", e.target.checked)}
          />
          <label htmlFor="pipelinesEnabled">Pipelines tenant (place this tenant on a cell)</label>
        </div>

        {form.pipelinesEnabled && (
          <div className={styles.pipelinesSection}>
            <div className={styles.field}>
              <label>Version profile (required)</label>
              <input
                type="text"
                value={form.pipelinesProfile}
                onChange={(e) => updateField("pipelinesProfile", e.target.value)}
                placeholder="JenkinsVersionProfile name"
                aria-required="true"
              />
            </div>

            <div className={styles.field}>
              <label>Cell pool</label>
              <input
                type="text"
                value={form.pipelinesCellPool}
                onChange={(e) => updateField("pipelinesCellPool", e.target.value)}
                placeholder="CellPool name (optional)"
              />
              <div className={styles.hint}>
                An empty value uses the profile's default pool. A tenant that needs a cell of its
                own names a pool whose maxTenantsPerCell is 1.
              </div>
            </div>

            <div className={styles.field}>
              <label>Agent namespace (required)</label>
              <select
                value={form.pipelinesAgentNamespace}
                onChange={(e) => updateField("pipelinesAgentNamespace", e.target.value)}
                aria-required="true"
              >
                <option value="">Select a namespace</option>
                {form.namespaces
                  .map((n) => n.trim())
                  .filter(Boolean)
                  .map((n) => (
                    <option key={n} value={n}>
                      {n}
                    </option>
                  ))}
              </select>
            </div>

            <div className={styles.field}>
              <label>ServiceAccounts</label>
              <div className={styles.arrayEditor}>
                {form.pipelinesServiceAccounts.map((sa, i) => (
                  <div key={i} className={styles.arrayRow}>
                    <input
                      type="text"
                      aria-label={`ServiceAccount ${i + 1}`}
                      value={sa}
                      onChange={(e) => updateArrayItem("pipelinesServiceAccounts", i, e.target.value)}
                      placeholder="ServiceAccount name"
                    />
                    <button
                      className={styles.removeBtn}
                      aria-label={`Remove ServiceAccount ${i + 1}`}
                      onClick={() => removeArrayItem("pipelinesServiceAccounts", i)}
                    >
                      ×
                    </button>
                  </div>
                ))}
                <button className={styles.addBtn} onClick={() => addArrayItem("pipelinesServiceAccounts")}>
                  + Add ServiceAccount
                </button>
              </div>
              <div className={styles.hint}>
                Each pipeline of this tenant can use each listed ServiceAccount. <code>default</code> needs no
                entry.
              </div>
            </div>

            <div className={styles.field}>
              <label>Pipelines bundle</label>
              <div className={styles.bundlePicker}>
                <select value={bundleCluster} onChange={(e) => onBundleClusterChange(e.target.value)}>
                  <option value="">Select a cluster</option>
                  {(clusters ?? []).map((c) => (
                    <option key={c.name} value={c.name}>
                      {c.name}
                    </option>
                  ))}
                </select>
                <select
                  value={selectedBundle}
                  onChange={(e) => onBundleChange(e.target.value)}
                  disabled={!bundleCluster && bundleOptions.length === 0}
                >
                  <option value="">No bundle</option>
                  {bundleOptions.map((value) => (
                    <option key={value} value={value}>
                      {value.replace(/^::/, "").replace("::", "/")}
                    </option>
                  ))}
                </select>
              </div>
            </div>

            <div className={styles.field}>
              <label>Rehydrate builds</label>
              <input
                type="number"
                min={0}
                max={100}
                value={form.pipelinesRehydrateBuilds}
                onChange={(e) => updateField("pipelinesRehydrateBuilds", e.target.value)}
                placeholder="10"
              />
              <div className={styles.hint}>
                Newest completed builds to seed when this tenant's cell changes. Default 10, range 0-100.
              </div>
            </div>

            <div className={styles.field}>
              <label>Active slots</label>
              <input
                type="number"
                min={1}
                max={16}
                value={form.pipelinesMembers}
                onChange={(e) => updateField("pipelinesMembers", e.target.value)}
                placeholder="1"
              />
              <div className={styles.hint}>
                Cells that run this tenant's builds. Default 1, range 1-16. A change moves job homes.
              </div>
            </div>

            <div className={styles.field}>
              <label>Standby members</label>
              <input
                type="number"
                min={0}
                max={8}
                value={form.pipelinesStandby}
                onChange={(e) => updateField("pipelinesStandby", e.target.value)}
                placeholder="0"
              />
              <div className={styles.hint}>
                Warm cells that take a slot whose holder dies. Default 0, range 0-8.
              </div>
            </div>

            <div className={styles.field}>
              <label>Rehydrate deadline</label>
              <input
                type="text"
                value={form.pipelinesRehydrateDeadline}
                onChange={(e) => updateField("pipelinesRehydrateDeadline", e.target.value)}
                placeholder="30m"
              />
              <div className={styles.hint}>
                How long to keep retrying a deferred rehydration seed. Default 30m, range 1m-24h.
              </div>
            </div>

            <div className={styles.field}>
              <label>Interrupted run retry</label>
              <select
                value={form.pipelinesInterruptedRetry}
                onChange={(e) =>
                  updateField("pipelinesInterruptedRetry", e.target.value as "manual" | "automatic")
                }
              >
                <option value="manual">Manual</option>
                <option value="automatic">Automatic</option>
              </select>
            </div>

            <div className={styles.field}>
              <label>Concurrency</label>
              <select
                value={form.pipelinesConcurrency}
                onChange={(e) =>
                  updateField("pipelinesConcurrency", e.target.value as "allow" | "cancelInProgress")
                }
              >
                <option value="allow">Allow (run side by side)</option>
                <option value="cancelInProgress">Cancel in progress</option>
              </select>
            </div>

            <div className={styles.toggleRow}>
              <input
                type="checkbox"
                id="pipelinesCronBackstop"
                checked={form.pipelinesCronBackstop}
                onChange={(e) => updateField("pipelinesCronBackstop", e.target.checked)}
              />
              <label htmlFor="pipelinesCronBackstop">Backstop cron scheduler</label>
            </div>

            <div className={styles.toggleRow}>
              <input
                type="checkbox"
                id="pipelinesBadgeEnabled"
                checked={form.pipelinesBadgeEnabled}
                onChange={(e) => updateField("pipelinesBadgeEnabled", e.target.checked)}
              />
              <label htmlFor="pipelinesBadgeEnabled">Anonymous build badges</label>
            </div>

            <div className={styles.field}>
              <label>Cron catch-up</label>
              <select
                value={form.pipelinesCronCatchUp}
                onChange={(e) => updateField("pipelinesCronCatchUp", e.target.value as "one" | "none")}
              >
                <option value="one">Fire newest missed occurrence</option>
                <option value="none">Fire nothing</option>
              </select>
            </div>

            <div className={styles.field}>
              <label>Cron grace</label>
              <input
                type="text"
                value={form.pipelinesCronGrace}
                onChange={(e) => updateField("pipelinesCronGrace", e.target.value)}
                placeholder="5m"
              />
              <div className={styles.hint}>
                How long the backstop waits past a missed cron occurrence before it fires. Default 5m, range 1m-60m.
              </div>
            </div>

            <div className={styles.field}>
              <label>Exports (grants to other tenants)</label>
              <div className={styles.arrayEditor}>
                {form.pipelinesExports.map((exp, i) => {
                  const kind = exp.kind;
                  if (kind === "tasks" && !agentTasks) return null;
                  return (
                    <div key={i} className={styles.exportEntry}>
                      <div className={styles.exportEntryHead}>
                        <select
                          aria-label="Export kind"
                          value={exp.kind}
                          onChange={(e) => updateExportKind(i, e.target.value as ExportFormEntry["kind"])}
                        >
                          <option value="job">Job pattern</option>
                          <option value="locks">Lock patterns</option>
                          {agentTasks && <option value="tasks">Agent tasks</option>}
                        </select>
                        <button className={styles.removeBtn} onClick={() => removeExport(i)}>
                          ×
                        </button>
                      </div>

                      {kind === "job" ? (
                        <input
                          type="text"
                          value={exp.job}
                          onChange={(e) => updateExportJob(i, e.target.value)}
                          placeholder="release/*"
                        />
                      ) : (
                        <ExportNames
                          names={exp[kind]}
                          placeholder={kind === "locks" ? "deploy-prod" : "Task name, for example review"}
                          addLabel={kind === "locks" ? "+ Add lock pattern" : "+ Add task"}
                          onChange={(ni, value) => updateExportName(i, kind, ni, value)}
                          onRemove={(ni) => removeExportName(i, kind, ni)}
                          onAdd={() => addExportName(i, kind)}
                        />
                      )}

                      <div className={styles.arrayEditor}>
                        <span className={styles.exportSubLabel}>Callers</span>
                        {exp.callers.map((caller, ci) => (
                          <div key={ci} className={styles.arrayRow}>
                            <input
                              type="text"
                              value={caller}
                              onChange={(e) => updateExportCaller(i, ci, e.target.value)}
                              placeholder="Tenant name"
                            />
                            <button className={styles.removeBtn} onClick={() => removeExportCaller(i, ci)}>
                              ×
                            </button>
                          </div>
                        ))}
                        <button className={styles.addBtn} onClick={() => addExportCaller(i)}>
                          + Add caller
                        </button>
                      </div>
                    </div>
                  );
                })}
                <button className={styles.addBtn} onClick={addExport}>
                  + Add export
                </button>
              </div>
              <div className={styles.hint}>
                An absent list exports nothing.
                {agentTasks &&
                  " A task export gives the state and the result of the task run to each job of each caller."}
              </div>
            </div>
          </div>
        )}

        <div className={styles.formActions}>
          <Button onClick={handleSubmit} disabled={saving}>
            {saving ? "Saving..." : isEdit ? "Update" : "Create"}
          </Button>
          <Button onClick={() => navigate("/access/tenants")}>Cancel</Button>
        </div>
      </div>
      </Card>

        {isEdit && tenant && (tenant.pipelines || tenant.placement || placedCond || warningsCond || rehydratedCond) && (
          <div className={styles.statusSection}>
            <Card title="Pipelines status">
              <div className={styles.statusGrid}>
                <div>
                  <span className={styles.statusLabel}>Placement status</span>
                  {placedCond ? (
                    <span
                      className={`${styles.statusBadge} ${
                        placedCond.status === "True" ? styles.statusReady : styles.statusNotReady
                      }`}
                    >
                      {placedCond.status === "True" ? "Placed" : placedCond.reason || "Unknown"}
                    </span>
                  ) : (
                    <span className={styles.statusMuted}>Not yet placed</span>
                  )}
                </div>

                <div>
                  <span className={styles.statusLabel}>Cell</span>
                  <span>
                    {tenant.placement?.cell
                      ? `${tenant.placement.cluster}/${tenant.placement.cellNamespace}/${tenant.placement.cell} (generation ${
                          tenant.placement.generation ?? 0
                        })`
                      : "—"}
                  </span>
                </div>

                {tenant.placement?.members && tenant.placement.members.length > 0 && (
                  <div>
                    <span className={styles.statusLabel}>Members</span>
                    <span>
                      {tenant.placement.members.map((member) => tenantMemberLabel(member)).join(", ")}
                    </span>
                  </div>
                )}

                <div>
                  <span className={styles.statusLabel}>Rehydration status</span>
                  {rehydratedCond ? (
                    <span
                      className={`${styles.statusBadge} ${
                        rehydratedCond.status === "True" ? styles.statusReady : styles.statusNotReady
                      }`}
                    >
                      {rehydratedCond.status === "True" ? "Rehydrated" : rehydratedCond.reason || "Unknown"}
                    </span>
                  ) : (
                    <span className={styles.statusMuted}>No rehydration recorded</span>
                  )}
                </div>

                {tenant.rehydration && (
                  <div>
                    <span className={styles.statusLabel}>Rehydration records</span>
                    <span>
                      {tenant.rehydration.records ?? 0} record(s)
                      {tenant.rehydration.truncated ? " (truncated)" : ""}
                      {tenant.rehydration.unseededJobs ? `, ${tenant.rehydration.unseededJobs} job(s) unseeded` : ""}
                    </span>
                  </div>
                )}

                {warningsCond?.status === "True" && (
                  <div className={styles.warningBox}>
                    <span className={styles.statusLabel}>Tenant warnings</span>
                    <div className={styles.warningReason}>{warningsCond.reason}</div>
                    {warningsCond.message && <p className={styles.warningMessage}>{warningsCond.message}</p>}
                  </div>
                )}
              </div>
            </Card>
          </div>
        )}

    </div>
  );
}
