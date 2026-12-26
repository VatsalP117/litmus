/**
 * Execution *plans* for target-repo code. The plugin never spawns target
 * processes itself: it returns argv, and the Go core runs it inside its
 * env-scrubbed, process-group-isolated sandbox runner (SPEC 5).
 */
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts = require("typescript"); // require(): see compile-cache.ts
import { resolveInRepo } from "./handlers.js";

/** dist/register.js, loaded into target processes with `node --import`. */
export const REGISTER_URL = pathToFileURL(path.join(path.dirname(fileURLToPath(import.meta.url)), "register.js")).href;

const NODE_FLAGS = ["--import", REGISTER_URL, "--disable-warning=ExperimentalWarning"];

const TEST_FILE = /\.(test|spec)\.(ts|tsx|mts|cts|js|mjs|cjs)$/;
const SOURCE_EXT = /\.(ts|tsx|mts|cts|js|mjs|cjs|jsx)$/;
const SKIP_DIRS = new Set(["node_modules", "dist", "build", "coverage", "out"]);

export interface TestPlan {
  /** argv to run; empty when there are no tests to run. */
  command: string[];
  /** Test files the plan covers (relative to the worktree). */
  test_files: string[];
  /** "tap" when the output is TAP (node:test). */
  format?: string;
  runner: string;
}

export interface TestPlanParams {
  worktree?: string;
  related_files?: string[];
}

export function isTestFile(rel: string): boolean {
  return TEST_FILE.test(rel) || rel.split("/").includes("__tests__");
}

/** Lists test files under root (skipping dependencies, build output and dot dirs). */
export function findTestFiles(root: string, max = 2000): string[] {
  const out: string[] = [];
  const walk = (dir: string, depth: number) => {
    if (depth > 12 || out.length >= max) return;
    let entries: fs.Dirent[];
    try {
      entries = fs.readdirSync(dir, { withFileTypes: true });
    } catch {
      return;
    }
    entries.sort((a, b) => a.name.localeCompare(b.name));
    for (const e of entries) {
      if (e.name.startsWith(".") || SKIP_DIRS.has(e.name)) continue;
      const abs = path.join(dir, e.name);
      if (e.isDirectory()) walk(abs, depth + 1);
      else if (e.isFile() && SOURCE_EXT.test(e.name)) {
        const rel = path.relative(root, abs).split(path.sep).join("/");
        if (isTestFile(rel) && !rel.endsWith(".d.ts")) out.push(rel);
      }
    }
  };
  walk(root, 0);
  return out;
}

/** Relative module specifiers imported by a file (static, dynamic, require). */
export function importSpecifiers(text: string, fileName: string): string[] {
  const sf = ts.createSourceFile(fileName, text, ts.ScriptTarget.Latest, false);
  const out: string[] = [];
  const visit = (n: ts.Node) => {
    if ((ts.isImportDeclaration(n) || ts.isExportDeclaration(n)) && n.moduleSpecifier && ts.isStringLiteral(n.moduleSpecifier)) {
      out.push(n.moduleSpecifier.text);
    } else if (
      ts.isCallExpression(n) &&
      n.arguments.length > 0 &&
      ts.isStringLiteral(n.arguments[0]!) &&
      (n.expression.kind === ts.SyntaxKind.ImportKeyword || (ts.isIdentifier(n.expression) && n.expression.text === "require"))
    ) {
      out.push((n.arguments[0] as ts.StringLiteral).text);
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);
  return out.filter((s) => s.startsWith("./") || s.startsWith("../"));
}

function resolveImport(root: string, fromRel: string, spec: string): string | undefined {
  const base = path.resolve(root, path.dirname(fromRel), spec);
  const cands = [base];
  if (/\.(m|c)?jsx?$/.test(base)) cands.push(base.replace(/\.(m|c)?jsx?$/, (m) => m.replace("js", "ts")));
  for (const ext of [".ts", ".tsx", ".mts", ".cts", ".js", ".mjs"]) cands.push(base + ext);
  for (const ext of [".ts", ".tsx", ".js"]) cands.push(path.join(base, "index" + ext));
  for (const c of cands) {
    if (SOURCE_EXT.test(c) && fs.existsSync(c) && fs.statSync(c).isFile()) {
      const rel = path.relative(root, c).split(path.sep).join("/");
      if (!rel.startsWith("..")) return rel;
    }
  }
  return undefined;
}

/**
 * Test files related to `targets`: test files listed in targets themselves,
 * plus every test file whose transitive relative imports reach a target.
 */
export function relatedTests(root: string, tests: string[], targets: string[]): string[] {
  const want = new Set(targets);
  const memo = new Map<string, boolean>();
  const reaches = (file: string, stack: Set<string>): boolean => {
    if (want.has(file)) return true;
    const cached = memo.get(file);
    if (cached !== undefined) return cached;
    if (stack.has(file) || stack.size > 64) return false;
    stack.add(file);
    let text = "";
    try {
      text = fs.readFileSync(path.join(root, file), "utf8");
    } catch {
      /* unreadable: no edges */
    }
    let hit = false;
    for (const spec of importSpecifiers(text, file)) {
      const dep = resolveImport(root, file, spec);
      if (dep && reaches(dep, stack)) {
        hit = true;
        break;
      }
    }
    stack.delete(file);
    memo.set(file, hit);
    return hit;
  };
  return tests.filter((t) => want.has(t) || reaches(t, new Set()));
}

function readPackageJson(root: string): { scripts?: Record<string, string>; deps: Record<string, string> } {
  try {
    const pkg = JSON.parse(fs.readFileSync(path.join(root, "package.json"), "utf8"));
    return { scripts: pkg.scripts, deps: { ...(pkg.dependencies ?? {}), ...(pkg.devDependencies ?? {}) } };
  } catch {
    return { deps: {} };
  }
}

/**
 * Plans a run of the tests related to related_files (all tests when empty).
 * Runners: vitest or jest when installed in the worktree, else node:test with
 * the Litmus TypeScript loader.
 */
export function testPlan(params: TestPlanParams): TestPlan {
  const root = params.worktree;
  if (!root || !path.isAbsolute(root)) throw new Error("test_plan: absolute worktree path is required");
  const related = (params.related_files ?? []).map((f) => {
    resolveInRepo(root, f);
    return f;
  });
  const all = findTestFiles(root);
  const tests = related.length > 0 ? relatedTests(root, all, related) : all;
  const onlyTestFiles = related.length > 0 && related.every(isTestFile);
  const { deps } = readPackageJson(root);
  const bin = (name: string) => path.join(root, "node_modules", ".bin", name);

  if ("vitest" in deps && fs.existsSync(bin("vitest"))) {
    const args = onlyTestFiles ? ["run", ...related] : related.length ? ["related", "--run", ...related] : ["run"];
    return { command: [bin("vitest"), ...args], test_files: tests, runner: "vitest" };
  }
  if ("jest" in deps && fs.existsSync(bin("jest"))) {
    const args = onlyTestFiles ? ["--runTestsByPath", ...related] : related.length ? ["--findRelatedTests", ...related] : [];
    return { command: [bin("jest"), "--ci", ...args], test_files: tests, runner: "jest" };
  }
  if (tests.length === 0) return { command: [], test_files: [], runner: "node" };
  return {
    command: [process.execPath, ...NODE_FLAGS, "--test", ...inProcess(tests), "--test-reporter=tap", ...tests],
    test_files: tests,
    format: "tap",
    runner: "node",
  };
}

/**
 * node:test runs every test file in a child process of its own, which doubles
 * process start-up (and the loader's). With a single file there is nothing to
 * isolate it from, so run it in the runner's process when this Node supports it.
 */
let isolationFlag: string | null | undefined;

function inProcess(tests: string[]): string[] {
  if (tests.length !== 1) return [];
  // Probe once (node rejects unknown options before --version; nothing of the
  // target repo runs): the flag lost its "experimental-" prefix in later Nodes.
  isolationFlag ??=
    ["--test-isolation=none", "--experimental-test-isolation=none"].find(
      (f) => spawnSync(process.execPath, [f, "--version"], { stdio: "ignore", timeout: 5000 }).status === 0,
    ) ?? null;
  return isolationFlag ? [isolationFlag] : [];
}

export interface ExecPlan {
  /** Where the core must write the snippet, relative to the worktree. */
  file: string;
  command: string[];
}

let snippetSeq = 0;

/** Plans running a TypeScript snippet (as an ES module) inside the worktree. */
export function execPlan(params: { worktree?: string; code?: string }): ExecPlan {
  const root = params.worktree;
  if (!root || !path.isAbsolute(root)) throw new Error("exec_plan: absolute worktree path is required");
  if (typeof params.code !== "string") throw new Error("exec_plan: code is required");
  snippetSeq++;
  const file = `.litmus-snippets/snippet-${process.pid}-${snippetSeq}.mts`;
  return { file, command: [process.execPath, ...NODE_FLAGS, file] };
}
