/**
 * Litmus TypeScript LanguageAdapter (NDJSON over stdio).
 *
 * Protocol (see SPEC.md Section 3.3):
 *   stdin  -> {"id":"1","method":"capabilities"|"detect"|"symbols"|"typecheck"|"test"|"mutate"|"exec_snippet","params":{...}}
 *   stdout -> {"id":"1","ok":true,"result":{...}}
 *   stderr -> debug logs only (never protocol frames)
 */
import * as path from "node:path";
import * as readline from "node:readline";
import { extractSymbolsForFiles } from "./symbols.js";
import { generateMutants } from "./mutate.js";
import { detectProject, execSnippet, runTests, runTypecheck } from "./exec.js";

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

const CAPABILITIES = ["detect", "symbols", "typecheck", "test", "mutate", "exec_snippet"];

async function handleRequest(req: WireRequest): Promise<WireResponse> {
  const params = req.params ?? {};
  try {
    switch (req.method) {
      case "capabilities":
        return { id: req.id, ok: true, result: { name: "typescript", capabilities: CAPABILITIES } };

      case "detect": {
        const repoRoot = String(params.repo_root ?? ".");
        return { id: req.id, ok: true, result: detectProject(repoRoot) };
      }

      case "symbols": {
        const repoRoot = String(params.repo_root ?? ".");
        const changed = Array.isArray(params.changed_files)
          ? params.changed_files.map(String)
          : [];
        const siblings = Array.isArray(params.sibling_files)
          ? params.sibling_files.map(String)
          : [];
        const symbols = extractSymbolsForFiles(repoRoot, [...changed, ...siblings]);
        return { id: req.id, ok: true, result: { symbols } };
      }

      case "typecheck": {
        const worktree = String(params.worktree ?? ".");
        return { id: req.id, ok: true, result: runTypecheck(worktree) };
      }

      case "test": {
        const worktree = String(params.worktree ?? ".");
        const related = Array.isArray(params.related_files)
          ? params.related_files.map(String)
          : [];
        return { id: req.id, ok: true, result: runTests(worktree, related) };
      }

      case "mutate": {
        const file = String(params.file ?? "");
        const repoRoot = params.repo_root ? String(params.repo_root) : "";
        const absFile =
          repoRoot && !path.isAbsolute(file) ? path.join(repoRoot, file) : file;
        const relFile =
          repoRoot && path.isAbsolute(file) ? path.relative(repoRoot, file) : file;
        const changedLines = Array.isArray(params.changed_lines)
          ? params.changed_lines.map(Number).filter((n) => Number.isFinite(n))
          : [];
        const maxMutants = Number(params.max_mutants ?? 15);
        const mutants = generateMutants(absFile, relFile, changedLines, maxMutants);
        return { id: req.id, ok: true, result: mutants };
      }

      case "exec_snippet": {
        const worktree = String(params.worktree ?? ".");
        const code = String(params.code ?? "");
        return { id: req.id, ok: true, result: execSnippet(worktree, code) };
      }

      default:
        return {
          id: req.id,
          ok: false,
          error: `unknown method: ${req.method}`,
        };
    }
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    return { id: req.id, ok: false, error: message };
  }
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", async (line) => {
  if (!line.trim()) return;
  try {
    const req = JSON.parse(line) as WireRequest;
    const res = await handleRequest(req);
    process.stdout.write(JSON.stringify(res) + "\n");
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    process.stdout.write(JSON.stringify({ id: "", ok: false, error: message }) + "\n");
  }
});
