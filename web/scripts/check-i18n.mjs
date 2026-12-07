// C11 i18n gate: (1) zh-CN and en-US have exactly the same keys, no empty
// text and the same {{placeholders}}; (2) no user-visible literal text in
// JSX/TSX outside translation calls (JSX text and user-visible attributes);
// (3) every literal t("...") key exists. Exits non-zero on any finding.
import ts from "typescript";
import { mkdtempSync, readFileSync, readdirSync, writeFileSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, relative } from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("..", import.meta.url));
const src = join(root, "src");
const problems = [];

async function loadLocale(lang) {
  const file = join(src, "i18n", "locales", lang, "index.ts");
  const out = ts.transpileModule(readFileSync(file, "utf8"), { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } });
  const dir = mkdtempSync(join(tmpdir(), "i18n-"));
  const js = join(dir, `${lang}.mjs`);
  writeFileSync(js, out.outputText.replace(/^import type .*$/gm, ""));
  return (await import(pathToFileURL(js).href)).default;
}

function flatten(obj, prefix = "", out = new Map()) {
  for (const [k, v] of Object.entries(obj)) {
    const key = prefix ? `${prefix}.${k}` : k;
    if (v && typeof v === "object") flatten(v, key, out);
    else out.set(key, v);
  }
  return out;
}

const placeholders = (s) => [...String(s).matchAll(/\{\{\s*(\w+)\s*\}\}/g)].map((m) => m[1]).sort().join(",");

const zh = flatten(await loadLocale("zh-CN"));
const en = flatten(await loadLocale("en-US"));
for (const [k, v] of zh) {
  if (!en.has(k)) problems.push(`en-US missing key ${k}`);
  if (typeof v !== "string" || v.trim() === "") problems.push(`zh-CN empty text ${k}`);
  else if (en.has(k) && placeholders(v) !== placeholders(en.get(k))) problems.push(`placeholder mismatch ${k}`);
}
for (const [k, v] of en) {
  if (!zh.has(k)) problems.push(`zh-CN missing key ${k}`);
  if (typeof v !== "string" || v.trim() === "") problems.push(`en-US empty text ${k}`);
}
const prefixes = new Set();
for (const k of zh.keys()) {
  const parts = k.split(".");
  for (let i = 1; i < parts.length; i++) prefixes.add(parts.slice(0, i).join("."));
}

// Literal fragments that are notation, not language: revision prefix,
// separators and check marks (docs/v2/GLOSSARY.md).
const ALLOWED_TEXT = /^[\sr·→✓—:,()\-/]*$/;
const VISIBLE_ATTRS = new Set(["aria-label", "title", "placeholder", "alt", "label"]);

function walk(dir) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) walk(p);
    else if (/\.tsx$/.test(name)) checkFile(p);
  }
}

function checkFile(file) {
  const sf = ts.createSourceFile(file, readFileSync(file, "utf8"), ts.ScriptTarget.ES2022, true, ts.ScriptKind.TSX);
  const at = (n) => `${relative(root, file)}:${sf.getLineAndCharacterOfPosition(n.getStart()).line + 1}`;
  const visit = (n) => {
    if (ts.isJsxText(n)) {
      const text = n.getText().trim();
      if (text && !ALLOWED_TEXT.test(text)) problems.push(`${at(n)} hardcoded JSX text "${text}"`);
    }
    if (ts.isJsxAttribute(n) && VISIBLE_ATTRS.has(n.name.getText()) && n.initializer && ts.isStringLiteral(n.initializer)) {
      problems.push(`${at(n)} hardcoded ${n.name.getText()}="${n.initializer.text}"`);
    }
    if (ts.isCallExpression(n) && n.expression.getText() === "t" && n.arguments.length > 0) {
      const a = n.arguments[0];
      if (ts.isStringLiteral(a) && !zh.has(a.text)) problems.push(`${at(n)} unknown key ${a.text}`);
      if (ts.isTemplateExpression(a)) {
        const head = a.head.text.replace(/\.$/, "");
        if (!prefixes.has(head)) problems.push(`${at(n)} unknown key prefix ${head}`);
      }
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
}
walk(src);

if (problems.length) {
  console.error(problems.join("\n"));
  console.error(`i18n check: ${problems.length} problem(s)`);
  process.exit(1);
}
console.log(`i18n check: ${zh.size} keys in zh-CN and en-US, no hardcoded UI text`);
