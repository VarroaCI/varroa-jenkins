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

/** mediaBody returns the text of the first @media block whose query starts with `query`. */
function mediaBody(css: string, query: string): string {
  const start = css.indexOf(`@media ${query}`);
  if (start === -1) throw new Error(`no media block for ${query}`);
  const open = css.indexOf("{", start);
  let depth = 0;
  for (let i = open; i < css.length; i++) {
    if (css[i] === "{") depth++;
    if (css[i] === "}") {
      depth--;
      if (depth === 0) return css.slice(open + 1, i);
    }
  }
  throw new Error(`unclosed media block for ${query}`);
}

const css = fs.readFileSync(path.join(__dirname, "Topbar.module.css"), "utf-8");

describe("top bar layout", () => {
  it("the search keeps a 96px floor and its input can shrink", () => {
    expect(ruleBody(css, ".search")).toMatch(/min-width:\s*96px/);
    expect(ruleBody(css, ".search input")).toMatch(/min-width:\s*0/);
  });

  it("the crumbs truncate on one line", () => {
    const crumbs = ruleBody(css, ".crumbs");
    expect(crumbs).toMatch(/min-width:\s*0/);
    expect(crumbs).toMatch(/overflow:\s*hidden/);
    expect(crumbs).toMatch(/white-space:\s*nowrap/);
    expect(ruleBody(css, ".crumbs > span")).toMatch(/text-overflow:\s*ellipsis/);
  });

  it("between 640px and the docked width the hint hides and the padding narrows", () => {
    const mid = mediaBody(css, "(min-width: 640px) and (max-width: 1023.98px)");
    expect(ruleBody(mid, ".kbd")).toMatch(/display:\s*none/);
    expect(ruleBody(mid, ".topbar")).toMatch(/padding:\s*0 14px/);
  });

  it("below 640px the search takes no minimum width", () => {
    const phone = mediaBody(css, "(max-width: 639.98px)");
    expect(ruleBody(phone, ".search")).toMatch(/min-width:\s*0/);
  });
});
