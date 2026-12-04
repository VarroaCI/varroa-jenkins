#!/usr/bin/env node
// Generate the Jenkins token sheet of the Varroa plugin.
//
// The output is plugin/src/main/webapp/varroa-tokens.css. It holds the design
// tokens of frontend/src/styles/tokens.css under the --varroa- prefix, so a
// Jenkins page can use them without a name clash. It also holds the lattice
// image of the login page as a data: URL.
//
// The generator reads three sources:
//   - frontend/src/styles/tokens.css: the :root and html[data-theme="dark"]
//     custom properties.
//   - frontend/src/pages/LoginPage.tsx: the path data of the honeycomb.
//   - frontend/src/pages/LoginPage.module.css: the comb opacity per scheme.
//
// Do not edit the generated file. Change a source and run this script.
//
// Usage (from frontend/):
//   npm run gen:jenkins-tokens          write the plugin file
//   node scripts/gen-jenkins-tokens.mjs --stdout   print the output only

import { readFileSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const frontendRoot = resolve(here, "..");
const sources = {
  tokensCss: resolve(frontendRoot, "src/styles/tokens.css"),
  loginPageTsx: resolve(frontendRoot, "src/pages/LoginPage.tsx"),
  loginCss: resolve(frontendRoot, "src/pages/LoginPage.module.css"),
};
const outputFile = resolve(here, "../../plugin/src/main/webapp/varroa-tokens.css");

const TILE_WIDTH = 72;
const TILE_HEIGHT = 41.5692;

function stripComments(css) {
  return css.replace(/\/\*[\s\S]*?\*\//g, "");
}

/** Returns the declarations of one rule body as [name, value] pairs. */
function declarations(body) {
  const out = [];
  for (const part of body.split(";")) {
    const i = part.indexOf(":");
    if (i < 0) continue;
    out.push([part.slice(0, i).trim(), part.slice(i + 1).trim()]);
  }
  return out;
}

/** Returns the custom properties of the rule whose selector is exactly `selector`. */
function customProperties(css, selector) {
  const props = new Map();
  for (const m of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (m[1].trim() !== selector) continue;
    for (const [name, value] of declarations(m[2])) {
      if (name.startsWith("--")) props.set(name, value);
    }
  }
  return props;
}

function prefixed(name) {
  return `--varroa-${name.slice(2)}`;
}

function prefixVars(value) {
  return value.replace(/var\(--([\w-]+)\)/g, "var(--varroa-$1)");
}

/** Escapes the characters that a data: URL in a CSS url() must not carry raw. */
function encodeDataUrl(s) {
  return s.replace(/%/g, "%25").replace(/#/g, "%23").replace(/</g, "%3C").replace(/>/g, "%3E");
}

function combImage(paths, stroke, strokeOpacity) {
  const d = paths.join(" ");
  return `url("data:image/svg+xml,${encodeDataUrl(
    `<svg xmlns='http://www.w3.org/2000/svg' width='${TILE_WIDTH}' height='${TILE_HEIGHT}'>` +
      `<path d='${d}' fill='none' stroke='${stroke}' stroke-opacity='${strokeOpacity}' stroke-width='1'/></svg>`,
  )}")`;
}

function block(selector, entries) {
  const lines = entries.map(([name, value]) => `  ${name}: ${value};`);
  return `${selector} {\n${lines.join("\n")}\n}\n`;
}

/**
 * Renders the Jenkins token sheet from the three source texts.
 * @param {{tokensCss: string, loginPageTsx: string, loginCss: string}} input
 * @returns {string} the complete CSS file
 */
export function renderJenkinsTokens({ tokensCss, loginPageTsx, loginCss }) {
  const css = stripComments(tokensCss);
  const light = customProperties(css, ":root");
  const dark = customProperties(css, 'html[data-theme="dark"]');

  const pattern = loginPageTsx.match(/<pattern id="login-comb"[\s\S]*?<\/pattern>/)?.[0] ?? "";
  const paths = [...pattern.matchAll(/<path d="([^"]+)"/g)].map((m) => m[1]);
  if (paths.length !== 5) {
    throw new Error(`expected 5 comb paths in LoginPage.tsx, found ${paths.length}`);
  }
  const lightOpacity = loginCss.match(/\.comb\s*\{[^}]*?opacity:\s*([\d.]+)/)?.[1];
  const darkOpacity = loginCss.match(/html\[data-theme="dark"\]\s+\.comb\s*\{\s*opacity:\s*([\d.]+)/)?.[1];
  if (!lightOpacity || !darkOpacity) {
    throw new Error("LoginPage.module.css must hold the light and dark .comb opacity");
  }
  const lightStroke = light.get("--border-strong");
  const darkStroke = dark.get("--border-strong");
  if (!lightStroke || !darkStroke) {
    throw new Error("tokens.css must define --border-strong in :root and in the dark theme");
  }

  const rootEntries = [];
  for (const [name, value] of light) rootEntries.push([prefixed(name), prefixVars(value)]);
  rootEntries.push(
    ["--varroa-color-scheme", "light"],
    ["--varroa-comb-opacity", lightOpacity],
    ["--varroa-lattice-image", combImage(paths, lightStroke, lightOpacity)],
    ["--varroa-lattice-mask", combImage(paths, "#000", "1")],
  );

  const darkEntries = [];
  for (const [name, value] of dark) darkEntries.push([prefixed(name), prefixVars(value)]);
  darkEntries.push(
    ["--varroa-color-scheme", "dark"],
    ["--varroa-comb-opacity", darkOpacity],
    ["--varroa-lattice-image", combImage(paths, darkStroke, darkOpacity)],
  );

  return [
    "/* Generated by frontend/scripts/gen-jenkins-tokens.mjs. Do not edit. */\n",
    block(":root", rootEntries),
    block(
      'html[data-theme^="dark"],html[data-varroa-scheme="dark"]:not([data-theme])',
      darkEntries,
    ),
  ].join("");
}

function readSources() {
  return {
    tokensCss: readFileSync(sources.tokensCss, "utf8"),
    loginPageTsx: readFileSync(sources.loginPageTsx, "utf8"),
    loginCss: readFileSync(sources.loginCss, "utf8"),
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const output = renderJenkinsTokens(readSources());
  if (process.argv.includes("--stdout")) {
    process.stdout.write(output);
  } else {
    writeFileSync(outputFile, output);
    console.log(`wrote ${outputFile}`);
  }
}
