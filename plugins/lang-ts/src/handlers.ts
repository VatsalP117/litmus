/**
 * Method handlers for the Litmus TypeScript LanguageAdapter.
 * Pure functions over the filesystem: no stdout writes here (stdout is the protocol channel).
 */
import * as fs from "node:fs";
import * as path from "node:path";
import ts = require("typescript"); // require(): see compile-cache.ts

export const CAPABILITIES = ["detect", "symbols", "typecheck", "test", "mutate", "exec_snippet", "fuzz", "slop"] as const;

export interface ProjectInfo {
  language: string;
  package_manager?: string;
  test_runner?: string;
  has_typecheck: boolean;
}

export interface SymbolsParams {
  repo_root: string;
  changed_files: string[];
  sibling_files?: string[];
}

export interface SymbolInfo {
  file: string;
  name: string;
  kind: "function" | "method";
  start_line: number;
  end_line: number;
  signature?: string;
  calls?: string[];
  guards?: string[];
  exported: boolean;
  pure_hint: boolean;
}

export interface SymbolsResult {
  symbols: SymbolInfo[];
  skipped?: string[];
}

const TS_EXT = /\.(ts|tsx|mts|cts)$/;
const IO_MODULES =
  /^(node:)?(fs|fs\/promises|http|https|http2|net|tls|dgram|child_process|worker_threads|cluster)(\/|$)|^(axios|node-fetch|undici|pg|mysql2?|mongodb|mongoose|redis|ioredis|@prisma\/client|knex|typeorm|sequelize)(\/|$)/;

/** Resolves a repo-relative path, refusing anything that escapes the repo root. */
export function resolveInRepo(repoRoot: string, rel: string): string {
  if (path.isAbsolute(rel)) throw new Error(`path ${rel} must be relative to repo_root`);
  const root = path.resolve(repoRoot);
  const abs = path.resolve(root, rel);
  if (abs !== root && !abs.startsWith(root + path.sep)) {
    throw new Error(`path ${rel} escapes repo_root`);
  }
  return abs;
}

export function detect(params: { repo_root?: string }): ProjectInfo {
  const root = params.repo_root;
  if (!root) throw new Error("detect: repo_root is required");
  const exists = (f: string) => fs.existsSync(path.join(root, f));

  let pkg: { dependencies?: Record<string, string>; devDependencies?: Record<string, string> } = {};
  if (exists("package.json")) {
    try {
      pkg = JSON.parse(fs.readFileSync(path.join(root, "package.json"), "utf8"));
    } catch (err) {
      process.stderr.write(`[lang-ts] detect: unreadable package.json: ${String(err)}\n`);
    }
  }
  const deps = { ...(pkg.dependencies ?? {}), ...(pkg.devDependencies ?? {}) };

  let packageManager: string | undefined;
  if (exists("pnpm-lock.yaml")) packageManager = "pnpm";
  else if (exists("yarn.lock")) packageManager = "yarn";
  else if (exists("bun.lockb") || exists("bun.lock")) packageManager = "bun";
  else if (exists("package-lock.json") || exists("package.json")) packageManager = "npm";

  let testRunner: string | undefined;
  if ("vitest" in deps) testRunner = "vitest";
  else if ("jest" in deps) testRunner = "jest";

  const hasTsconfig = exists("tsconfig.json");
  const isTs = hasTsconfig || "typescript" in deps || hasTsFile(root, 3);
  return {
    language: isTs ? "typescript" : "unknown",
    package_manager: packageManager,
    test_runner: testRunner,
    has_typecheck: hasTsconfig,
  };
}

function hasTsFile(dir: string, depth: number): boolean {
  if (depth < 0) return false;
  let entries: fs.Dirent[];
  try {
    entries = fs.readdirSync(dir, { withFileTypes: true });
  } catch {
    return false;
  }
  for (const e of entries) {
    if (e.name === "node_modules" || e.name.startsWith(".")) continue;
    if (e.isFile() && TS_EXT.test(e.name) && !e.name.endsWith(".d.ts")) return true;
    if (e.isDirectory() && hasTsFile(path.join(dir, e.name), depth - 1)) return true;
  }
  return false;
}

export function symbols(params: SymbolsParams): SymbolsResult {
  if (!params.repo_root) throw new Error("symbols: repo_root is required");
  const files = [...new Set([...(params.changed_files ?? []), ...(params.sibling_files ?? [])])];
  const out: SymbolInfo[] = [];
  const skipped: string[] = [];
  for (const rel of files) {
    if (!TS_EXT.test(rel)) {
      skipped.push(rel);
      continue;
    }
    let text: string;
    try {
      text = fs.readFileSync(resolveInRepo(params.repo_root, rel), "utf8");
    } catch (err) {
      process.stderr.write(`[lang-ts] symbols: skip ${rel}: ${String(err)}\n`);
      skipped.push(rel);
      continue;
    }
    out.push(...extractSymbols(rel, text));
  }
  return skipped.length > 0 ? { symbols: out, skipped } : { symbols: out };
}

/** Extracts function-like symbols with their normalized calls and leading guards. */
export function extractSymbols(file: string, text: string): SymbolInfo[] {
  const kind = file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, kind);
  const pure = isPureFile(sf);
  const out: SymbolInfo[] = [];

  const add = (name: string, k: SymbolInfo["kind"], node: ts.Node, fn: ts.SignatureDeclaration, exported: boolean) => {
    const body = (fn as ts.FunctionLikeDeclarationBase).body;
    const start = sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;
    const end = sf.getLineAndCharacterOfPosition(node.getEnd()).line + 1;
    const sigEnd = body ? body.getStart(sf) : fn.getEnd();
    const signature = text.slice(fn.getStart(sf), sigEnd).replace(/\s+/g, " ").replace(/\s*=>\s*$/, "").trim();
    const info: SymbolInfo = { file, name, kind: k, start_line: start, end_line: end, signature, exported, pure_hint: pure };
    if (body) {
      const calls = collectCalls(body, sf);
      const guards = ts.isBlock(body) ? collectGuards(body, sf) : [];
      if (calls.length) info.calls = calls;
      if (guards.length) info.guards = guards;
    }
    out.push(info);
  };

  for (const stmt of sf.statements) {
    const exported = hasExportModifier(stmt);
    if (ts.isFunctionDeclaration(stmt) && stmt.body) {
      add(stmt.name?.text ?? "default", "function", stmt, stmt, exported);
    } else if (ts.isVariableStatement(stmt)) {
      for (const decl of stmt.declarationList.declarations) {
        const init = decl.initializer && unwrap(decl.initializer);
        if (init && (ts.isArrowFunction(init) || ts.isFunctionExpression(init)) && ts.isIdentifier(decl.name)) {
          add(decl.name.text, "function", stmt, init, exported);
        }
      }
    } else if (ts.isClassDeclaration(stmt)) {
      const className = stmt.name?.text ?? "default";
      for (const member of stmt.members) {
        if (!ts.isMethodDeclaration(member) || !member.body) continue;
        const isPrivate =
          ts.getCombinedModifierFlags(member) & (ts.ModifierFlags.Private | ts.ModifierFlags.Protected) ||
          (member.name && ts.isPrivateIdentifier(member.name));
        add(`${className}.${member.name.getText(sf)}`, "method", member, member, exported && !isPrivate);
      }
    } else if (ts.isExportAssignment(stmt)) {
      const init = unwrap(stmt.expression);
      if (ts.isArrowFunction(init) || ts.isFunctionExpression(init)) add("default", "function", stmt, init, true);
    }
  }
  return out;
}

function hasExportModifier(node: ts.Node): boolean {
  return ts.canHaveModifiers(node) && (ts.getModifiers(node) ?? []).some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
}

/** Strips await, parentheses, `as`, satisfies, and non-null assertions. */
function unwrap(e: ts.Expression): ts.Expression {
  for (;;) {
    if (ts.isAwaitExpression(e) || ts.isParenthesizedExpression(e) || ts.isNonNullExpression(e)) e = e.expression;
    else if (ts.isAsExpression(e) || ts.isSatisfiesExpression(e) || ts.isTypeAssertionExpression(e)) e = e.expression;
    else return e;
  }
}

/** Normalizes a callee to a dotted name ("requireAuth", "billingService.refund"); undefined if dynamic. */
export function calleeName(expr: ts.Expression, sf: ts.SourceFile): string | undefined {
  const e = unwrap(expr);
  if (ts.isIdentifier(e)) return e.text;
  if (e.kind === ts.SyntaxKind.ThisKeyword) return "this";
  if (e.kind === ts.SyntaxKind.SuperKeyword) return "super";
  if (ts.isPropertyAccessExpression(e)) {
    const left = calleeName(e.expression, sf);
    return left ? `${left}.${e.name.getText(sf)}` : undefined;
  }
  if (ts.isCallExpression(e)) {
    // Chained call: foo().bar() -> "foo().bar"
    const inner = calleeName(e.expression, sf);
    return inner ? `${inner}()` : undefined;
  }
  return undefined;
}

function collectCalls(body: ts.Node, sf: ts.SourceFile): string[] {
  const seen = new Set<string>();
  const visit = (n: ts.Node) => {
    // Nested functions are separate units of behavior; don't attribute their calls.
    if (n !== body && ts.isFunctionLike(n)) return;
    if (ts.isCallExpression(n)) {
      const name = calleeName(n.expression, sf);
      if (name) seen.add(name);
    }
    ts.forEachChild(n, visit);
  };
  visit(body);
  return [...seen];
}

/**
 * Guards are calls made by top-level statements that run before the function's
 * first return/throw: `requireAuth(req)`, `const user = await requireAuth(req)`,
 * `if (!canRefund(user)) throw ...`. Purely structural; no name heuristics.
 */
function collectGuards(body: ts.Block, sf: ts.SourceFile): string[] {
  const guards = new Set<string>();
  const addCallsIn = (e: ts.Expression | undefined) => {
    if (!e) return;
    const u = unwrap(e);
    if (ts.isCallExpression(u)) {
      const name = calleeName(u.expression, sf);
      if (name) guards.add(name);
    } else if (ts.isPrefixUnaryExpression(u) || ts.isBinaryExpression(u)) {
      ts.forEachChild(u, (c) => {
        if (ts.isExpression(c)) addCallsIn(c);
      });
    }
  };
  for (const stmt of body.statements) {
    if (ts.isReturnStatement(stmt) || ts.isThrowStatement(stmt)) break;
    if (ts.isExpressionStatement(stmt)) addCallsIn(stmt.expression);
    else if (ts.isVariableStatement(stmt)) {
      for (const d of stmt.declarationList.declarations) addCallsIn(d.initializer);
    } else if (ts.isIfStatement(stmt)) addCallsIn(stmt.expression);
  }
  return [...guards];
}

function isPureFile(sf: ts.SourceFile): boolean {
  for (const stmt of sf.statements) {
    if ((ts.isImportDeclaration(stmt) || ts.isExportDeclaration(stmt)) && stmt.moduleSpecifier) {
      if (ts.isStringLiteral(stmt.moduleSpecifier) && IO_MODULES.test(stmt.moduleSpecifier.text)) return false;
    }
  }
  let usesFetch = false;
  const visit = (n: ts.Node) => {
    if (usesFetch) return;
    if (ts.isCallExpression(n) && ts.isIdentifier(n.expression) && (n.expression.text === "fetch" || n.expression.text === "require")) {
      usesFetch = true;
      return;
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
  return !usesFetch;
}

export interface Location {
  file: string;
  line: number;
  column: number;
  message?: string;
}

export interface Diagnostic {
  file?: string;
  line?: number;
  column?: number;
  code: number;
  message: string;
  related?: Location[];
}

export interface CheckResult {
  passed: boolean;
  output: string;
  diagnostics: Diagnostic[];
}

/**
 * Type-checks the project rooted at `worktree` (which must hold tsconfig.json)
 * with the TypeScript Compiler API: equivalent to `tsc --noEmit -p <worktree>`,
 * but in-process, so no target-repo code or scripts are executed.
 * Only errors are reported. Paths are relative to `worktree`, "/"-separated.
 */
export function typecheck(params: { worktree?: string }): CheckResult {
  const dir = params.worktree;
  if (!dir || !path.isAbsolute(dir)) throw new Error("typecheck: absolute worktree path is required");
  const root = path.resolve(dir);
  // Only the worktree's own tsconfig: never walk up out of the sandbox.
  const configPath = path.join(root, "tsconfig.json");
  if (!fs.existsSync(configPath)) throw new Error(`typecheck: no tsconfig.json in ${root}`);

  const configErrors: ts.Diagnostic[] = [];
  const host: ts.ParseConfigFileHost = {
    ...ts.sys,
    onUnRecoverableConfigFileDiagnostic: (d) => configErrors.push(d),
  };
  const overrides: ts.CompilerOptions = { noEmit: true, incremental: false, composite: false };
  const parsed = ts.getParsedCommandLineOfConfigFile(configPath, overrides, host);
  let diags: readonly ts.Diagnostic[] = configErrors;
  if (parsed) {
    // tsBuildInfoFile would conflict with incremental=false.
    delete parsed.options.tsBuildInfoFile;
    const program = ts.createProgram({ rootNames: parsed.fileNames, options: parsed.options, host: cachingHost(parsed.options) });
    diags = [...configErrors, ...parsed.errors, ...ts.getPreEmitDiagnostics(program)];
  }
  const errors = ts
    .sortAndDeduplicateDiagnostics(diags.filter((d) => d.category === ts.DiagnosticCategory.Error))
    .slice();

  const rel = (f: string) => path.relative(root, f).split(path.sep).join("/");
  const loc = (file: ts.SourceFile, start: number) => {
    const lc = file.getLineAndCharacterOfPosition(start);
    return { file: rel(file.fileName), line: lc.line + 1, column: lc.character + 1 };
  };
  const out: Diagnostic[] = errors.map((d) => {
    const diag: Diagnostic = { code: d.code, message: ts.flattenDiagnosticMessageText(d.messageText, "\n") };
    if (d.file && d.start !== undefined) Object.assign(diag, loc(d.file, d.start));
    const related = (d.relatedInformation ?? [])
      .filter((r) => r.file && r.start !== undefined)
      .map((r) => ({ ...loc(r.file!, r.start!), message: ts.flattenDiagnosticMessageText(r.messageText, "\n") }));
    if (related.length) diag.related = related;
    return diag;
  });
  const output = out
    .map((d) => `${d.file ? `${d.file}(${d.line},${d.column}): ` : ""}error TS${d.code}: ${d.message}`)
    .join("\n");
  return { passed: out.length === 0, output, diagnostics: out };
}

const LIB_DIR = path.dirname(ts.getDefaultLibFilePath({}));
const libSourceFiles = new Map<string, ts.SourceFile>();

/**
 * A compiler host that reuses parsed SourceFiles of TypeScript's own bundled
 * lib.*.d.ts files across programs in this process (typecheck runs once per
 * open PR, and slop_scan once per review): parsing them dominates a small
 * program. Only files under the compiler's lib directory are shared: they are
 * immutable, and a SourceFile's parse depends only on its text and the parse
 * settings in the key, as with the language service's DocumentRegistry.
 */
export function cachingHost(options: ts.CompilerOptions, setParentNodes?: boolean): ts.CompilerHost {
  const host = ts.createCompilerHost(options, setParentNodes);
  const getSourceFile = host.getSourceFile.bind(host);
  host.getSourceFile = (fileName, langOrOptions, onError, shouldCreate) => {
    if (shouldCreate || path.dirname(path.resolve(fileName)) !== LIB_DIR) {
      return getSourceFile(fileName, langOrOptions, onError, shouldCreate);
    }
    const o = typeof langOrOptions === "object" ? langOrOptions : { languageVersion: langOrOptions };
    const key = [
      path.resolve(fileName), o.languageVersion, o.impliedNodeFormat, o.jsDocParsingMode,
      options.moduleDetection, options.jsx, !!setParentNodes,
    ].join("|");
    let sf = libSourceFiles.get(key);
    if (!sf) {
      sf = getSourceFile(fileName, langOrOptions, onError, shouldCreate);
      if (sf) libSourceFiles.set(key, sf);
    }
    return sf;
  };
  return host;
}
