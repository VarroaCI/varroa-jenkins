import fs from "fs";
import path from "path";
import { describe, it, expect } from "vitest";

/** ruleBody returns the declarations of the first rule whose selector is `selector`. */
function ruleBody(css: string, selector: string): string {
  const start = css.indexOf(`${selector} {`);
  if (start === -1) throw new Error(`no rule for ${selector}`);
  const open = css.indexOf("{", start);
  const close = css.indexOf("}", open);
  return css.slice(open + 1, close);
}

const css = fs.readFileSync(path.join(__dirname, "form.module.css"), "utf-8");

describe("form field hierarchy", () => {
  it("gives a field label the text colour and a heavier weight", () => {
    const label = ruleBody(css, ".objectGroup :global(.control-label)");
    expect(label).toMatch(/font-weight:\s*600/);
    expect(label).toMatch(/color:\s*var\(--text\)/);
  });

  it("sets a description and a help text in the secondary colour at a smaller size", () => {
    const text = ruleBody(css, ".objectGroup :global(.help-block)");
    expect(text).toMatch(/color:\s*var\(--text-2\)/);
    expect(text).toMatch(/font-size:\s*0\.75rem/);
    expect(css).toMatch(/\.objectGroup :global\(\.field-description\),\s*\.objectGroup :global\(\.help-block\) \{/);
  });

  it("gives a map key label the same style as a field label", () => {
    const label = ruleBody(css, ".label");
    expect(label).toMatch(/font-weight:\s*600/);
    expect(label).toMatch(/color:\s*var\(--text\)/);
  });

  it("keeps a gap under each field but not under a map row", () => {
    expect(ruleBody(css, ".objectGroup :global(.rjsf-field):not(.mapRow)")).toMatch(/margin-bottom:\s*12px/);
  });
});
