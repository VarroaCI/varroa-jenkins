import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const GLOBAL = resolve(import.meta.dirname, "global.css");
const TOKENS = resolve(import.meta.dirname, "tokens.css");
const LOGIN_CSS = resolve(import.meta.dirname, "../pages/LoginPage.module.css");
const LOGIN_TSX = resolve(import.meta.dirname, "../pages/LoginPage.tsx");
const SIDEBAR_CSS = resolve(import.meta.dirname, "../components/Sidebar.module.css");

const read = (path: string) => readFileSync(path, "utf8");

/** Returns the joined bodies of every rule whose selector list names the selector. */
function ruleBody(css: string, selector: string): string {
  const stripped = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const bodies: string[] = [];
  for (const m of stripped.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const names = m[1].split(",").map((s) => s.trim());
    if (names.includes(selector)) bodies.push(m[2]);
  }
  if (bodies.length === 0) throw new Error(`no rule for ${selector}`);
  return bodies.join("\n");
}

/** Returns the value of a custom property declared in a rule body. */
function tokenValue(body: string, name: string): string | undefined {
  const m = new RegExp(`(?<![\\w-])${name}:\\s*([^;]+);`).exec(body);
  return m?.[1].trim();
}

/** Returns the stroke colour and opacity of the lattice data URI. */
function strokeOf(lattice: string): { colour: string; opacity: string } {
  const m = /stroke='%23([0-9A-Fa-f]{6})' stroke-opacity='([.\d]+)'/.exec(lattice);
  if (!m) throw new Error("no stroke in lattice image");
  return { colour: `#${m[1]}`, opacity: m[2] };
}

const tokens = read(TOKENS);
const global = read(GLOBAL);

describe("shared lattice image", () => {
  it("is defined in tokens.css on :root and on the dark theme selector only", () => {
    expect(tokens.match(/--lat-img:/g)?.length).toBe(2);
    expect(ruleBody(tokens, ":root")).toContain("--lat-img:");
    expect(ruleBody(tokens, 'html[data-theme="dark"]')).toContain("--lat-img:");
    expect(global).not.toContain("--lat-img:");
  });

  it("uses the --border-strong stroke at .5 in light", () => {
    const light = strokeOf(tokenValue(ruleBody(tokens, ":root"), "--lat-img") ?? "");
    expect(light.colour).toBe(tokenValue(ruleBody(tokens, ":root"), "--border-strong")?.toUpperCase());
    expect(light.opacity).toBe(".5");
  });

  it("uses the dark --border-strong stroke at .38 in dark", () => {
    const dark = strokeOf(tokenValue(ruleBody(tokens, 'html[data-theme="dark"]'), "--lat-img") ?? "");
    expect(dark.colour).toBe(
      tokenValue(ruleBody(tokens, 'html[data-theme="dark"]'), "--border-strong")?.toUpperCase(),
    );
    expect(dark.opacity).toBe(".38");
  });

  it("sets a 72 by 41.5692 pixel tile", () => {
    expect(tokenValue(ruleBody(tokens, ":root"), "--lat-size")).toBe("72px 41.5692px");
    expect(tokenValue(ruleBody(tokens, ":root"), "--lat-img")).toContain("width='72' height='41.5692'");
  });
});

describe("body page field", () => {
  const body = ruleBody(global, "body");

  it("paints one fade layer over the lattice", () => {
    expect(body).toContain(
      "background-image: radial-gradient(ellipse 118% 112% at 0% 0%, var(--bg) 60%, transparent 100%), var(--lat-img);",
    );
    expect(body.match(/radial-gradient\(/g)?.length).toBe(1);
  });

  it("sizes the layers and fixes them to the viewport", () => {
    expect(body).toContain("background-size: auto, var(--lat-size);");
    expect(body).toContain("background-attachment: fixed;");
  });

  it("keeps the page background colour token", () => {
    expect(body).toContain("background: var(--bg);");
  });

  it("changes the page colour and the fade layer in one frame on a theme change", () => {
    expect(body).not.toMatch(/transition/);
    expect(ruleBody(read(SIDEBAR_CSS), ".sidebar")).not.toMatch(/transition:[^;]*background/);
  });

  it("drops the lattice for print and for reduced transparency", () => {
    expect(global).toMatch(/@media print\s*\{\s*body\s*\{\s*background-image:\s*none;\s*\}\s*\}/);
    expect(global).toMatch(
      /@media \(prefers-reduced-transparency: reduce\)\s*\{\s*body\s*\{\s*background-image:\s*none;\s*\}\s*\}/,
    );
  });
});

describe("sign-in comb", () => {
  const comb = ruleBody(read(LOGIN_CSS), ".comb");

  it("reads the shared lattice image and tile size", () => {
    expect(comb).toContain("background-image: var(--lat-img);");
    expect(comb).toContain("background-size: var(--lat-size);");
  });

  it("keeps the box of the former SVG comb", () => {
    expect(comb).toContain("top: -10%;");
    expect(comb).toContain("left: -10%;");
    expect(comb).toContain("width: 100%;");
    expect(comb).toContain("height: 100%;");
  });

  it("holds no opacity or colour of its own", () => {
    expect(comb).not.toMatch(/opacity|color|#[0-9a-fA-F]{3,8}\b/);
  });

  it("is a div with no SVG pattern", () => {
    const tsx = read(LOGIN_TSX);
    expect(tsx).toContain('<div className={styles.comb} aria-hidden="true" />');
    expect(tsx).not.toContain("login-comb");
  });
});
