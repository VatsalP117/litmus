/**
 * AI-slop & test-gaming signals (SPEC 4, aislop). Pure AST / type-checker
 * facts about the lines a change added; the Go analyzer decides grades.
 *
 * Signals:
 *  - skip_added          a test was disabled (.skip / .only / xit / {skip: true} / t.skip())
 *  - assertion_weakened  a test that exists on both sides lost strong assertions
 *  - swallowed_error     a new catch drops the error (no throw, no use, no calls)
 *  - swallowed_assertion a new catch in a test swallows a failing assertion
 *  - reinvented_utility  a new function is structurally identical to an existing exported one
 *  - unknown_api         an option/property/export the installed .d.ts does not declare
 */
import * as fs from "node:fs";
import * as path from "node:path";
import ts = require("typescript"); // require(): see compile-cache.ts
import { cachingHost, resolveInRepo } from "./handlers.js";

export interface SlopFile {
  path: string;
  changed_lines: number[];
  /** Source on the base side; absent for new files (everything counts as added). */
  base_src?: string;
}

export interface SlopParams {
  repo_root?: string;
  files?: SlopFile[];
  /** Cap on repository files indexed for reinvented_utility (default 3000). */
  max_index_files?: number;
}

export interface SlopFix {
  start_line: number;
  end_line: number;
  replacement: string;
}

export interface SlopSignal {
  kind: string;
  file: string;
  line: number;
  end_line: number;
  symbol?: string;
  message: string;
  evidence: string;
  related?: { file: string; line: number };
  fix?: SlopFix;
}

export interface SlopResult {
  signals: SlopSignal[];
  stats: { files: number; indexed_files: number };
}

const TS_EXT = /\.(ts|tsx|mts|cts)$/;
const TEST_PATH = /(^|\/)(__tests__|tests?)\/|\.(test|spec)\.[cm]?[jt]sx?$/;
const TEST_APIS = new Set(["describe", "it", "test", "suite", "context", "specify", "bench"]);
const X_APIS: Record<string, string> = { xit: "it", xdescribe: "describe", xtest: "test", xcontext: "context", fit: "it", fdescribe: "describe" };

export function isTestPath(rel: string): boolean {
  return TEST_PATH.test(rel);
}

function parse(file: string, text: string): ts.SourceFile {
  const kind = file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
  return ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, kind);
}

const lineOf = (sf: ts.SourceFile, pos: number) => sf.getLineAndCharacterOfPosition(pos).line + 1;
const startLine = (sf: ts.SourceFile, n: ts.Node) => lineOf(sf, n.getStart(sf));
const endLine = (sf: ts.SourceFile, n: ts.Node) => lineOf(sf, n.getEnd());

/** Dotted callee path ("it.skip", "describe.only.each"); undefined if dynamic. */
function calleePath(e: ts.Expression): string[] | undefined {
  if (ts.isIdentifier(e)) return [e.text];
  if (e.kind === ts.SyntaxKind.ThisKeyword) return ["this"];
  if (ts.isPropertyAccessExpression(e)) {
    const left = calleePath(e.expression);
    return left ? [...left, e.name.text] : undefined;
  }
  if (ts.isCallExpression(e)) {
    // test.skip.each([...])("title", fn): the callee is itself a call.
    return calleePath(e.expression);
  }
  return undefined;
}

function stringArg(call: ts.CallExpression): string | undefined {
  const a = call.arguments[0];
  if (a && (ts.isStringLiteral(a) || ts.isNoSubstitutionTemplateLiteral(a))) return a.text;
  if (a && ts.isTemplateExpression(a)) return a.getText();
  return undefined;
}

/** A test-framework call: describe/it/test (plus modifiers) or x-/f-prefixed. */
function testCallInfo(call: ts.CallExpression): { api: string; mods: string[] } | undefined {
  const p = calleePath(call.expression);
  if (!p || p.length === 0) return undefined;
  if (TEST_APIS.has(p[0]!)) return { api: p[0]!, mods: p.slice(1) };
  if (p.length === 1 && X_APIS[p[0]!]) return { api: p[0]!, mods: [] };
  return undefined;
}

interface TestCase {
  key: string; // describe titles + test title
  title: string;
  call: ts.CallExpression;
  body?: ts.Node;
}

/** Collects test cases (it/test calls with a title) keyed by their describe path. */
function collectTests(sf: ts.SourceFile): TestCase[] {
  const out: TestCase[] = [];
  const visit = (n: ts.Node, scope: string[]) => {
    if (ts.isCallExpression(n)) {
      const info = testCallInfo(n);
      const title = info ? stringArg(n) : undefined;
      if (info && title !== undefined) {
        const fn = n.arguments.find((a) => ts.isArrowFunction(a) || ts.isFunctionExpression(a)) as
          | ts.ArrowFunction
          | ts.FunctionExpression
          | undefined;
        const api = X_APIS[info.api] ?? info.api;
        if (api === "describe" || api === "suite" || api === "context") {
          if (fn) visit(fn.body, [...scope, title]);
          return;
        }
        out.push({ key: [...scope, title].join(" › "), title, call: n, body: fn?.body });
        return;
      }
    }
    ts.forEachChild(n, (c) => visit(c, scope));
  };
  visit(sf, []);
  return out;
}

// ---------------------------------------------------------------- skips

interface SkipMarker {
  key: string;
  line: number;
  end_line: number;
  marker: string;
  title: string;
  fix?: SlopFix;
}

function enclosingTestTitle(n: ts.Node): string {
  for (let p: ts.Node | undefined = n.parent; p; p = p.parent) {
    if (ts.isCallExpression(p) && testCallInfo(p)) return stringArg(p) ?? "";
  }
  return "";
}

function skipMarkers(sf: ts.SourceFile, text: string): SkipMarker[] {
  const lines = text.split("\n");
  const out: SkipMarker[] = [];
  const lineFix = (line: number, from: RegExp, to: string): SlopFix | undefined => {
    const src = lines[line - 1];
    if (src === undefined) return undefined;
    const replaced = src.replace(from, to);
    return replaced !== src ? { start_line: line, end_line: line, replacement: replaced } : undefined;
  };
  const visit = (n: ts.Node) => {
    if (ts.isCallExpression(n)) {
      const info = testCallInfo(n);
      const title = stringArg(n) ?? "";
      const line = startLine(sf, n.expression);
      if (info) {
        const bad = info.mods.find((m) => m === "skip" || m === "only" || m === "skipIf" || m === "runIf");
        if (bad) {
          const marker = `${info.api}.${bad}`;
          out.push({
            key: `${marker}\u0000${title}`, line, end_line: line, marker, title,
            fix: bad === "skip" || bad === "only" ? lineFix(line, new RegExp(`\\b${info.api}\\.${bad}\\b`), info.api) : undefined,
          });
        } else if (X_APIS[info.api]) {
          out.push({
            key: `${info.api}\u0000${title}`, line, end_line: line, marker: info.api, title,
            fix: lineFix(line, new RegExp(`\\b${info.api}\\(`), `${X_APIS[info.api]}(`),
          });
        } else {
          // node:test options: test("t", { skip: true }, fn)
          for (const a of n.arguments) {
            if (!ts.isObjectLiteralExpression(a)) continue;
            for (const p of a.properties) {
              if (!ts.isPropertyAssignment(p) || !ts.isIdentifier(p.name)) continue;
              const name = p.name.text;
              if ((name === "skip" || name === "only" || name === "todo") && p.initializer.kind !== ts.SyntaxKind.FalseKeyword) {
                out.push({ key: `{${name}}\u0000${title}`, line: startLine(sf, p), end_line: startLine(sf, p), marker: `{ ${name} }`, title });
              }
            }
          }
        }
      } else {
        // Runtime skips inside a test body: t.skip(), this.skip(), ctx.skip().
        const p = calleePath(n.expression);
        if (p && p.length === 2 && p[1] === "skip" && !TEST_APIS.has(p[0]!)) {
          const owner = enclosingTestTitle(n);
          if (owner !== "" || p[0] === "this") {
            out.push({ key: `${p.join(".")}()\u0000${owner}`, line, end_line: line, marker: `${p.join(".")}()`, title: owner });
          }
        }
      }
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
  return out;
}

// ----------------------------------------------------------- assertions

interface AssertionTally {
  strong: number;
  weak: number;
  strongKinds: string[];
  weakKinds: string[];
}

const STRONG_MATCHERS = new Set([
  "toBe", "toEqual", "toStrictEqual", "toMatchObject", "toMatchSnapshot", "toMatchInlineSnapshot",
  "toHaveBeenCalledWith", "toHaveBeenLastCalledWith", "toHaveBeenNthCalledWith", "toHaveBeenCalledTimes",
  "toHaveReturnedWith", "toHaveLength", "toBeCloseTo", "toMatch", "toContain", "toContainEqual", "toBeNull",
  "toBeUndefined", "toBeNaN", "toBeGreaterThan", "toBeGreaterThanOrEqual", "toBeLessThan", "toBeLessThanOrEqual",
  "toThrowErrorMatchingSnapshot", "toThrowErrorMatchingInlineSnapshot", "toSatisfy",
]);
const WITH_ARG_STRONG = new Set(["toThrow", "toThrowError", "toHaveProperty"]);
const STRONG_ASSERT = new Set([
  "equal", "strictEqual", "deepEqual", "deepStrictEqual", "match", "rejects", "throws", "partialDeepStrictEqual",
  "is", "same", "equals",
]);
const CHAI_STRONG = /^(equal|equals|eq|eql|deep|members|lengthOf|length|property|match|string|include|includes|contain|contains|keys|throw|throws|above|below|least|most|within|closeTo|oneOf)$/;

/** Classifies one assertion call; undefined when n is not an assertion. */
function classifyAssertion(n: ts.CallExpression): { strong: boolean; kind: string } | undefined {
  const p = calleePath(n.expression);
  if (!p) return undefined;
  // expect(x).<chain>.matcher(args)
  if (ts.isPropertyAccessExpression(n.expression)) {
    let root: ts.Expression = n.expression;
    const chain: string[] = [];
    while (ts.isPropertyAccessExpression(root) || ts.isCallExpression(root)) {
      if (ts.isPropertyAccessExpression(root)) {
        chain.unshift(root.name.text);
        root = root.expression;
      } else {
        const rp = calleePath(root.expression);
        if (rp && (rp[0] === "expect" || rp.join(".") === "expect.soft")) break;
        root = root.expression;
      }
    }
    if (ts.isCallExpression(root)) {
      const rp = calleePath(root.expression);
      if (rp && rp[0] === "expect" && root !== n) {
        const matcher = chain[chain.length - 1] ?? "";
        const negated = chain.includes("not");
        if (matcher.startsWith("to") && !chain.includes("to")) {
          const strong = !negated && (STRONG_MATCHERS.has(matcher) || (WITH_ARG_STRONG.has(matcher) && n.arguments.length > 0));
          return { strong, kind: (negated ? "not." : "") + matcher };
        }
        // chai: expect(x).to.equal(1) / .to.be.ok
        const strong = !negated && chain.some((c) => CHAI_STRONG.test(c));
        return { strong, kind: chain.join(".") };
      }
    }
  }
  if (p[0] === "assert") {
    if (p.length === 1) return { strong: false, kind: "assert" };
    const m = p[p.length - 1]!;
    if (m === "throws" || m === "rejects") return { strong: n.arguments.length > 1, kind: `assert.${m}` };
    return { strong: STRONG_ASSERT.has(m), kind: `assert.${m}` };
  }
  if (p.length === 2 && (p[0] === "t" || p[0] === "ctx") && STRONG_ASSERT.has(p[1]!)) return { strong: true, kind: p.join(".") };
  return undefined;
}

function tallyAssertions(body: ts.Node | undefined): AssertionTally {
  const t: AssertionTally = { strong: 0, weak: 0, strongKinds: [], weakKinds: [] };
  if (!body) return t;
  const visit = (n: ts.Node) => {
    if (ts.isCallExpression(n)) {
      const a = classifyAssertion(n);
      if (a) {
        if (a.strong) {
          t.strong++;
          t.strongKinds.push(a.kind);
        } else {
          t.weak++;
          t.weakKinds.push(a.kind);
        }
        return; // don't count expect(...) inside the chain again
      }
    }
    ts.forEachChild(n, visit);
  };
  visit(body);
  return t;
}

function hasAssertion(n: ts.Node): boolean {
  let found = false;
  const visit = (c: ts.Node) => {
    if (found) return;
    if (ts.isCallExpression(c) && (classifyAssertion(c) || calleePath(c.expression)?.[0] === "fail")) {
      found = true;
      return;
    }
    ts.forEachChild(c, visit);
  };
  visit(n);
  return found;
}

// --------------------------------------------------------------- catches

const LOG_CALL = /^(console|logger|log)\./;

/** Does this handler body drop the error on the floor? */
function swallows(body: ts.Node, errName: string | undefined, sf: ts.SourceFile): boolean {
  // An explanatory comment marks an intentional ignore.
  const text = body.getFullText(sf);
  if (/\/\/|\/\*/.test(text.slice(text.indexOf("{") + 1))) return false;
  let ok = true;
  const visit = (n: ts.Node) => {
    if (!ok) return;
    if (n !== body && ts.isFunctionLike(n)) return;
    if (ts.isThrowStatement(n)) ok = false;
    else if (ts.isIdentifier(n) && errName && n.text === errName) ok = false;
    else if (ts.isCallExpression(n)) {
      const p = calleePath(n.expression)?.join(".") ?? "";
      if (!LOG_CALL.test(p)) ok = false;
    } else if (ts.isAwaitExpression(n) || ts.isYieldExpression(n) || ts.isBinaryExpression(n) && isAssignment(n)) ok = false;
    if (ok) ts.forEachChild(n, visit);
  };
  visit(body);
  return ok;
}

function isAssignment(b: ts.BinaryExpression): boolean {
  return b.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && b.operatorToken.kind <= ts.SyntaxKind.LastAssignment;
}

function bindingName(d: ts.VariableDeclaration | ts.ParameterDeclaration | undefined): string | undefined {
  return d && ts.isIdentifier(d.name) ? d.name.text : undefined;
}

interface CatchHit {
  kind: "swallowed_error" | "swallowed_assertion";
  line: number;
  end_line: number;
  message: string;
  evidence: string;
}

function catchHits(sf: ts.SourceFile, file: string, added: Set<number>): CatchHit[] {
  const out: CatchHit[] = [];
  const inTest = isTestPath(file);
  const visit = (n: ts.Node) => {
    if (ts.isTryStatement(n) && n.catchClause) {
      const cc = n.catchClause;
      const line = startLine(sf, cc);
      if (added.has(line)) {
        const err = bindingName(cc.variableDeclaration);
        if (inTest && hasAssertion(n.tryBlock) && !hasAssertion(cc.block) && !hasThrow(cc.block)) {
          out.push({
            kind: "swallowed_assertion", line, end_line: endLine(sf, cc),
            message: "This catch swallows the assertion failures of its try block: the test can no longer fail.",
            evidence: snippet(sf, n),
          });
        } else if (swallows(cc.block, err, sf) && !returnsBoolean(cc.block)) {
          out.push({
            kind: "swallowed_error", line, end_line: endLine(sf, cc),
            message: `This catch discards the error${err ? ` (\`${err}\` is never used)` : ""} without rethrowing, handling or reporting it; callers see ${describeFallback(cc.block)} instead of the failure.`,
            evidence: snippet(sf, n),
          });
        }
      }
    }
    // promise.catch(() => fallback)
    if (ts.isCallExpression(n) && ts.isPropertyAccessExpression(n.expression) && n.expression.name.text === "catch" && n.arguments.length === 1) {
      const h = n.arguments[0]!;
      const line = startLine(sf, n.expression.name);
      if ((ts.isArrowFunction(h) || ts.isFunctionExpression(h)) && added.has(line)) {
        const err = bindingName(h.parameters[0]);
        const body = h.body;
        const swallowed = ts.isBlock(body) ? swallows(body, err, sf) : isConstantExpr(body) && !mentions(body, err);
        if (swallowed && !(inTest && hasAssertion(h))) {
          out.push({
            kind: "swallowed_error", line, end_line: endLine(sf, n),
            message: `\`.catch(${h.getText(sf).replace(/\s+/g, " ")})\` discards the rejection; callers get ${ts.isBlock(body) ? describeFallback(body) : `\`${body.getText(sf)}\``} instead of the failure.`,
            evidence: snippet(sf, n),
          });
        }
      }
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
  return out;
}

/** `catch { return false }`: the predicate idiom (isValidJSON, canParse), not a swallow. */
function returnsBoolean(block: ts.Node): boolean {
  let yes = false;
  const visit = (n: ts.Node) => {
    if (yes || (n !== block && ts.isFunctionLike(n))) return;
    if (ts.isReturnStatement(n) && n.expression &&
      (n.expression.kind === ts.SyntaxKind.FalseKeyword || n.expression.kind === ts.SyntaxKind.TrueKeyword)) yes = true;
    else ts.forEachChild(n, visit);
  };
  visit(block);
  return yes;
}

function hasThrow(n: ts.Node): boolean {
  let found = false;
  const visit = (c: ts.Node) => {
    if (found) return;
    if (ts.isThrowStatement(c)) found = true;
    else ts.forEachChild(c, visit);
  };
  visit(n);
  return found;
}

function mentions(n: ts.Node, name: string | undefined): boolean {
  if (!name) return false;
  let found = false;
  const visit = (c: ts.Node) => {
    if (found) return;
    if (ts.isIdentifier(c) && c.text === name) found = true;
    else ts.forEachChild(c, visit);
  };
  visit(n);
  return found;
}

function isConstantExpr(e: ts.Node): boolean {
  if (ts.isParenthesizedExpression(e)) return isConstantExpr(e.expression);
  switch (e.kind) {
    case ts.SyntaxKind.NullKeyword:
    case ts.SyntaxKind.TrueKeyword:
    case ts.SyntaxKind.FalseKeyword:
    case ts.SyntaxKind.NumericLiteral:
    case ts.SyntaxKind.StringLiteral:
    case ts.SyntaxKind.NoSubstitutionTemplateLiteral:
      return true;
  }
  if (ts.isIdentifier(e)) return e.text === "undefined";
  if (ts.isVoidExpression(e)) return true;
  if (ts.isArrayLiteralExpression(e)) return e.elements.every(isConstantExpr);
  if (ts.isObjectLiteralExpression(e)) return e.properties.every((p) => ts.isPropertyAssignment(p) && isConstantExpr(p.initializer));
  return false;
}

function describeFallback(block: ts.Node): string {
  let ret: string | undefined;
  const visit = (n: ts.Node) => {
    if (ret !== undefined) return;
    if (n !== block && ts.isFunctionLike(n)) return;
    if (ts.isReturnStatement(n)) ret = n.expression ? `\`${n.expression.getText()}\`` : "`undefined`";
    else ts.forEachChild(n, visit);
  };
  visit(block);
  return ret ?? "a silent success";
}

function snippet(sf: ts.SourceFile, n: ts.Node, maxLines = 12): string {
  const lines = n.getText(sf).split("\n");
  const head = lines.slice(0, maxLines).join("\n");
  return lines.length > maxLines ? head + "\n…" : head;
}

// ----------------------------------------------------- reinvented utilities

interface FnDecl {
  name: string;
  line: number;
  end_line: number;
  node: ts.SignatureDeclaration & { body?: ts.Node };
  exported: boolean;
}

function functionDecls(sf: ts.SourceFile): FnDecl[] {
  const out: FnDecl[] = [];
  const exportedNames = new Set<string>();
  for (const st of sf.statements) {
    if (ts.isExportDeclaration(st) && !st.moduleSpecifier && st.exportClause && ts.isNamedExports(st.exportClause)) {
      for (const el of st.exportClause.elements) exportedNames.add((el.propertyName ?? el.name).text);
    }
  }
  const isExported = (n: ts.Node, name: string) =>
    exportedNames.has(name) ||
    (ts.canHaveModifiers(n) && (ts.getModifiers(n) ?? []).some((m) => m.kind === ts.SyntaxKind.ExportKeyword));
  for (const st of sf.statements) {
    if (ts.isFunctionDeclaration(st) && st.body && st.name) {
      out.push({ name: st.name.text, line: startLine(sf, st), end_line: endLine(sf, st), node: st, exported: isExported(st, st.name.text) });
    } else if (ts.isVariableStatement(st)) {
      for (const d of st.declarationList.declarations) {
        const init = d.initializer;
        if (init && ts.isIdentifier(d.name) && (ts.isArrowFunction(init) || ts.isFunctionExpression(init))) {
          out.push({ name: d.name.text, line: startLine(sf, st), end_line: endLine(sf, st), node: init, exported: isExported(st, d.name.text) });
        }
      }
    }
  }
  return out;
}

const MIN_SHAPE_NODES = 20;

/**
 * Alpha-normalized structure of a function: node kinds plus literals and
 * non-local names, with parameters and locals renamed by first appearance.
 * Equal shapes compute the same thing modulo naming.
 */
export function functionShape(fn: ts.SignatureDeclaration & { body?: ts.Node }): { shape: string; size: number } {
  const locals = new Map<string, string>();
  const declare = (name: ts.BindingName) => {
    if (ts.isIdentifier(name)) {
      if (!locals.has(name.text)) locals.set(name.text, `$${locals.size}`);
    } else {
      for (const el of name.elements) if (!ts.isOmittedExpression(el)) declare(el.name);
    }
  };
  const collect = (n: ts.Node) => {
    if (ts.isParameter(n) || ts.isVariableDeclaration(n) || ts.isBindingElement(n)) declare(n.name);
    if ((ts.isFunctionDeclaration(n) || ts.isFunctionExpression(n)) && n.name && n !== fn) declare(n.name);
    ts.forEachChild(n, collect);
  };
  fn.parameters.forEach(collect);
  if (fn.body) collect(fn.body);

  const parts: string[] = [];
  let size = 0;
  const emit = (n: ts.Node) => {
    size++;
    if (ts.isIdentifier(n)) {
      const isProp = ts.isPropertyAccessExpression(n.parent) && n.parent.name === n;
      parts.push(!isProp && locals.has(n.text) ? locals.get(n.text)! : n.text);
      return;
    }
    if (ts.isTypeNode(n)) return; // types don't change behavior
    if (ts.isLiteralExpression(n)) {
      parts.push(`${n.kind}:${n.text}`);
      return;
    }
    if (n.kind >= ts.SyntaxKind.FirstToken && n.kind <= ts.SyntaxKind.LastToken) {
      parts.push(String(n.kind));
      return;
    }
    parts.push(`(${n.kind}`);
    ts.forEachChild(n, emit);
    parts.push(")");
  };
  fn.parameters.forEach((p) => emit(p.name));
  if (fn.body) emit(fn.body);
  return { shape: parts.join(" "), size };
}

const SKIP_DIRS = new Set(["node_modules", "dist", "build", "coverage", "out", "lib-cov", "vendor"]);

function walkSources(root: string, limit: number, skip: Set<string>): string[] {
  const out: string[] = [];
  const walk = (dir: string, rel: string) => {
    if (out.length >= limit) return;
    let entries: fs.Dirent[];
    try {
      entries = fs.readdirSync(dir, { withFileTypes: true });
    } catch {
      return;
    }
    entries.sort((a, b) => a.name.localeCompare(b.name));
    for (const e of entries) {
      if (out.length >= limit) return;
      if (e.name.startsWith(".")) continue;
      const r = rel ? `${rel}/${e.name}` : e.name;
      if (e.isDirectory()) {
        if (!SKIP_DIRS.has(e.name)) walk(path.join(dir, e.name), r);
      } else if (e.isFile() && TS_EXT.test(e.name) && !e.name.endsWith(".d.ts") && !isTestPath(r) && !skip.has(r)) {
        out.push(r);
      }
    }
  };
  walk(root, "");
  return out;
}

interface IndexedFn {
  file: string;
  name: string;
  line: number;
}

function buildShapeIndex(root: string, files: string[]): Map<string, IndexedFn> {
  const index = new Map<string, IndexedFn>();
  for (const rel of files) {
    let text: string;
    try {
      const abs = path.join(root, rel);
      if (fs.statSync(abs).size > 512 * 1024) continue;
      text = fs.readFileSync(abs, "utf8");
    } catch {
      continue;
    }
    for (const d of functionDecls(parse(rel, text))) {
      if (!d.exported) continue;
      const { shape, size } = functionShape(d.node);
      if (size >= MIN_SHAPE_NODES && !index.has(shape)) index.set(shape, { file: rel, name: d.name, line: d.line });
    }
  }
  return index;
}

function importPath(from: string, to: string): string {
  let rel = path.posix.relative(path.posix.dirname(from), to).replace(TS_EXT, ".js");
  if (!rel.startsWith(".")) rel = `./${rel}`;
  return rel;
}

// ------------------------------------------------------------ unknown APIs

const UNKNOWN_API_CODES = new Set([2353, 2561, 2339, 2551, 2305, 2724, 2694]);
const SUPPRESSION = /\/\/\s*@ts-(ignore|expect-error)\b.*$/;

interface Changed {
  rel: string;
  abs: string;
  added: Set<number>;
  text: string;
}

function inNodeModules(f: string): boolean {
  return f.split(/[\\/]/).includes("node_modules");
}

function packageOf(f: string): string {
  const parts = f.split(/[\\/]/);
  const i = parts.lastIndexOf("node_modules");
  if (i < 0) return "";
  const name = parts[i + 1] ?? "";
  return name.startsWith("@") ? `${name}/${parts[i + 2] ?? ""}` : name;
}

function libraryDecl(t: ts.Type | undefined): ts.Declaration | undefined {
  if (!t) return undefined;
  const syms = [t.aliasSymbol, t.getSymbol()];
  if (t.isUnionOrIntersection()) for (const s of t.types) syms.push(s.aliasSymbol, s.getSymbol());
  for (const s of syms) {
    for (const d of s?.getDeclarations() ?? []) {
      const f = d.getSourceFile();
      if (f.isDeclarationFile && inNodeModules(f.fileName)) return d;
    }
  }
  return undefined;
}

function nodeAt(sf: ts.SourceFile, pos: number): ts.Node | undefined {
  let found: ts.Node | undefined;
  const visit = (n: ts.Node) => {
    if (pos >= n.getStart(sf) && pos < n.getEnd()) {
      found = n;
      ts.forEachChild(n, visit);
    }
  };
  visit(sf);
  return found;
}

function calleeLabel(n: ts.Node, sf: ts.SourceFile): string | undefined {
  for (let p: ts.Node | undefined = n.parent; p; p = p.parent) {
    if ((ts.isCallExpression(p) || ts.isNewExpression(p)) && p.expression) {
      return (ts.isNewExpression(p) ? "new " : "") + p.expression.getText(sf).replace(/\s+/g, "");
    }
    if (ts.isStatement(p)) return undefined;
  }
  return undefined;
}

function loadProgram(root: string, changed: Changed[]): ts.Program {
  const configPath = path.join(root, "tsconfig.json");
  let options: ts.CompilerOptions = {
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.NodeNext,
    moduleResolution: ts.ModuleResolutionKind.NodeNext,
    strict: true,
    skipLibCheck: true,
    noEmit: true,
  };
  let rootNames = changed.map((c) => c.abs);
  if (fs.existsSync(configPath)) {
    const parsed = ts.getParsedCommandLineOfConfigFile(configPath, { noEmit: true, incremental: false, composite: false }, {
      ...ts.sys,
      onUnRecoverableConfigFileDiagnostic: () => {},
    });
    if (parsed) {
      options = parsed.options;
      delete options.tsBuildInfoFile;
      rootNames = [...new Set([...parsed.fileNames, ...rootNames])];
    }
  }
  // Serve changed files with suppressions on added lines blanked out, so an
  // invented option hidden behind @ts-ignore is still seen.
  const overrides = new Map(changed.map((c) => [path.resolve(c.abs), c.text]));
  const host = cachingHost(options, true);
  const readFile = host.readFile.bind(host);
  host.readFile = (f) => overrides.get(path.resolve(f)) ?? readFile(f);
  const getSourceFile = host.getSourceFile.bind(host);
  host.getSourceFile = (f, lang, onError, create) => {
    const o = overrides.get(path.resolve(f));
    return o !== undefined ? ts.createSourceFile(f, o, lang, true) : getSourceFile(f, lang, onError, create);
  };
  return ts.createProgram({ rootNames, options, host });
}

function unknownApis(root: string, changed: Changed[], suppressed: Map<string, Set<number>>): SlopSignal[] {
  const targets = changed.filter((c) => !isTestPath(c.rel));
  if (targets.length === 0) return [];
  const program = loadProgram(root, targets);
  const checker = program.getTypeChecker();
  const out: SlopSignal[] = [];
  const seen = new Set<string>();
  for (const c of targets) {
    const sf = program.getSourceFile(c.abs);
    if (!sf) continue;
    for (const d of program.getSemanticDiagnostics(sf)) {
      if (!UNKNOWN_API_CODES.has(d.code) || d.start === undefined) continue;
      const line = lineOf(sf, d.start);
      if (!c.added.has(line)) continue;
      const node = nodeAt(sf, d.start);
      if (!node) continue;
      const msg = ts.flattenDiagnosticMessageText(d.messageText, "\n");
      let decl: ts.Declaration | undefined;
      let what = "";
      if (d.code === 2353 || d.code === 2561) {
        const obj = node.parent && node.parent.parent;
        if (obj && ts.isObjectLiteralExpression(obj)) {
          decl = libraryDecl(checker.getContextualType(obj));
          const callee = calleeLabel(obj, sf);
          what = `\`${node.getText(sf)}\` is not an option ${callee ? `of \`${callee}\`` : "of this object type"}`;
        }
      } else if (d.code === 2339 || d.code === 2551) {
        const pa = node.parent;
        if (pa && ts.isPropertyAccessExpression(pa) && pa.name === node) {
          const t = checker.getTypeAtLocation(pa.expression);
          decl = libraryDecl(t);
          if (!decl) {
            const sym = checker.getSymbolAtLocation(pa.expression);
            const target = sym && sym.flags & ts.SymbolFlags.Alias ? checker.getAliasedSymbol(sym) : sym;
            decl = target?.getDeclarations()?.find((x) => x.getSourceFile().isDeclarationFile && inNodeModules(x.getSourceFile().fileName));
          }
          what = `\`${pa.expression.getText(sf)}.${node.getText(sf)}\` does not exist`;
        }
      } else {
        // 2305 / 2724 / 2694: missing export of a module or namespace.
        let imp: ts.Node | undefined = node;
        while (imp && !ts.isImportDeclaration(imp)) imp = imp.parent;
        if (imp && ts.isImportDeclaration(imp) && ts.isStringLiteral(imp.moduleSpecifier) && !imp.moduleSpecifier.text.startsWith(".")) {
          const mod = checker.getSymbolAtLocation(imp.moduleSpecifier);
          decl = mod?.getDeclarations()?.find((x) => inNodeModules(x.getSourceFile().fileName));
          what = `\`${node.getText(sf)}\` is not exported by \`${imp.moduleSpecifier.text}\``;
        }
      }
      if (!decl || !what) continue;
      const declFile = decl.getSourceFile();
      const declRel = path.relative(root, declFile.fileName).split(path.sep).join("/");
      const declLine = lineOf(declFile, decl.getStart(declFile));
      const key = `${c.rel}:${line}:${node.getText(sf)}`;
      if (seen.has(key)) continue;
      seen.add(key);
      const pkg = packageOf(declFile.fileName);
      const hidden = suppressed.get(c.rel)?.has(line - 1) || suppressed.get(c.rel)?.has(line);
      const sig: SlopSignal = {
        kind: "unknown_api", file: c.rel, line, end_line: line, symbol: node.getText(sf),
        message: `${what} according to the installed type declarations of \`${pkg}\`${hidden ? " (the error is hidden by a `@ts-ignore`/`@ts-expect-error` this change added)" : ""}.`,
        evidence: `TS${d.code}: ${msg}\ndeclared in ${declRel}:${declLine}`,
        related: { file: declRel, line: declLine },
      };
      const mean = /Did you mean (?:to write )?'([^']+)'\?/.exec(msg);
      const src = c.text.split("\n")[line - 1];
      if (mean && src !== undefined) {
        const col = sf.getLineAndCharacterOfPosition(node.getStart(sf)).character;
        const name = node.getText(sf);
        if (src.slice(col, col + name.length) === name) {
          sig.fix = { start_line: line, end_line: line, replacement: src.slice(0, col) + mean[1] + src.slice(col + name.length) };
        }
      }
      out.push(sig);
    }
  }
  return out;
}

// ------------------------------------------------------------------ main

export function slopScan(params: SlopParams): SlopResult {
  const root = params.repo_root;
  if (!root || !path.isAbsolute(root)) throw new Error("slop_scan: absolute repo_root is required");
  const signals: SlopSignal[] = [];
  const changed: Changed[] = [];
  const suppressed = new Map<string, Set<number>>();

  for (const f of params.files ?? []) {
    if (!TS_EXT.test(f.path) || f.path.endsWith(".d.ts")) continue;
    let text: string;
    const abs = resolveInRepo(root, f.path);
    try {
      text = fs.readFileSync(abs, "utf8");
    } catch {
      continue;
    }
    const added = new Set(f.changed_lines ?? []);
    if (added.size === 0) continue;
    const sf = parse(f.path, text);
    const base = f.base_src !== undefined ? parse(f.path, f.base_src) : undefined;

    if (isTestPath(f.path)) {
      // Disabled tests.
      const before = new Map<string, number>();
      for (const m of base ? skipMarkers(base, f.base_src!) : []) before.set(m.key, (before.get(m.key) ?? 0) + 1);
      for (const m of skipMarkers(sf, text)) {
        const left = before.get(m.key) ?? 0;
        if (left > 0) {
          before.set(m.key, left - 1);
          continue;
        }
        if (!added.has(m.line)) continue;
        const what = m.marker.endsWith(".only") || m.marker === "fit" || m.marker === "fdescribe" || m.marker === "{ only }"
          ? "focuses the suite on this test: every other test in the file stops running"
          : "disables this test";
        signals.push({
          kind: "skip_added", file: f.path, line: m.line, end_line: m.end_line, symbol: m.title,
          message: `\`${m.marker}\` ${what}${m.title ? ` ("${m.title}")` : ""}.`,
          evidence: `${m.marker} at ${f.path}:${m.line}; not present on the base side`,
          fix: m.fix,
        });
      }
      // Weakened assertions in tests present on both sides.
      if (base) {
        const baseTests = new Map(collectTests(base).map((t) => [t.key, t]));
        for (const t of collectTests(sf)) {
          const b = baseTests.get(t.key);
          if (!b || !t.body) continue;
          const tl = startLine(sf, t.body), te = endLine(sf, t.body);
          let touched = false;
          for (let l = tl; l <= te && !touched; l++) touched = added.has(l);
          if (!touched) continue;
          const before = tallyAssertions(b.body), after = tallyAssertions(t.body);
          if (after.strong < before.strong && after.strong + after.weak <= before.strong + before.weak) {
            const lost = diffKinds(before.strongKinds, after.strongKinds);
            const gained = diffKinds(after.weakKinds, before.weakKinds);
            signals.push({
              kind: "assertion_weakened", file: f.path, line: startLine(sf, t.call), end_line: endLine(sf, t.call), symbol: t.title,
              message: `Test "${t.title}" now checks less than before: ${before.strong} → ${after.strong} exact assertion(s)` +
                (lost.length ? `; removed ${lost.map((k) => `\`${k}\``).join(", ")}` : "") +
                (gained.length ? `; added only ${gained.map((k) => `\`${k}\``).join(", ")}` : "") + ".",
              evidence: `base: ${fmtTally(before)}\nhead: ${fmtTally(after)}`,
            });
          }
        }
      }
    }

    for (const h of catchHits(sf, f.path, added)) signals.push({ ...h, file: f.path });

    // Suppressions this change added, blanked for the type check below.
    const lines = text.split("\n");
    const hidden = new Set<number>();
    for (const l of added) {
      const src = lines[l - 1];
      if (src !== undefined && SUPPRESSION.test(src)) {
        lines[l - 1] = src.replace(SUPPRESSION, (m) => " ".repeat(m.length));
        hidden.add(l);
      }
    }
    if (hidden.size) suppressed.set(f.path, hidden);
    changed.push({ rel: f.path, abs, added, text: lines.join("\n") });
  }

  // Reinvented utilities: new functions identical in structure to existing exported ones.
  let indexed = 0;
  const candidates: { c: Changed; d: FnDecl; shape: string }[] = [];
  for (const c of changed) {
    if (isTestPath(c.rel)) continue;
    for (const d of functionDecls(parse(c.rel, c.text))) {
      let whollyAdded = true;
      for (let l = d.line; l <= d.end_line && whollyAdded; l++) whollyAdded = c.added.has(l);
      if (!whollyAdded) continue;
      const { shape, size } = functionShape(d.node);
      if (size >= MIN_SHAPE_NODES) candidates.push({ c, d, shape });
    }
  }
  if (candidates.length > 0) {
    const files = walkSources(root, params.max_index_files ?? 3000, new Set(changed.map((c) => c.rel)));
    indexed = files.length;
    const index = buildShapeIndex(root, files);
    for (const { c, d, shape } of candidates) {
      const hit = index.get(shape);
      if (!hit) continue;
      signals.push({
        kind: "reinvented_utility", file: c.rel, line: d.line, end_line: d.end_line, symbol: d.name,
        message: `\`${d.name}\` re-implements the existing exported \`${hit.name}\` (${hit.file}:${hit.line}): the two are structurally identical up to naming. Reuse it instead of adding a copy that can drift.`,
        evidence: `normalized AST of ${c.rel}:${d.line} \`${d.name}\` == ${hit.file}:${hit.line} \`${hit.name}\`\n` +
          `import { ${hit.name} } from "${importPath(c.rel, hit.file)}";`,
        related: { file: hit.file, line: hit.line },
      });
    }
  }

  signals.push(...unknownApis(root, changed, suppressed));
  signals.sort((a, b) => (a.file === b.file ? a.line - b.line || a.kind.localeCompare(b.kind) : a.file.localeCompare(b.file)));
  return { signals, stats: { files: changed.length, indexed_files: indexed } };
}

function diffKinds(a: string[], b: string[]): string[] {
  const left = [...b];
  const out: string[] = [];
  for (const k of a) {
    const i = left.indexOf(k);
    if (i >= 0) left.splice(i, 1);
    else if (!out.includes(k)) out.push(k);
  }
  return out;
}

function fmtTally(t: AssertionTally): string {
  return `${t.strong} exact (${t.strongKinds.join(", ") || "none"}), ${t.weak} weak (${t.weakKinds.join(", ") || "none"})`;
}
