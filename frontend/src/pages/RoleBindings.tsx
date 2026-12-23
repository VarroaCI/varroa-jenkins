import { useState, useEffect, useMemo } from "react";
import { Link, useNavigate } from "react-router-dom";
import { listRoleBindings, deleteRoleBinding } from "../api/client";
import type { VarroaRoleBinding } from "../types";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import { FederationSummary } from "../components/FederationStatus";
import { useAuth } from "../context/AuthContext";
import { canDoGlobal } from "../hooks/usePermissions";
import {
  roleBindingOwner,
  roleBindingOwnerLabel,
  roleBindingOwnerRoute,
  roleBindingOwnerSummary,
} from "../lib/roleBindingOwner";
import { useFeatures } from "../context/FeaturesContext";
import styles from "./RoleBindings.module.css";
import { deleteRefusalText, isMissingOnDelete } from "../lib/deleteRefusal";

const SCOPE_FILTERS = ["All", "Cluster-wide", "Scoped"] as const;

function formatSubjects(binding: VarroaRoleBinding): string {
  return (binding.spec.subjects || [])
    .map((s) => `${s.kind}:${s.name}`)
    .join(", ");
}

function formatScope(binding: VarroaRoleBinding): string {
  const scope = binding.spec.scope;
  // Only an absent scope is cluster-wide. formatBindingScope in cmd/varroactl/rbac.go prints the same words. Change both together.
  if (!scope) return "Cluster-wide";
  const parts: string[] = [];
  if (scope.namespaces && scope.namespaces.length > 0) {
    parts.push(`ns:${scope.namespaces.join(",")}`);
  }
  if (scope.controllerSelector) {
    // A label with an empty value still narrows the binding, so it prints as `key=`.
    const labels = Object.entries(scope.controllerSelector.matchLabels ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join(",");
    if (labels) parts.push(`sel:${labels}`);
    // A selector of match expressions alone still narrows the binding.
    else if ((scope.controllerSelector.matchExpressions?.length ?? 0) > 0) parts.push("Selector");
  }
  // A tenant-scoped binding is narrowed, so it never reads as cluster-wide.
  for (const tenant of scope.tenants ?? []) {
    const jobs = tenant.jobs && tenant.jobs.length > 0 ? ` jobs:${tenant.jobs.join(",")}` : "";
    parts.push(`tenant:${tenant.name}${jobs}`);
  }
  // A scope that names no part matches every controller. It grants no cluster-scoped resource and no tenant.
  return parts.length > 0 ? parts.join(" ") : "All controllers";
}

function scopeCategory(binding: VarroaRoleBinding): string {
  // The Cluster-wide chip counts an absent scope only, as the resolver does. An empty scope counts as Scoped.
  if (!binding.spec.scope) return "Cluster-wide";
  return "Scoped";
}

export default function RoleBindings() {
  const navigate = useNavigate();
  const features = useFeatures();
  const { permissions } = useAuth();
  const [bindings, setBindings] = useState<VarroaRoleBinding[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [actionError, setActionError] = useState("");
  const [filter, setFilter] = useState<string>("All");
  const [search, setSearch] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<string | null>(null);
  const [deleting, setDeleting] = useState(false);

  useEffect(() => {
    listRoleBindings()
      .then((data) => setBindings(data.items || []))
      .catch((err) => setError(err.message))
      .finally(() => setLoading(false));
  }, []);

  const counts: Record<string, number> = {};
  for (const b of bindings) {
    const cat = scopeCategory(b);
    counts[cat] = (counts[cat] ?? 0) + 1;
  }
  counts["All"] = bindings.length;

  const filtered = useMemo(() => {
    return bindings.filter((b) => {
      if (filter !== "All" && scopeCategory(b) !== filter) return false;
      if (search) {
        const term = search.toLowerCase();
        const owner = roleBindingOwner(b.metadata, features);
        const ownerText = owner ? roleBindingOwnerLabel(owner).toLowerCase() : "";
        if (!b.metadata.name.toLowerCase().includes(term) && !ownerText.includes(term)) return false;
      }
      return true;
    });
  }, [bindings, filter, search, features]);

  const handleDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await deleteRoleBinding(deleteTarget);
      setBindings((prev) => prev.filter((b) => b.metadata.name !== deleteTarget));
      setDeleteTarget(null);
      setActionError("");
    } catch (err: unknown) {
      if (isMissingOnDelete(err)) {
        setBindings((prev) => prev.filter((b) => b.metadata.name !== deleteTarget));
        setDeleteTarget(null);
      }
      setActionError(deleteRefusalText(err, "Role binding", deleteTarget));
    }
    setDeleting(false);
  };

  return (
    <div className={styles.page}>
      <div className={styles.pageHead}>
        <div>
          <div className={styles.pageTitle}>Varroa Role Bindings</div>
        </div>
        {canDoGlobal(permissions, "rolebindings", "create") && (
          <Button variant="primary" onClick={() => navigate("/access/role-bindings/create")}>＋ New role binding</Button>
        )}
      </div>

      <div className={styles.filterBar}>
        <div className={styles.chips}>
          {SCOPE_FILTERS.map((f) => (
            <button
              key={f}
              className={`${styles.chip} ${filter === f ? styles.chipOn : ""}`}
              onClick={() => setFilter(f)}
            >
              {f} <span className={styles.chipCount}>{counts[f] ?? 0}</span>
            </button>
          ))}
        </div>
        <div className={styles.searchBox}>
          <span>⌕</span>
          <input
            placeholder="Filter by name or owner..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
      </div>

      {loading && (
        <div className={styles.loadingBanner}>Loading role bindings...</div>
      )}
      {error && (
        <div className={styles.errorBanner}>Failed to load: {error}</div>
      )}
      {actionError && (
        <div className={styles.errorBanner}>{actionError}</div>
      )}

      {!loading && !error && (
        <Card>
          <div className={`${styles.bindingRow} ${styles.head}`}>
            <span>Name</span>
            <span>Subjects</span>
            <span>Role</span>
            <span>Scope</span>
            <span>Hive federation</span>
            <span />
          </div>
          {filtered.map((binding) => {
            const owner = roleBindingOwner(binding.metadata, features);
            const route = owner ? roleBindingOwnerRoute(owner, binding.spec) : null;
            return (
            <div key={binding.metadata.name} className={styles.bindingRow}>
                <span className={styles.bindingName}>
                  {binding.metadata.name}
                  {owner && (route ? (
                    <Link className={styles.ownerBadge} to={route} title={roleBindingOwnerSummary(owner)}>
                      {roleBindingOwnerLabel(owner)}
                    </Link>
                  ) : (
                    <span className={styles.ownerBadge} title={roleBindingOwnerSummary(owner)}>
                      {roleBindingOwnerLabel(owner)}
                    </span>
                  ))}
                </span>
                <span className={styles.cellMuted}>{formatSubjects(binding)}</span>
                <span>{binding.spec.roleRef}</span>
                <span className={styles.cellMuted}>{formatScope(binding)}</span>
                <span><FederationSummary status={binding.status} /></span>
                <div className={styles.actions}>
                  {canDoGlobal(permissions, "rolebindings", "update") && (
                    <Button
                      size="sm"
                      variant="ghost"
                      onClick={() => navigate(`/access/role-bindings/${binding.metadata.name}/edit`)}
                    >
                      {owner ? "View" : "Edit"}
                    </Button>
                  )}
                  {canDoGlobal(permissions, "rolebindings", "delete") && (
                    <Button size="sm" variant="ghost" onClick={() => setDeleteTarget(binding.metadata.name)}>
                      Delete
                    </Button>
                  )}
                </div>
              </div>
            );
          })}
          {filtered.length === 0 && (
            <div className={styles.empty}>
              {bindings.length === 0
                ? "No role bindings found."
                : "No role bindings match the current filters."}
            </div>
          )}
        </Card>
      )}

      {deleteTarget && (
        <div className={styles.overlay} onClick={() => setDeleteTarget(null)}>
          <div className={styles.dialog} onClick={(e) => e.stopPropagation()}>
            <div className={styles.dialogTitle}>Delete role binding</div>
            <p className={styles.dialogBody}>
              Delete <b>{deleteTarget}</b>? This cannot be undone.
            </p>
            <div className={styles.dialogActions}>
              <Button onClick={() => setDeleteTarget(null)}>Cancel</Button>
              <Button variant="primary" onClick={handleDelete} disabled={deleting}>
                {deleting ? "Deleting..." : "Delete"}
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
