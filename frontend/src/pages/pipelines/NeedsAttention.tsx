import { useState } from "react";
import { Link } from "react-router-dom";
import { Button } from "../../components/Button";
import { plural } from "../../lib/plural";
import { SectionCard } from "./SectionCard";
import type { HomeTab, TenantProblem } from "./tenantProblems";
import styles from "./NeedsAttention.module.css";

/** SHOWN_ROWS keeps the tab row on the first screen of a phone. */
const SHOWN_ROWS = 3;

const TAB_NAMES: Record<HomeTab, string> = {
  pipelines: "Pipelines",
  tasks: "Agent tasks",
  secrets: "Secrets",
  locks: "Locks",
  runners: "Runners",
};

/**
 * NeedsAttention lists the problems of a tenant above the tabs, wherever their part
 * lives. Each row links the tab with the detail. It renders nothing with no problem.
 */
export function NeedsAttention({
  problems,
  tabHref,
  onOpen,
}: {
  problems: TenantProblem[];
  /** The address of a tab. It keeps the other parameters. */
  tabHref: (tab: HomeTab) => string;
  /** Moves the focus to the tab that a link opens. */
  onOpen: (tab: HomeTab) => void;
}) {
  const [all, setAll] = useState(false);
  if (problems.length === 0) return null;
  const rows = all ? problems : problems.slice(0, SHOWN_ROWS);
  return (
    <div className={styles.wrap}>
      <SectionCard title="Needs attention" note={plural(problems.length, "problem", "problems")}>
        <ul className={styles.rows}>
          {rows.map((p) => (
            <li key={p.key} className={styles.row}>
              <span className={styles.badgeCell}>
                <span className={p.tone === "bad" ? styles.badgeBad : styles.badgeWarn}>{p.badge}</span>
              </span>
              <span className={styles.text}>
                {p.subject && <><b>{p.subject}</b> </>}
                {p.text}
              </span>
              <span className={styles.detail}>{p.detail}</span>
              {p.tab && (
                <Link className={styles.link} to={tabHref(p.tab)} onClick={() => onOpen(p.tab!)}>
                  {TAB_NAMES[p.tab]}
                </Link>
              )}
            </li>
          ))}
        </ul>
        {problems.length > SHOWN_ROWS && (
          <div className={styles.more}>
            <Button size="sm" variant="ghost" aria-expanded={all} onClick={() => setAll((v) => !v)}>
              {all ? "Show less" : `Show ${problems.length - SHOWN_ROWS} more`}
            </Button>
          </div>
        )}
      </SectionCard>
    </div>
  );
}
