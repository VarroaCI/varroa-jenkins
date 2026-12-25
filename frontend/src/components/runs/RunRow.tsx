import { useState, type KeyboardEvent } from "react";
import { Link } from "react-router-dom";
import { MoreVertical } from "lucide-react";
import type { FleetRunRow } from "../../types";
import { age } from "../activityTimeline.util";
import { runActorText, runHref, runSecondLine, runTiming, runTitle } from "./runRowText";
import { RunGlyphMark } from "./RunGlyphMark";
import { rerunRefusalText } from "./rerunRefusal";
import { isTerminalRunStatus } from "./runGlyph";
import styles from "./RunRow.module.css";

export interface RunRowProps {
  run: FleetRunRow;
  now: number;
  /** The cluster of the caller's own controller. A run on another cluster shows its cluster. */
  localCluster?: string;
  onRerun: (r: FleetRunRow) => void;
  onCancel: (r: FleetRunRow) => void;
  /** True for a run that a fold row holds. The row indents its run cell. */
  nested?: boolean;
}

export interface RunTenantCellProps {
  run: FleetRunRow;
  /** The cluster of the caller's own controller. A run on another cluster shows its cluster. */
  localCluster?: string;
}

/**
 * RUN_WIDE_COLUMN marks each Tenant and Actor cell, header cells included.
 * The five-column form of the run table hides these two columns, because the
 * run line names the tenant and the actor.
 */
export const RUN_WIDE_COLUMN = styles.wideOnly;

function isRemoteRun(run: FleetRunRow, localCluster?: string): boolean {
  return localCluster !== undefined && run.cluster !== localCluster;
}

/**
 * RunTenantCell shows the tenant of a run, and the cluster of a run on
 * another cluster. The run line names the tenant, so a stacked row shows only
 * the cluster chip, and it hides a cell with no chip.
 */
export function RunTenantCell({ run, localCluster }: RunTenantCellProps) {
  const remote = isRemoteRun(run, localCluster);
  const base = `${styles.tenantCell} ${RUN_WIDE_COLUMN}`;
  return (
    <td className={remote ? base : `${base} ${styles.tenantOnly}`}>
      <span className={styles.tenantName}>{run.tenant}</span>
      {remote && <span className={styles.chip}>{run.cluster}</span>}
    </td>
  );
}

/**
 * RunLineChip shows the cluster of a run on another cluster at the end of the
 * run line. Only the five-column form shows it, because that form hides the
 * Tenant column and its cluster chip.
 */
export function RunLineChip({ run, localCluster }: RunTenantCellProps) {
  if (!isRemoteRun(run, localCluster)) return null;
  return <span className={`${styles.chip} ${styles.clusterInLine}`}>{run.cluster}</span>;
}

/**
 * RunRow renders one run of the fleet feed as one table row. Its kebab
 * holds Open, and the write actions only when the BFF reports canWrite.
 */
export function RunRow({ run, now, localCluster, onRerun, onCancel, nested = false }: RunRowProps) {
  const [menuOpen, setMenuOpen] = useState(false);
  const href = runHref(run.tenant, run.jobPath ?? "", run.runId);
  const started = run.startedAt ?? run.queuedAt ?? run.createdAt;
  const canRerun = run.canWrite && isTerminalRunStatus(run.status);
  const rerunRefusal = rerunRefusalText(run.rerunRefusal);
  const canCancel = run.canWrite && (run.status === "QUEUED" || run.status === "RUNNING");

  const closeMenu = () => setMenuOpen(false);
  const onMenuKey = (e: KeyboardEvent<HTMLDivElement>) => {
    if (e.key === "Escape") closeMenu();
  };

  return (
    <tr className={nested ? `${styles.row} ${styles.hasMenu} ${styles.nested}` : `${styles.row} ${styles.hasMenu}`}>
      <td className={styles.statusCell}>
        <RunGlyphMark run={run} />
      </td>
      <td className={styles.runCell}>
        <Link to={href} className={styles.title}>
          {runTitle(run)}
        </Link>
        <div className={styles.second}>
          {runSecondLine(run)}
          <RunLineChip run={run} localCluster={localCluster} />
        </div>
      </td>
      <RunTenantCell run={run} localCluster={localCluster} />
      <td className={`${styles.actorCell} ${styles.actorInLine} ${RUN_WIDE_COLUMN}`}>{runActorText(run) ?? ""}</td>
      <td className={styles.branchCell}>{run.branch ? <span className={styles.chip}>{run.branch}</span> : null}</td>
      <td className={styles.startedCell}>{age(started, { now })}</td>
      <td className={styles.durationCell}>
        <span className={styles.timing}>{runTiming(run, now)}</span>
        <div className={styles.kebabWrap} onKeyDown={onMenuKey}>
          <button
            type="button"
            className={styles.kebab}
            aria-label={`Actions for ${runTitle(run)}`}
            aria-haspopup="menu"
            aria-expanded={menuOpen}
            onClick={() => setMenuOpen((open) => !open)}
          >
            <MoreVertical size={16} aria-hidden="true" />
          </button>
          {menuOpen && (
            <div role="menu" className={styles.menu}>
              <Link role="menuitem" to={href} className={styles.menuItem} onClick={closeMenu}>
                Open
              </Link>
              {canRerun && (
                <button
                  type="button"
                  role="menuitem"
                  className={styles.menuItem}
                  disabled={!!rerunRefusal}
                  title={rerunRefusal}
                  onClick={() => {
                    closeMenu();
                    onRerun(run);
                  }}
                >
                  Re-run
                </button>
              )}
              {canCancel && (
                <button
                  type="button"
                  role="menuitem"
                  className={styles.menuItem}
                  onClick={() => {
                    closeMenu();
                    onCancel(run);
                  }}
                >
                  Cancel
                </button>
              )}
            </div>
          )}
        </div>
      </td>
    </tr>
  );
}
