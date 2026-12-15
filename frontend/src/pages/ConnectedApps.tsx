import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { listMyOAuthGrants, revokeMyOAuthGrant } from "../api/client";
import { Button } from "../components/Button";
import LoadingSpinner from "../components/LoadingSpinner";
import { useToast } from "../components/Toast";
import { useOptionalAuth } from "../context/AuthContext";
import type { OAuthGrant } from "../types";
import { mcpUrl } from "./ConnectClientTile";
import styles from "./ConnectedApps.module.css";

/** The query key of the grant list of the caller. */
export const CONNECTED_APPS_KEY = ["oauth-grants"] as const;

const dateFormatter = new Intl.DateTimeFormat(undefined, { year: "numeric", month: "short", day: "numeric" });

const KIND_LABEL: Record<OAuthGrant["clientKind"], string> = {
  metadataDocument: "Verified domain",
  static: "Configured by your administrator",
  dynamic: "Unverified",
};

function DateValue({ value, fallback }: { value?: string; fallback: string }) {
  const time = value ? Date.parse(value) : Number.NaN;
  if (Number.isNaN(time)) return fallback;
  const full = new Date(time).toISOString();
  return <time dateTime={full} title={full}>{dateFormatter.format(time)}</time>;
}

/** accessLabel names the access of a grant: write access or read access only. */
export function accessLabel(scope: string): string {
  return scope.split(/\s+/).includes("mcp:write") ? "Read and change" : "Read only";
}

/**
 * ConnectedApps lists the MCP OAuth grants of the caller below the API keys,
 * only while OAuth is on. A revoke asks first, then deletes the grant. Each
 * client name is in a bdi element, so a direction control character in a
 * name cannot reorder the text around it.
 */
export default function ConnectedApps() {
  const mcpOAuth = useOptionalAuth()?.mcpOAuth === true;
  const queryClient = useQueryClient();
  const { toast } = useToast();
  const [target, setTarget] = useState<OAuthGrant | null>(null);
  const cancelRef = useRef<HTMLButtonElement>(null);
  const triggers = useRef(new Map<string, HTMLButtonElement>());

  const query = useQuery({ queryKey: CONNECTED_APPS_KEY, queryFn: listMyOAuthGrants, enabled: mcpOAuth });
  const grants = query.data?.items ?? [];

  useEffect(() => {
    if (target) cancelRef.current?.focus();
  }, [target]);

  const revoke = useMutation({
    mutationFn: (id: string) => revokeMyOAuthGrant(id),
    onSuccess: async () => {
      setTarget(null);
      await queryClient.invalidateQueries({ queryKey: CONNECTED_APPS_KEY });
      toast("Access revoked");
    },
  });

  if (!mcpOAuth) return null;

  function close() {
    const trigger = target ? triggers.current.get(target.id) : null;
    setTarget(null);
    requestAnimationFrame(() => trigger?.focus());
  }

  return (
    <section className={styles.section} aria-labelledby="connected-apps-title">
      <h2 id="connected-apps-title" className={styles.title}>Connected apps</h2>
      {query.isLoading && <LoadingSpinner />}
      {query.isError && (
        <div className={styles.state} role="alert">
          <strong>Connected apps could not be loaded.</strong>
          <Button onClick={() => query.refetch()} disabled={query.isFetching}>{query.isFetching ? "Retrying..." : "Retry"}</Button>
        </div>
      )}
      {query.isSuccess && grants.length === 0 && (
        <p className={styles.empty}>
          No app is connected. An MCP client that you point at <code>{mcpUrl()}</code> asks you to sign in and then shows here.
        </p>
      )}
      {query.isSuccess && grants.length > 0 && (
        <div className={styles.tableWrap}>
          <table className={styles.table}>
            <thead><tr><th>App</th><th>Access</th><th>Connected</th><th>Last used</th><th>Expires</th><th>Actions</th></tr></thead>
            <tbody>{grants.map((grant) => (
              <tr key={grant.id}>
                <td data-label="App">
                  <span className={styles.app}>
                    <span className={styles.name}><bdi>{grant.clientName || grant.clientId}</bdi></span>
                    <span className={`${styles.kind} ${grant.verified ? styles.verified : styles.unverified}`}>{KIND_LABEL[grant.clientKind] ?? grant.clientKind}</span>
                  </span>
                </td>
                <td data-label="Access">{accessLabel(grant.scope)}</td>
                <td data-label="Connected"><DateValue value={grant.createdAt} fallback="Unknown" /></td>
                <td data-label="Last used"><DateValue value={grant.lastUsedAt} fallback="Never" /></td>
                <td data-label="Expires"><DateValue value={grant.expiresAt} fallback="Unknown" /></td>
                <td data-label="Actions">
                  <Button
                    ref={(node) => { if (node) triggers.current.set(grant.id, node); else triggers.current.delete(grant.id); }}
                    size="sm"
                    variant="ghost"
                    onClick={() => { revoke.reset(); setTarget(grant); }}
                  >
                    Revoke
                  </Button>
                </td>
              </tr>
            ))}</tbody>
          </table>
        </div>
      )}

      {target && (
        <div className={styles.backdrop} onMouseDown={(event) => { if (event.target === event.currentTarget && !revoke.isPending) close(); }}>
          <div className={styles.dialog} role="dialog" aria-modal="true" aria-labelledby="revoke-app-title" onKeyDown={(event) => { if (event.key === "Escape" && !revoke.isPending) close(); }}>
            <h2 id="revoke-app-title">Revoke access for <bdi>{target.clientName || target.clientId}</bdi>?</h2>
            <p>The app loses access within one minute. It must ask you again to connect.</p>
            {revoke.isError && <p className={styles.error} role="alert">The access was not revoked. Try again.</p>}
            <div className={styles.dialogActions}>
              <Button ref={cancelRef} onClick={close} disabled={revoke.isPending}>Cancel</Button>
              <Button variant="primary" onClick={() => revoke.mutate(target.id)} disabled={revoke.isPending}>{revoke.isPending ? "Revoking..." : "Revoke"}</Button>
            </div>
          </div>
        </div>
      )}
    </section>
  );
}
