/**
 * Node module hooks: resolve extensionless / ".js"-suffixed relative imports
 * to TypeScript sources, and transpile TypeScript with the plugin's own
 * compiler (no type checking). Runs inside target-repo processes.
 */
import { createHash } from "node:crypto";
import * as fs from "node:fs";
import * as module from "node:module";
import type { LoadHook, ResolveHook } from "node:module";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

// Loading the TypeScript compiler (~9 MB of JS) dominates the start-up of
// every target process (tests, mutants, fuzz harnesses). So: cache V8
// bytecode, cache transpiled output on disk by content, and import
// `typescript` only on a cache miss.
(module as { enableCompileCache?: () => unknown }).enableCompileCache?.();

const require = module.createRequire(import.meta.url);
const TS_VERSION: string = (() => {
  try {
    return JSON.parse(fs.readFileSync(require.resolve("typescript/package.json"), "utf8")).version;
  } catch {
    return "unknown";
  }
})();
const CACHE_DIR = path.join(os.tmpdir(), `litmus-ts-cache-${process.getuid?.() ?? "u"}`);
const CACHE_SALT = "loader-v1";

// require(), not import(): the compile cache only covers the CommonJS loader.
let tsModule: typeof import("typescript") | undefined;
const loadTS = () => (tsModule ??= require("typescript") as typeof import("typescript"));

const TS_FILE = /\.(ts|tsx|mts|cts)$/;

function candidates(p: string): string[] {
  const out = [p];
  if (/\.(js|mjs|cjs|jsx)$/.test(p)) out.push(p.replace(/\.(m|c)?jsx?$/, (m) => m.replace("js", "ts")));
  for (const ext of [".ts", ".tsx", ".mts", ".cts"]) out.push(p + ext);
  for (const ext of [".ts", ".tsx"]) out.push(`${p}/index${ext}`);
  return out;
}

export const resolve: ResolveHook = async (specifier, context, next) => {
  const relative = specifier.startsWith("./") || specifier.startsWith("../") || specifier.startsWith("/") || specifier.startsWith("file:");
  if (relative && context.parentURL?.startsWith("file:")) {
    const p = fileURLToPath(new URL(specifier, context.parentURL));
    for (const c of candidates(p)) {
      if (TS_FILE.test(c) && fs.existsSync(c) && fs.statSync(c).isFile()) {
        return { url: pathToFileURL(c).href, format: "module", shortCircuit: true };
      }
    }
  }
  return next(specifier, context);
};

export const load: LoadHook = async (url, context, next) => {
  if (url.startsWith("file:") && TS_FILE.test(new URL(url).pathname)) {
    const file = fileURLToPath(url);
    return { format: "module", source: await transpile(file, fs.readFileSync(file, "utf8")), shortCircuit: true };
  }
  return next(url, context);
};

/** True for the generated snippets that ExecSnippet writes into a worktree. */
const isSnippet = (file: string) => file.split(path.sep).includes(".litmus-snippets");

/**
 * Plain-JS snippets (e.g. the difffuzz harness) need no compiler: when
 * type-stripping changes nothing, the source has no TypeScript syntax.
 */
function plainJS(src: string): boolean {
  const strip = (module as { stripTypeScriptTypes?: (s: string, o: { mode: "strip" }) => string }).stripTypeScriptTypes;
  if (!strip) return false;
  try {
    return strip(src, { mode: "strip" }) === src;
  } catch {
    return false;
  }
}

export async function transpile(file: string, src: string): Promise<string> {
  if (isSnippet(file) && plainJS(src)) return src;
  const key = createHash("sha256").update(`${CACHE_SALT}\0${TS_VERSION}\0${file}\0`).update(src).digest("hex");
  const cached = path.join(CACHE_DIR, key.slice(0, 2), `${key}.js`);
  try {
    return fs.readFileSync(cached, "utf8");
  } catch {
    /* miss */
  }
  const ts = loadTS();
  const out = ts.transpileModule(src, {
    fileName: file,
    compilerOptions: {
      module: ts.ModuleKind.ESNext,
      target: ts.ScriptTarget.ES2022,
      jsx: ts.JsxEmit.ReactJSX,
      esModuleInterop: true,
      inlineSourceMap: true,
      inlineSources: true,
    },
  }).outputText;
  try {
    fs.mkdirSync(path.dirname(cached), { recursive: true, mode: 0o700 });
    const tmp = `${cached}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`;
    fs.writeFileSync(tmp, out, { mode: 0o600 });
    fs.renameSync(tmp, cached); // atomic: concurrent workers never see a partial file
  } catch {
    /* best effort: an unwritable cache only costs speed */
  }
  return out;
}
