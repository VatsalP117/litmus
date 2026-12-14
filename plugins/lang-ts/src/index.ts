/**
 * Litmus TypeScript LanguageAdapter (NDJSON over stdio).
 *
 * Protocol (see SPEC.md Section 3.3):
 *   stdin  -> {"id":"1","method":"capabilities"|"detect"|"symbols"|"typecheck"|"test_plan"|"exec_plan"|"mutate"|"fuzz_seeds"|"fuzz_harness"|"slop_scan","params":{...}}
 *   stdout -> {"id":"1","ok":true,"result":{...}} | {"id":"1","ok":false,"error":"..."}
 *   stderr -> debug logs only (never protocol frames)
 */
import "./compile-cache.js";
import * as readline from "node:readline";
import { fuzzHarness, fuzzSeeds, type FuzzParams } from "./fuzz.js";
import { CAPABILITIES, detect, symbols, typecheck, type SymbolsParams } from "./handlers.js";
import { mutate, type MutateParams } from "./mutate.js";
import { slopScan, type SlopParams } from "./slop.js";
import { execPlan, testPlan, type TestPlanParams } from "./runtime.js";

interface WireRequest {
  id: string;
  method: string;
  params?: Record<string, unknown>;
}

interface WireResponse {
  id: string;
  ok: boolean;
  result?: unknown;
  error?: string;
}

export function handleRequest(req: WireRequest): WireResponse {
  try {
    switch (req.method) {
      case "capabilities":
        return { id: req.id, ok: true, result: { name: "typescript", capabilities: CAPABILITIES } };
      case "detect":
        return { id: req.id, ok: true, result: detect((req.params ?? {}) as { repo_root?: string }) };
      case "symbols":
        return { id: req.id, ok: true, result: symbols((req.params ?? {}) as unknown as SymbolsParams) };
      case "typecheck":
        return { id: req.id, ok: true, result: typecheck((req.params ?? {}) as { worktree?: string }) };
      case "test_plan":
        return { id: req.id, ok: true, result: testPlan((req.params ?? {}) as TestPlanParams) };
      case "exec_plan":
        return { id: req.id, ok: true, result: execPlan((req.params ?? {}) as { worktree?: string; code?: string }) };
      case "mutate":
        return { id: req.id, ok: true, result: mutate((req.params ?? {}) as MutateParams) };
      case "fuzz_seeds":
        return { id: req.id, ok: true, result: fuzzSeeds((req.params ?? {}) as FuzzParams) };
      case "fuzz_harness":
        return { id: req.id, ok: true, result: fuzzHarness((req.params ?? {}) as FuzzParams) };
      case "slop_scan":
        return { id: req.id, ok: true, result: slopScan((req.params ?? {}) as SlopParams) };
      default:
        return { id: req.id, ok: false, error: `unsupported method ${JSON.stringify(req.method)}` };
    }
  } catch (err) {
    return { id: req.id, ok: false, error: err instanceof Error ? err.message : String(err) };
  }
}

function main(): void {
  const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
  rl.on("line", (line) => {
    if (!line.trim()) return;
    let res: WireResponse;
    try {
      const req = JSON.parse(line) as WireRequest;
      if (typeof req.id !== "string" || typeof req.method !== "string") {
        res = { id: typeof req.id === "string" ? req.id : "", ok: false, error: "request needs string id and method" };
      } else {
        res = handleRequest(req);
      }
    } catch (err) {
      res = { id: "", ok: false, error: `invalid JSON frame: ${err instanceof Error ? err.message : String(err)}` };
    }
    process.stdout.write(JSON.stringify(res) + "\n");
  });
  rl.on("close", () => process.exit(0));
  process.stderr.write(`[lang-ts] ready (pid ${process.pid})\n`);
}

main();
