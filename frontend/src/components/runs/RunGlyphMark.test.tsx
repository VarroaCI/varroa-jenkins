import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { RunGlyphMark } from "./RunGlyphMark";
import { DUPLICATE_RUN_NOTE, runGlyph, runGlyphChar, runGlyphLabel, runTone } from "./runGlyph";
import styles from "./RunGlyphMark.module.css";
import { RUN_STATE_SAMPLES } from "../../test/runStates";

describe("RunGlyphMark", () => {
  it.each(RUN_STATE_SAMPLES)("draws the %s state with its word, its mark, and its tone", (sample) => {
    render(<RunGlyphMark run={sample} />);
    const glyph = runGlyph(sample);
    const mark = screen.getByRole("img", { name: runGlyphLabel(glyph) });
    expect(mark.textContent).toBe(runGlyphChar(glyph));
    expect(mark).toHaveClass(styles[runTone(glyph)]);
  });

  it("gives a duplicate run its note as the title", () => {
    render(<RunGlyphMark run={{ status: "DUPLICATE" }} />);
    expect(screen.getByRole("img", { name: "Duplicate" })).toHaveAttribute("title", DUPLICATE_RUN_NOTE);
  });
});
