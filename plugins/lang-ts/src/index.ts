/**
 * Litmus TypeScript LanguageAdapter (NDJSON over stdio).
 *
 * Protocol (see SPEC.md Section 3.3):
 *   stdin  -> {"id":"1","method":"capabilities"|"detect"|"symbols"|"mutate","params":{...}}
 *   stdout -> {"id":"1","ok":true,"result":{...}}
 *   stderr -> debug logs only (never protocol frames)
 */
import * as readline from "node:readline";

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
  switch (req.method) {
    case "capabilities":
      return { id: req.id, ok: true, result: { name: "typescript", capabilities: CAPABILITIES } };
    default:
      return {
        id: req.id,
        ok: false,
        error: `method ${req.method} not yet implemented (Phase 1 deliverable — see SPEC.md)`,
      };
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
