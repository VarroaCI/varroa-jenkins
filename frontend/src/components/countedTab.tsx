import type { Tab } from "./Tabs";
import { plural } from "../lib/plural";
import styles from "./countedTab.module.css";

/**
 * countedTab builds a tab that shows a count and a problem mark. The accessible
 * name holds both in words. A phone shows no count, and it shows the mark as a
 * number. An undefined count is not known, so the tab shows none and never a zero.
 */
export function countedTab({
  id,
  label,
  count,
  noun,
  problems,
  failed = false,
}: {
  id: string;
  label: string;
  count?: number;
  /** The singular and the plural of the counted thing. */
  noun: [one: string, many: string];
  /** The number of problems. Leave it out for a tab that marks none. */
  problems?: number;
  /** True when the read behind the tab failed. */
  failed?: boolean;
}): Tab {
  const words = [label];
  if (failed) {
    words.push("could not be read");
  } else {
    if (count !== undefined) words.push(plural(count, noun[0], noun[1]));
    if (problems) words.push(plural(problems, "problem", "problems"));
    else if (problems === 0 && count !== undefined) words.push("no problems");
  }
  return {
    id,
    ariaLabel: words.join(", "),
    label: (
      <>
        {label}
        {!failed && count !== undefined && <span className={styles.count}>{count}</span>}
        {!failed && !!problems && (
          <span className={styles.mark}>
            {problems}
            <span className={styles.word}>{problems === 1 ? "problem" : "problems"}</span>
          </span>
        )}
        {failed && <span className={styles.failed}>!</span>}
      </>
    ),
  };
}
