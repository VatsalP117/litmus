/**
 * Node module hooks: resolve extensionless / ".js"-suffixed relative imports
 * to TypeScript sources, and transpile TypeScript with the plugin's own
 * compiler (no type checking). Runs inside target-repo processes.
 */
import * as fs from "node:fs";
import type { LoadHook, ResolveHook } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts from "typescript";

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
    const out = ts.transpileModule(fs.readFileSync(file, "utf8"), {
      fileName: file,
      compilerOptions: {
        module: ts.ModuleKind.ESNext,
        target: ts.ScriptTarget.ES2022,
        jsx: ts.JsxEmit.ReactJSX,
        esModuleInterop: true,
        inlineSourceMap: true,
        inlineSources: true,
      },
    });
    return { format: "module", source: out.outputText, shortCircuit: true };
  }
  return next(url, context);
};
