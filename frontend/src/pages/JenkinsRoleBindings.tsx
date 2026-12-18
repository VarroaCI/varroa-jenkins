import { useState, useEffect, useMemo } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { listJenkinsRoleBindings, deleteJenkinsRoleBinding } from "../api/client";
import type { JenkinsRoleBinding } from "../types";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import ClusterSelector from "../components/ClusterSelector";
import { useAuth } from "../context/AuthContext";
import { canDoGlobal } from "../hooks/usePermissions";
import { clusterQuery, controllerRoute } from "../routing";
import NoAccessibleClusters from "../components/NoAccessibleClusters";
import { useConfigurationCluster } from "../hooks/useConfigurationCluster";
import { federatedCopySource, federatedCopySummary } from "../lib/federatedCopy";
import { rbacSpecOwner, rbacSpecOwnerLabel, rbacSpecOwnerSummary } from "../lib/rbacSpecBinding";
import styles from "./JenkinsRoleBindings.module.css";
import tableStyles from "./JenkinsRBACTable.module.css";
import { deleteRefusalText, isMissingOnDelete } from "../lib/deleteRefusal";

// formatJenkinsScope returns the Jenkins scope text. jenkinsRoleBindingScope in
// cmd/varroactl/rbac.go prints the same words. Change both together.
function formatJenkinsScope(binding: JenkinsRoleBinding): string {
  const js = binding.spec.jenkinsScope;
  // An absent Jenkins scope is Global.
  if (!js) return "Global";
  if (js.type === "Folder" && js.folder) {
    const covers = js.propagate === "Children" || js.propagate === "Subtree";
    return `Folder: ${js.folder}${covers ? ` (${js.propagate})` : ""}`;
  }
  if (js.type === "Pattern" && js.pattern) return `Pattern: ${js.pattern}`;
  return js.type || "—";
}

// formatControllerScope returns the controller scope text.
// jenkinsRoleBindingControllerScope in cmd/varroactl/rbac.go prints the same
// words. Change both together. A scope with tenants matches no controller.
function formatControllerScope(binding: JenkinsRoleBinding): string {
  const scope = binding.spec.controllerScope;
  if (!scope) return "Cluster-wide";
  if ((scope.tenants?.length ?? 0) > 0) return "—";
  const parts: string[] = [];
  if (scope.namespaces && scope.namespaces.length > 0) {
    parts.push(`ns:${scope.namespaces.join(",")}`);
  }
  const sel = scope.controllerSelector;
  if (sel) {
    const matchLabels = sel.matchLabels ?? {};
    const keys = Object.keys(matchLabels).sort();
    if (keys.length > 0) {
      parts.push(`sel:${keys.map((k) => `${k}=${matchLabels[k] ?? ""}`).join(",")}`);
    } else if ((sel.matchExpressions?.length ?? 0) > 0) {
      parts.push("Selector");
    }
  }
  return parts.length > 0 ? parts.join(" ") : "Cluster-wide";
}

export default function JenkinsRoleBindings() {
  const navigate = useNavigate();
  const { permissions } = useAuth();
  const [bindings, setBindings] = useState<JenkinsRoleBinding[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [actionError, setActionError] = useState("");
  const [search, setSearch] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<string | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [searchParams, setSearchParams] = useSearchParams();
  const { cluster, ready } = useConfigurationCluster();

  useEffect(() => {
    if (!cluster) {
      setLoading(!ready);
      setBindings([]);
      setError("");
      return;
    }
    let cancelled = false;
    setLoading(true);
    setError("");
    listJenkinsRoleBindings(cluster)
      .then((data) => {
        if (!cancelled) setBindings(data.items || []);
      })
      .catch((err) => {
        if (!cancelled) setError(err.message);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [cluster, ready]);

  const filtered = useMemo(() => {
    return bindings.filter((b) => {
      if (!search) return true;
      const term = search.toLowerCase();
      if (b.metadata.name.toLowerCase().includes(term)) return true;
      const owner = rbacSpecOwner(b.metadata);
      return owner !== null && rbacSpecOwnerLabel(owner).toLowerCase().includes(term);
    });
  }, [bindings, search]);

  const handleDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await deleteJenkinsRoleBinding(cluster!, deleteTarget);
      setBindings((prev) => prev.filter((b) => b.metadata.name !== deleteTarget));
      setDeleteTarget(null);
      setActionError("");
    } catch (err: unknown) {
      if (isMissingOnDelete(err)) {
        setBindings((prev) => prev.filter((b) => b.metadata.name !== deleteTarget));
        setDeleteTarget(null);
      }
      setActionError(deleteRefusalText(err, "Jenkins role binding", deleteTarget));
    }
    setDeleting(false);
  };

  return (
    <div className={styles.page}>
      <div className={styles.pageHead}>
        <div>
          <div className={styles.pageTitle}>Jenkins Role Bindings</div>
        </div>
        <div style={{ display: "flex", alignItems: "flex-end", gap: 12 }}>
          {cluster && <ClusterSelector value={cluster} onChange={(value) => {
            const next = new URLSearchParams(searchParams);
            next.set("cluster", value);
            setSearchParams(next);
          }} />}
          {canDoGlobal(permissions, "jenkinsrolebindings", "create") && (
            <Button variant="primary" onClick={() => navigate(`/access/jenkins-role-bindings/create${clusterQuery(cluster)}`)}>
              ＋ New Jenkins role binding
            </Button>
          )}
        </div>
      </div>

      {ready && !cluster && <NoAccessibleClusters />}
      <div className={styles.filterBar}>
        <div className={styles.searchBox}>
          <span>⌕</span>
          <input
            placeholder="Filter by name or controller..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
      </div>

      {loading && (
        <div className={styles.loadingBanner}>Loading Jenkins role bindings...</div>
      )}
      {error && (
        <div className={styles.errorBanner}>Failed to load: {error}</div>
      )}
      {actionError && (
        <div className={styles.errorBanner}>{actionError}</div>
      )}

      {!loading && !error && (
        <Card>
          <div className={tableStyles.scroll}>
          <table className={tableStyles.table}>
            <thead><tr><th>Name</th><th>Cluster</th><th>Role</th><th>Subjects</th><th>Jenkins scope</th><th>Controller scope</th><th>Actions</th></tr></thead>
            <tbody>{filtered.map((b) => {
              const copy = federatedCopySource("JenkinsRoleBinding", b.metadata);
              const owner = rbacSpecOwner(b.metadata);
              return <tr key={b.metadata.name}>
              <td data-label="Name" className={tableStyles.name}>
                <span>
                  {b.metadata.name}
                  {copy && (
                    <span className={tableStyles.federatedBadge} title={federatedCopySummary(copy)}>
                      Federated
                    </span>
                  )}
                  {owner && cluster && (
                    <Link
                      className={tableStyles.controllerBadge}
                      to={controllerRoute(cluster, owner.namespace, owner.name)}
                      title={rbacSpecOwnerSummary(owner)}
                    >
                      Controller: {rbacSpecOwnerLabel(owner)}
                    </Link>
                  )}
                </span>
              </td>
              <td data-label="Cluster" className={tableStyles.mono}>{cluster}</td>
              <td data-label="Role" className={tableStyles.mono}>{b.spec.roleRef}</td>
              <td data-label="Subjects">{(b.spec.subjects || []).map((subject) => <span className={tableStyles.badge} key={`${subject.kind}:${subject.name}`}>{subject.kind}: {subject.name}</span>)}</td>
              <td data-label="Jenkins scope"><span className={tableStyles.scopeBadge}>{formatJenkinsScope(b)}</span></td>
              <td data-label="Controller scope"><span className={tableStyles.scopeBadge}>{formatControllerScope(b)}</span></td>
              <td data-label="Actions"><div className={tableStyles.actions}>
                {canDoGlobal(permissions, "jenkinsrolebindings", "update") && (
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() =>
                      navigate(`/access/jenkins-role-bindings/${b.metadata.name}/edit${clusterQuery(cluster)}`)
                    }
                  >
                    {copy || owner ? "View" : "Edit"}
                  </Button>
                )}
                {canDoGlobal(permissions, "jenkinsrolebindings", "delete") && (
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setDeleteTarget(b.metadata.name)}
                  >
                    Delete
                  </Button>
                )}
              </div></td>
            </tr>;
            })}</tbody>
          </table>
          </div>
          {filtered.length === 0 && (
            <div className={styles.empty}>
              {bindings.length === 0
                ? "No Jenkins role bindings found."
                : "No bindings match the current filter."}
            </div>
          )}
        </Card>
      )}

      {deleteTarget && (
        <div className={styles.overlay} onClick={() => setDeleteTarget(null)}>
          <div className={styles.dialog} onClick={(e) => e.stopPropagation()}>
            <div className={styles.dialogTitle}>Delete Jenkins role binding</div>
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
