import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { getCatalogSourceWebhook } from "../api/client";
import { Button } from "../components/Button";
import styles from "./CatalogSources.module.css";

interface CatalogWebhookDialogProps {
  cluster: string;
  namespace: string;
  name: string;
  onClose: () => void;
}

/** CatalogWebhookDialog shows the webhook address of one source and the command that reads its signing secret. */
export function CatalogWebhookDialog({ cluster, namespace, name, onClose }: CatalogWebhookDialogProps) {
  const [copied, setCopied] = useState(false);
  const { data, error, isLoading } = useQuery({
    queryKey: ["catalog-source-webhook", cluster, namespace, name],
    queryFn: () => getCatalogSourceWebhook(cluster, namespace, name),
    gcTime: 0,
  });
  // Without a dashboard URL, the answer holds only the host-root path.
  const address = data?.url ?? (data?.path ? new URL(data.path, window.location.origin).toString() : "");

  async function copy() {
    try {
      await navigator.clipboard.writeText(address);
      setCopied(true);
    } catch {
      setCopied(false);
    }
  }

  return (
    <div className={styles.overlay} onClick={onClose}>
      <div className={styles.dialog} role="dialog" aria-label={`Webhook of ${name}`} onClick={(e) => e.stopPropagation()}>
        <div className={styles.dialogTitle}>Webhook of {name}</div>
        {isLoading && <p className={styles.dialogBody}>Loading the webhook address...</p>}
        {error && <p className={styles.dialogBody}>Failed to load: {error.message}</p>}
        {data && !data.enabled && <p className={styles.dialogBody}>The webhook of this source is off.</p>}
        {data?.enabled && !data.ready && (
          <p className={styles.dialogBody}>The webhook is not ready. The operator makes the Secret at its next catalog tick.</p>
        )}
        {data?.ready && (
          <div className={styles.formGroup}>
            <label className={styles.formLabel} htmlFor="webhook-address">Webhook URL</label>
            <input id="webhook-address" className={styles.formInput} readOnly value={address} onFocus={(e) => e.currentTarget.select()} />
          </div>
        )}
        {data?.enabled && data.secretName && (
          <div className={styles.formGroup}>
            <span className={styles.formLabel}>Read the signing secret</span>
            <code>{`kubectl get secret -n ${namespace} ${data.secretName} -o jsonpath='{.data.${data.secretKey}}' | base64 -d`}</code>
          </div>
        )}
        <div className={styles.dialogActions}>
          <Button onClick={onClose}>Close</Button>
          {data?.ready && <Button variant="primary" onClick={copy}>{copied ? "Copied" : "Copy URL"}</Button>}
        </div>
      </div>
    </div>
  );
}
