import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative, resolve, sep } from "node:path";
import ts from "typescript";
import { UI_COPY_ALLOWLIST, type UiCopyAllowlistEntry } from "./uiCopy.allowlist";

// The UI copy lint. It reads the copy of every non-test source file under src
// and reports each string that breaks a rule in frontend/AGENTS.md ("UI copy").
// Rule ids: filler, marketing, first-person, dash, aside, contraction, exclaim,
// title-case, long-hint, terms.
//
// The scan reads the copy that the extractor reaches: JSX text (merged per
// element), the string and template literals of the attributes in
// COPY_ATTRIBUTES, the first argument of the calls in COPY_CALLS, and the
// string branches of JSX expression children. Copy in object literals (for
// example the nav descriptions) is not scanned.
// A hit with no entry in uiCopy.allowlist.ts fails the test. So does an entry
// that matches no hit.

const srcDir = resolve(import.meta.dirname);

const COPY_ATTRIBUTES = new Set([
  "title",
  "placeholder",
  "aria-label",
  "ariaLabel",
  "label",
  "message",
  "description",
  "hint",
  "body",
  "sub",
  "detail",
  "alt",
  "emptyMessage",
]);

const COPY_CALLS = new Set([
  "toast",
  "setError",
  "setRefusal",
  "setActionError",
  "fail",
  "window.confirm",
]);

const COPY_CONSTRUCTORS = new Set(["ApiError"]);

// Words that keep their capital letter in sentence case.
const PROPER_NOUNS = new Set([
  "Varroa",
  "Jenkins",
  "JCasC",
  "Kubernetes",
  "Prometheus",
  "OpenTelemetry",
  "StatefulSet",
  "Tenant",
  "CellPool",
  "Dex",
  "NATS",
  "Forgejo",
  "Gitea",
  "GitHub",
  "GitLab",
  "Git",
  "Docker",
  "Helm",
  "Groovy",
  "Linux",
  "Windows",
  "Postgres",
  "PostgreSQL",
  "Slack",
  "Vite",
  "React",
  "Kind",
  "Markdown",
]);

// Term drifts that the product names differently.
const TERM_DRIFT: RegExp[] = [
  /Catalog Browser/,
  /PodTemplates/,
  /Pre-flight/,
  /\bRun again\b/i,
  /\bRole Ref\b/,
  /(?<!Varroa |Jenkins )Role Bindings/,
];

const FILLER =
  /\b(please|simply|easily|automatically|currently)\b|\bjust\b(?! now)|right now|at the moment|feel free|don.t worry|are you sure|to get started|\bclick\b|nothing is lost|\bsafely\b/i;
const MARKETING = /\b(seamless(ly)?|powerful|effortless(ly)?|discover|real-time)\b/i;
const FIRST_PERSON = /\b(we|our|us)\b/i;
const DASH = / — | -- |\S - \S|\S—\S/;
const ASIDE = /^(Note|Tip|Heads up):|\(click to/i;
const CONTRACTION =
  /n(?:'|’|&apos;)t\b|(?:'|’|&apos;)(?:re|ll|ve|m|d)\b|\b(?:it|he|she|that|what|who|where|here|there|how)(?:'|’|&apos;)s\b/i;
const EXCLAIM = /[A-Za-z0-9)]!\s*$/;

interface Rule {
  id: string;
  violates: (text: string) => boolean;
}

function isTitleCaseLabel(text: string): boolean {
  const trimmed = text.trim();
  if (/[.!?:;,]$/.test(trimmed)) return false;
  if (/[{}()[\]/\\=@#"<>]/.test(trimmed)) return false;
  const words = trimmed.split(/\s+/);
  if (words.length < 2 || words.length > 6) return false;
  // Two capitalised words that are not proper nouns make a violation. A label
  // with one such word, such as "Jenkins Settings", passes. That limit is
  // accepted: a stricter rule flags symbol-led labels and needs a wider allowlist.
  let capitalised = 0;
  for (const word of words) {
    const bare = word.replace(/^[^A-Za-z]+|[^A-Za-z]+$/g, "");
    if (!/^[A-Z][a-z]+$/.test(bare)) continue;
    if (PROPER_NOUNS.has(bare)) continue;
    capitalised += 1;
  }
  return capitalised >= 2;
}

function sentenceCount(text: string): number {
  return text
    .split(/[.!?](?=\s|$)/)
    .map((part) => part.trim())
    .filter((part) => part.length > 0).length;
}

const RULES: Rule[] = [
  { id: "filler", violates: (t) => FILLER.test(t) },
  { id: "marketing", violates: (t) => MARKETING.test(t) },
  { id: "first-person", violates: (t) => FIRST_PERSON.test(t) },
  { id: "dash", violates: (t) => DASH.test(t) },
  { id: "aside", violates: (t) => ASIDE.test(t) },
  { id: "contraction", violates: (t) => CONTRACTION.test(t) },
  { id: "exclaim", violates: (t) => EXCLAIM.test(t) },
  { id: "title-case", violates: isTitleCaseLabel },
  { id: "long-hint", violates: (t) => sentenceCount(t) > 3 },
  { id: "terms", violates: (t) => TERM_DRIFT.some((re) => re.test(t)) },
];

// Each string literal of an expression, with each template substitution as {x}.
function stringsOf(expr: ts.Expression): string[] {
  if (ts.isParenthesizedExpression(expr)) return stringsOf(expr.expression);
  if (ts.isStringLiteral(expr) || ts.isNoSubstitutionTemplateLiteral(expr)) {
    return [expr.text];
  }
  if (ts.isTemplateExpression(expr)) {
    return [
      expr.head.text + expr.templateSpans.map((s) => "{x}" + s.literal.text).join(""),
    ];
  }
  if (ts.isConditionalExpression(expr)) {
    return [...stringsOf(expr.whenTrue), ...stringsOf(expr.whenFalse)];
  }
  if (ts.isBinaryExpression(expr)) {
    const op = expr.operatorToken.kind;
    if (
      op === ts.SyntaxKind.AmpersandAmpersandToken ||
      op === ts.SyntaxKind.BarBarToken ||
      op === ts.SyntaxKind.QuestionQuestionToken
    ) {
      return [...stringsOf(expr.left), ...stringsOf(expr.right)];
    }
  }
  return [];
}

// The text of one JSX element, merged from its text children. A child element
// or an expression leaves a {x} mark.
function jsxElementText(node: ts.JsxElement | ts.JsxFragment): string {
  const parts: string[] = [];
  for (const child of node.children) {
    if (ts.isJsxText(child)) {
      parts.push(child.getText());
    } else if (ts.isJsxExpression(child)) {
      if (child.expression) parts.push(" {x} ");
    } else {
      parts.push(" {x} ");
    }
  }
  const text = parts.join("").replace(/\s+/g, " ").trim();
  return text.replace(/\{x\}/g, "").trim() === "" ? "" : text;
}

function collectFromSource(file: string, source: string): string[] {
  const out: string[] = [];
  const sf = ts.createSourceFile(
    file,
    source,
    ts.ScriptTarget.Latest,
    true,
    file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS,
  );
  const visit = (node: ts.Node): void => {
    if (ts.isJsxElement(node) || ts.isJsxFragment(node)) {
      const text = jsxElementText(node);
      if (text) out.push(text);
    }
    if (ts.isJsxExpression(node) && node.expression && node.parent && (ts.isJsxElement(node.parent) || ts.isJsxFragment(node.parent))) {
      out.push(...stringsOf(node.expression));
    }
    if (ts.isJsxAttribute(node) && COPY_ATTRIBUTES.has(node.name.getText())) {
      const init = node.initializer;
      if (init && ts.isStringLiteral(init)) out.push(init.text);
      else if (init && ts.isJsxExpression(init) && init.expression) {
        out.push(...stringsOf(init.expression));
      }
    }
    if (ts.isCallExpression(node)) {
      const callee = node.expression.getText();
      if (COPY_CALLS.has(callee) && node.arguments.length > 0) {
        out.push(...stringsOf(node.arguments[0]));
      }
    }
    // ApiError(status, message, body?): the message is the second argument.
    if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && COPY_CONSTRUCTORS.has(node.expression.text) && node.arguments && node.arguments.length > 1) {
      out.push(...stringsOf(node.arguments[1]));
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
  return out;
}

function listSourceFiles(dir: string): string[] {
  const files: string[] = [];
  for (const entry of readdirSync(dir).sort()) {
    const full = join(dir, entry);
    const rel = relative(srcDir, full).split(sep).join("/");
    if (statSync(full).isDirectory()) {
      if (rel === "test" || rel === "types") continue;
      files.push(...listSourceFiles(full));
      continue;
    }
    if (!/\.tsx?$/.test(entry)) continue;
    if (/\.test\.tsx?$/.test(entry) || /\.d\.ts$/.test(entry)) continue;
    if (rel === "uiCopy.allowlist.ts") continue;
    files.push(full);
  }
  return files;
}

interface Hit {
  file: string;
  rule: string;
  text: string;
}

function collectHits(): { hits: Hit[]; scanned: number } {
  const seen = new Set<string>();
  const hits: Hit[] = [];
  let scanned = 0;
  for (const full of listSourceFiles(srcDir)) {
    const file = relative(srcDir, full).split(sep).join("/");
    const source = readFileSync(full, "utf8");
    for (const text of collectFromSource(file, source)) {
      scanned += 1;
      for (const rule of RULES) {
        if (!rule.violates(text)) continue;
        const key = `${file}\u0000${rule.id}\u0000${text}`;
        if (seen.has(key)) continue;
        seen.add(key);
        hits.push({ file, rule: rule.id, text });
      }
    }
  }
  hits.sort((a, b) => (a.file + a.rule + a.text).localeCompare(b.file + b.rule + b.text));
  return { hits, scanned };
}

const matches = (entry: UiCopyAllowlistEntry, hit: Hit): boolean =>
  entry.file === hit.file && entry.rule === hit.rule && entry.text === hit.text;

const describeHit = (hit: Hit): string => `${hit.file} [${hit.rule}] ${JSON.stringify(hit.text)}`;

describe("UI copy lint", () => {
  const { hits, scanned } = collectHits();

  it("finds the copy of the source tree", () => {
    expect(scanned).toBeGreaterThan(500);
  });

  it("flags each rule on a known bad string", () => {
    const flagged = (text: string) => RULES.filter((r) => r.violates(text)).map((r) => r.id);
    expect(flagged("Please wait")).toContain("filler");
    expect(flagged("Run again")).toContain("terms");
    expect(flagged("Don't retry")).toContain("contraction");
    expect(flagged("Stopped - not serving")).toContain("dash");
    expect(flagged("Power On")).toContain("title-case");
    expect(flagged("We could not find that page.")).toContain("first-person");
    expect(flagged("Hibernated")).toEqual([]);
  });

  it("reports no copy that breaks a rule without an allowlist entry", () => {
    const unlisted = hits.filter((hit) => !UI_COPY_ALLOWLIST.some((e) => matches(e, hit)));
    expect(unlisted.map(describeHit)).toEqual([]);
  });

  it("reports no allowlist entry that matches no copy", () => {
    const stale = UI_COPY_ALLOWLIST.filter((e) => !hits.some((hit) => matches(e, hit)));
    expect(stale.map((e) => `${e.file} [${e.rule}] ${JSON.stringify(e.text)}`)).toEqual([]);
  });
});
