import { useId, type ReactNode } from "react";
import { Card } from "../../components/Card";
import styles from "./SectionCard.module.css";

/**
 * SectionCard is the one container of a part of the tenant home and of the
 * Secrets tab of the job page. It is a named region with an h2, so each part is a
 * peer of the others.
 */
export function SectionCard({
  title,
  note,
  headerRight,
  children,
}: {
  title: string;
  /** One short state beside the title. */
  note?: ReactNode;
  headerRight?: ReactNode;
  children: ReactNode;
}) {
  const id = useId();
  return (
    <section aria-labelledby={id} className={styles.section}>
      <Card
        title={
          <span className={styles.head}>
            <h2 id={id} className={styles.title}>{title}</h2>
            {note && <span className={styles.note}>{note}</span>}
          </span>
        }
        headerRight={headerRight}
      >
        {children}
      </Card>
    </section>
  );
}
