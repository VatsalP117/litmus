import * as fs from "node:fs";
import * as path from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const PLUGIN_ROOT = path.resolve(__dirname, "..");

export interface ProjectInfo {
  language: string;
  package_manager: string;
  test_runner: string;
  has_typecheck: boolean;
}

export interface CheckResult {
  passed: boolean;
  output: string;
}

export interface TestResult {
  passed: boolean;
  failed_tests: string[];
  output: string;
}

export interface ExecResult {
  exit_code: number;
  stdout: string;
  stderr: string;
  timed_out: boolean;
}

const SAFE_ENV_KEYS = ["PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "USER"];

function scrubbedEnv(): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {
    CI: "true",
    NODE_ENV: "test",
  };
  for (const key of SAFE_ENV_KEYS) {
    if (process.env[key] !== undefined) {
      env[key] = process.env[key];
    }
  }
  return env;
}

export function detectProject(repoRoot: string): ProjectInfo {
  let pkgManager = "npm";
  if (fs.existsSync(path.join(repoRoot, "pnpm-lock.yaml"))) pkgManager = "pnpm";
  else if (fs.existsSync(path.join(repoRoot, "yarn.lock"))) pkgManager = "yarn";
  else if (fs.existsSync(path.join(repoRoot, "bun.lockb"))) pkgManager = "bun";

  let testRunner = "node";
  const pkgPath = path.join(repoRoot, "package.json");
  if (fs.existsSync(pkgPath)) {
    try {
      const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8")) as {
        scripts?: Record<string, string>;
        dependencies?: Record<string, string>;
        devDependencies?: Record<string, string>;
      };
      const allDeps = { ...pkg.dependencies, ...pkg.devDependencies };
      const testScript = pkg.scripts?.test ?? "";
      if (testScript.includes("vitest") || allDeps.vitest) testRunner = "vitest";
      else if (testScript.includes("jest") || allDeps.jest) testRunner = "jest";
      else if (testScript.includes("node")) testRunner = "node";
    } catch {
      // ignore malformed package.json
    }
  }

  const hasTypecheck = fs.existsSync(path.join(repoRoot, "tsconfig.json"));
  return {
    language: "typescript",
    package_manager: pkgManager,
    test_runner: testRunner,
    has_typecheck: hasTypecheck,
  };
}

export function findTscBin(worktree: string): string {
  const localTsc = path.join(worktree, "node_modules", ".bin", "tsc");
  if (fs.existsSync(localTsc)) return localTsc;
  const pluginTsc = path.join(PLUGIN_ROOT, "node_modules", ".bin", "tsc");
  if (fs.existsSync(pluginTsc)) return pluginTsc;
  return "tsc";
}

export function runTypecheck(worktree: string): CheckResult {
  const tscBin = findTscBin(worktree);
  const args = ["--noEmit"];
  const tsconfig = path.join(worktree, "tsconfig.json");
  if (fs.existsSync(tsconfig)) {
    args.push("-p", tsconfig);
  }
  const res = spawnSync(tscBin, args, {
    cwd: worktree,
    env: scrubbedEnv(),
    encoding: "utf8",
    timeout: 30000,
  });
  const output = ((res.stdout ?? "") + "\n" + (res.stderr ?? "")).trim();
  return {
    passed: res.status === 0 && !res.error,
    output,
  };
}

export function runTests(worktree: string, _relatedFiles: string[]): TestResult {
  const info = detectProject(worktree);
  let cmd = "node";
  let args: string[] = ["--test"];

  const pkgPath = path.join(worktree, "package.json");
  if (fs.existsSync(pkgPath)) {
    try {
      const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8")) as {
        scripts?: Record<string, string>;
      };
      if (pkg.scripts?.test) {
        if (info.test_runner === "vitest") {
          cmd = path.join(worktree, "node_modules", ".bin", "vitest");
          if (!fs.existsSync(cmd)) cmd = "npx";
          args = cmd === "npx" ? ["vitest", "run"] : ["run"];
        } else if (info.test_runner === "jest") {
          cmd = path.join(worktree, "node_modules", ".bin", "jest");
          if (!fs.existsSync(cmd)) cmd = "npx";
          args = cmd === "npx" ? ["jest", "--ci"] : ["--ci"];
        } else {
          cmd = "npm";
          args = ["test", "--silent"];
        }
      }
    } catch {
      // fallback to node --test
    }
  }

  const res = spawnSync(cmd, args, {
    cwd: worktree,
    env: scrubbedEnv(),
    encoding: "utf8",
    timeout: 30000,
  });
  const output = ((res.stdout ?? "") + "\n" + (res.stderr ?? "")).trim();
  const failed: string[] = [];
  for (const line of output.split("\n")) {
    if (/^\s*(✖|not ok|FAIL\b)/.test(line)) {
      failed.push(line.trim());
    }
  }
  return {
    passed: res.status === 0 && !res.error,
    failed_tests: failed,
    output,
  };
}

export function execSnippet(worktree: string, code: string): ExecResult {
  const tmpFile = path.join(
    worktree,
    `.litmus-snippet-${process.pid}-${Date.now()}-${Math.random().toString(16).slice(2)}.mts`
  );
  fs.writeFileSync(tmpFile, code, "utf8");
  try {
    const res = spawnSync(process.execPath, [tmpFile], {
      cwd: worktree,
      env: scrubbedEnv(),
      encoding: "utf8",
      timeout: 15000,
    });
    const timedOut =
      (res.error as NodeJS.ErrnoException | undefined)?.code === "ETIMEDOUT" ||
      res.signal === "SIGTERM" ||
      res.signal === "SIGKILL";
    return {
      exit_code: typeof res.status === "number" ? res.status : -1,
      stdout: res.stdout ?? "",
      stderr: res.stderr ?? (res.error ? String(res.error) : ""),
      timed_out: timedOut,
    };
  } finally {
    try {
      fs.unlinkSync(tmpFile);
    } catch {
      // ignore cleanup errors
    }
  }
}
