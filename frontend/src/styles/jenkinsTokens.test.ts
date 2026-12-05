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
  it("uses only the :root, html[data-theme], body, frame mask, and frame background selectors", () => {
    expect(selectorsOf(read(THEME))).toEqual([
      ":root",
      "html[data-theme]",
      "body",
      ".app-page-frame__mask:before",
      ".app-page-frame__background:before",
      "body",
      ".app-page-frame__background:before",
    ]);
  });

  it("paints the page field once on the frame background, with an opaque colour", () => {
    const frames = rules(read(THEME)).filter((r) => r.selector === ".app-page-frame__background:before");
    expect(frames).toHaveLength(2);
    const base = declarations(frames[0].body);
    expect(base.map(([property]) => property).sort()).toEqual([
      "background-attachment",
      "background-color",
      "background-image",
      "background-repeat",
      "background-size",
    ]);
    expect(base).toContainEqual(["background-color", "var(--varroa-bg)"]);
    expect(declarations(frames[1].body).map(([property]) => property)).toEqual(["background-image"]);
  });

  it("sets no border, box-shadow, or z-index on the frame background", () => {
    const names = rules(read(THEME))
      .filter((r) => r.selector.startsWith(".app-page-frame__background"))
      .flatMap((r) => declarations(r.body).map(([property]) => property));
    for (const property of ["border", "border-radius", "box-shadow", "z-index", "inset"]) {
      expect(names, property).not.toContain(property);
    }
  });

  it("clears only the background of the frame mask", () => {
    const masks = rules(read(THEME)).filter((r) => r.selector === ".app-page-frame__mask:before");
    expect(masks).toHaveLength(1);
    expect(declarations(masks[0].body)).toEqual([["background", "none"]]);
  });

  it("keeps the ellipse outside the 720px query and the fade inside it", () => {
    const [wide, narrow] = stripComments(read(THEME)).split("@media (max-width: 720px)");
    expect(wide).toContain("radial-gradient(ellipse 60% 70% at 55% 45%");
    expect(narrow).toContain("linear-gradient(to bottom");
  });

  it("sets the page field pattern on body only inside the 720px query", () => {
    expect(read(THEME)).toMatch(/@media \(max-width: 720px\)\s*\{\s*body\s*\{/);
  });

  it("sets only custom properties and color-scheme on the root rule", () => {
    const root = rules(read(THEME))[0];
    for (const [property] of declarations(root.body)) {
      expect(property === "color-scheme" || property.startsWith("--"), property).toBe(true);
    }
  });

  it("sets only the background image, size, and attachment on body", () => {
    const bodies = rules(read(THEME)).filter((r) => r.selector === "body");
    expect(bodies).toHaveLength(2);
    const base = declarations(bodies[0].body).map(([property]) => property).sort();
    expect(base).toEqual(["background-attachment", "background-image", "background-size"]);
    const narrow = declarations(bodies[1].body).map(([property]) => property);
    expect(narrow).toEqual(["background-image"]);
  });

  it("sets no background on #page-header", () => {
    expect(read(THEME)).not.toContain("#page-header");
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
