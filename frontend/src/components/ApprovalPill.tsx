import type { PendingApproval } from "../types";
import styles from "./ApprovalPill.module.css";

/**
 * ApprovalPill marks a controller with a change that waits for an approval and
 * names each change. It is no fault, so it is separate from StatusPill.
 */
export function ApprovalPill({ approvals }: { approvals?: PendingApproval[] }) {
  if (!approvals?.length) return null;
  return (
    <span className={styles.pill}>Approval needed: {approvals.join(", ")}</span>
  );
}
