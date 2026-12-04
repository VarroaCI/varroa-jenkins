import { describe, expect, it } from "vitest";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

// The plugin files below live outside frontend/. Each literal names one file,
// so ciPathFilter.test.ts requires the frontend rules of both pr.yaml copies
// to name it too.
const TOKENS = resolve(import.meta.dirname, "../../../plugin/src/main/webapp/varroa-tokens.css");
const BAR = resolve(import.meta.dirname, "../../../plugin/src/main/webapp/varroa-bar.css");
const BANNER = resolve(import.meta.dirname, "../../../plugin/src/main/webapp/banner.js");
const THEME = resolve(import.meta.dirname, "../../../plugin/src/main/webapp/varroa-theme.css");
const SCHEME = resolve(import.meta.dirname, "../../../plugin/src/main/webapp/varroa-scheme.js");
const GENERATOR = resolve(import.meta.dirname, "../../scripts/gen-jenkins-tokens.mjs");

const read = (path: string) => readFileSync(path, "utf8");

function stripComments(css: string): string {
  return css.replace(/\/\*[\s\S]*?\*\//g, "");
}

/** Returns each rule of a flat stylesheet as its selector text and body. */
function rules(css: string): { selector: string; body: string }[] {
  return [...stripComments(css).matchAll(/([^{}]+)\{([^{}]*)\}/g)].map((m) => ({
    selector: m[1].trim(),
    body: m[2],
  }));
}

/** Returns every selector of a stylesheet, outside keyframes and at-rule preludes. */
function selectorsOf(css: string): string[] {
  const noKeyframes = stripComments(css).replace(/@keyframes[^{]*\{(?:[^{}]*\{[^{}]*\})*\s*\}/g, "");
  const out: string[] = [];
  for (const m of noKeyframes.matchAll(/([^{}]+)\{/g)) {
    const selector = m[1].trim();
    if (selector.startsWith("@")) continue;
    out.push(...selector.split(",").map((s) => s.trim()));
  }
  return out;
}

const HEX = /#[0-9a-fA-F]{3,8}\b/;

/** Returns each declaration of a rule body as [property, value]. */
function declarations(body: string): [string, string][] {
  return body
    .split(";")
    .map((d) => d.trim())
    .filter((d) => d.length > 0)
    .map((d) => {
      const at = d.indexOf(":");
      return [d.slice(0, at).trim(), d.slice(at + 1).trim()] as [string, string];
    });
}

describe("generated Jenkins token sheet", () => {
  it("equals the output of the generator", () => {
    const output = execFileSync(process.execPath, [GENERATOR, "--stdout"], { encoding: "utf8" });
    expect(output).toBe(read(TOKENS));
  });

  it("sets the light and dark spot values", () => {
    const light = rules(read(TOKENS)).find((r) => r.selector === ":root");
    const dark = rules(read(TOKENS)).find((r) => r.selector.startsWith('html[data-theme^="dark"]'));
    expect(light?.body).toContain("--varroa-bg: #FAF6EC;");
    expect(dark?.body).toContain("--varroa-bg: #14100A;");
  });

  it("sets its custom properties only on :root and the dark selector", () => {
    const selectors = rules(read(TOKENS)).map((r) => r.selector);
    expect(selectors).toEqual([
      ":root",
      'html[data-theme^="dark"],html[data-varroa-scheme="dark"]:not([data-theme])',
    ]);
  });

  it("uses no !important", () => {
    expect(read(TOKENS)).not.toContain("!important");
  });
});

describe("Varroa bar stylesheet", () => {
  it("starts every selector with #varroa-banner", () => {
    for (const selector of selectorsOf(read(BAR))) {
      expect(selector.startsWith("#varroa-banner"), selector).toBe(true);
    }
  });

  it("names every keyframes rule with the vb- prefix", () => {
    const names = [...read(BAR).matchAll(/@keyframes\s+([\w-]+)/g)].map((m) => m[1]);
    expect(names.length).toBeGreaterThan(0);
    for (const name of names) expect(name.startsWith("vb-"), name).toBe(true);
  });

  it("holds no hex literal and no !important", () => {
    expect(read(BAR)).not.toMatch(HEX);
    expect(read(BAR)).not.toContain("!important");
  });
});

describe("Varroa banner script", () => {
  it("sets no style, no cssText, and no innerHTML", () => {
    const js = read(BANNER);
    expect(js).not.toContain(".style.");
    expect(js).not.toContain("cssText");
    expect(js).not.toContain("innerHTML");
  });

  it("holds no hex literal and no !important", () => {
    const js = read(BANNER);
    expect(js).not.toMatch(HEX);
    expect(js).not.toContain("!important");
  });
});

describe("Varroa theme stylesheet", () => {
  it("uses only the :root, html[data-theme], and #page-header selectors", () => {
    expect(rules(read(THEME)).map((r) => r.selector)).toEqual([
      ":root, html[data-theme]",
      "#page-header",
    ]);
  });

  it("sets only custom properties and color-scheme on the root rule", () => {
    const root = rules(read(THEME))[0];
    for (const [property] of declarations(root.body)) {
      expect(property === "color-scheme" || property.startsWith("--"), property).toBe(true);
    }
  });

  it("sets only the background image and size on #page-header", () => {
    const header = rules(read(THEME))[1];
    const properties = declarations(header.body).map(([property]) => property).sort();
    expect(properties).toEqual(["background-image", "background-size"]);
  });

  it("reads only tokens that the token sheet defines", () => {
    const used = [...stripComments(read(THEME)).matchAll(/var\((--varroa-[\w-]+)\)/g)].map((m) => m[1]);
    expect(used.length).toBeGreaterThan(0);
    const tokens = read(TOKENS);
    for (const name of used) {
      expect(tokens, name).toContain(`${name}:`);
    }
  });

  it("holds no hex literal and no !important", () => {
    expect(stripComments(read(THEME))).not.toMatch(HEX);
    expect(read(THEME)).not.toContain("!important");
  });
});

describe("Varroa scheme script", () => {
  it("sets no style, no cssText, no innerHTML, no hex literal, and no !important", () => {
    const js = read(SCHEME);
    expect(js).not.toContain(".style.");
    expect(js).not.toContain("cssText");
    expect(js).not.toContain("innerHTML");
    expect(js).not.toMatch(HEX);
    expect(js).not.toContain("!important");
  });

  it("writes only the data-varroa-scheme attribute", () => {
    const names = new Set([...read(SCHEME).matchAll(/setAttribute\('([^']+)'/g)].map((m) => m[1]));
    expect(names).toEqual(new Set(["data-varroa-scheme"]));
  });
});
