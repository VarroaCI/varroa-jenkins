import type { PreflightCheck } from "../types";
import styles from "./PreflightCheckList.module.css";

// PreflightCheckList lists the checks of a refused controller write. It renders
// nothing for an empty list. It has no role: a surface that shows the list
// owns the alert around it.
export function PreflightCheckList({ checks }: { checks: PreflightCheck[] }) {
  if (checks.length === 0) return null;
  return (
    <div className={styles.checkList}>
      {checks.map((c, i) => (
        <div key={`${c.id}-${i}`} className={styles.checkItem}>
          <span
            className={`${styles.ck} ${c.status === "pass" ? styles.ckOk : c.status === "warn" ? styles.ckWarn : styles.ckFail}`}
          >
            {c.status === "pass" ? "✓" : c.status === "warn" ? "!" : "✗"}
          </span>
          <span>
            {c.id}: {c.message}
          </span>
        </div>
      ))}
    </div>
  );
}
