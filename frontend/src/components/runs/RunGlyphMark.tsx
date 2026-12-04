import { DUPLICATE_RUN_NOTE, runGlyph, runGlyphChar, runGlyphLabel, runTone, type RunState } from "./runGlyph";
import styles from "./RunGlyphMark.module.css";

export interface RunGlyphMarkProps {
  run: RunState;
  /** md is the fleet feed size. sm fits a table cell beside a build number. */
  size?: "md" | "sm";
}

/** RunGlyphMark is the one status mark for a run. Every run surface uses it. */
export function RunGlyphMark({ run, size = "md" }: RunGlyphMarkProps) {
  const glyph = runGlyph(run);
  const sizeClass = size === "sm" ? styles.sm : "";
  return (
    <span
      role="img"
      aria-label={runGlyphLabel(glyph)}
      title={glyph === "duplicate" ? DUPLICATE_RUN_NOTE : undefined}
      className={`${styles.glyph} ${sizeClass} ${styles[runTone(glyph)]}`}
    >
      {runGlyphChar(glyph)}
    </span>
  );
}
