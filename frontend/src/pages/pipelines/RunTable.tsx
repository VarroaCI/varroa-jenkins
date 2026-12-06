import type { ReactNode } from "react";
import { RUN_WIDE_COLUMN } from "../../components/runs/RunRow";
import tableStyles from "../tables.module.css";
import styles from "./RunTable.module.css";

/** RUN_COLUMNS are the seven columns of a run table, in order. */
export const RUN_COLUMNS = ["Status", "Run", "Tenant", "Actor", "Branch", "Started", "Duration"] as const;

/** RUN_WIDE_COLUMNS are the columns that the five-column form hides. The run line names both. */
export const RUN_WIDE_COLUMNS: readonly (typeof RUN_COLUMNS)[number][] = ["Tenant", "Actor"];

export interface RunTableProps {
  /** The header cells. The plain column names are the default. */
  head?: ReactNode;
  children: ReactNode;
}

/**
 * RunTable is the one frame of a fleet run table. The command center draws
 * its rows inside it. The frame is the size container of the table, so the
 * width of the frame decides which columns show.
 */
export function RunTable({ head, children }: RunTableProps) {
  return (
    <div className={`${tableStyles.tableScroll} ${styles.frame}`}>
      <table className={`${tableStyles.dataTable} ${styles.table}`}>
        <thead>
          <tr>
            {head ??
              RUN_COLUMNS.map((label) => (
                <th key={label} scope="col" className={RUN_WIDE_COLUMNS.includes(label) ? RUN_WIDE_COLUMN : undefined}>
                  {label}
                </th>
              ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}
