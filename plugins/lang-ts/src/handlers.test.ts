import { strict as assert } from "node:assert";
import { spawn } from "node:child_process";
import * as path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import * as fs from "node:fs";
import * as os from "node:os";
import { detect, extractSymbols, resolveInRepo, symbols, typecheck } from "./handlers.js";

const here = path.dirname(fileURLToPath(import.meta.url));
const trap = path.resolve(here, "../../../evals/traps/missing-auth");

test("extractSymbols: guards, calls, exports, signatures", () => {
  const src = `
import { requireAuth, audit } from "./auth.js";
export async function handle(req: Req): Promise<Res> {
  const user = await requireAuth(req);
  if (!canEdit(user)) throw new Error("no");
  audit.log("x");
  const helper = () => secret();
  return { status: 200, json: db.save(user) };
}
export const arrow = (x: number) => compute(x);
function internal() { other(); }
export class Ctl {
  run() { requireAuth(this.req); return 1; }
  private hidden() { nope(); }
}
`;
  const syms = extractSymbols("a.ts", src);
  const byName = Object.fromEntries(syms.map((s) => [s.name, s]));

  const h = byName["handle"];
  assert.ok(h);
  assert.equal(h.exported, true);
  assert.equal(h.start_line, 3);
  assert.equal(h.end_line, 9);
  // Statements before the first top-level return count; a throw inside an if does not end the prefix.
  assert.deepEqual(h.guards, ["requireAuth", "canEdit", "audit.log"]);
  // Calls inside nested functions are not attributed to the outer symbol.
  assert.ok(h.calls?.includes("db.save"));
  assert.ok(h.calls?.includes("audit.log"));
  assert.ok(!h.calls?.includes("secret"));
  assert.match(h.signature ?? "", /^export async function handle\(req: Req\): Promise<Res>$/);

  assert.deepEqual(byName["arrow"]?.calls, ["compute"]);
  assert.equal(byName["arrow"]?.guards, undefined);
  assert.equal(byName["internal"]?.exported, false);
  assert.equal(byName["Ctl.run"]?.exported, true);
  assert.deepEqual(byName["Ctl.run"]?.guards, ["requireAuth"]);
  assert.equal(byName["Ctl.hidden"]?.exported, false);
});

test("extractSymbols: pure_hint drops for I/O imports", () => {
  assert.equal(extractSymbols("p.ts", "export function f() { return 1; }")[0]?.pure_hint, true);
  assert.equal(extractSymbols("q.ts", 'import fs from "node:fs";\nexport function f() { return fs; }')[0]?.pure_hint, false);
  assert.equal(extractSymbols("r.ts", "export async function f() { return fetch('x'); }")[0]?.pure_hint, false);
});

test("symbols on the missing-auth trap", () => {
  const res = symbols({
    repo_root: trap,
    changed_files: ["src/routes/refund.ts", "src/routes/health.ts"],
    sibling_files: ["src/routes/charge.ts", "README.md"],
  });
  const names = res.symbols.map((s) => s.name).sort();
  assert.deepEqual(names, ["handleCharge", "handleHealth", "handleRefund"]);
  const charge = res.symbols.find((s) => s.name === "handleCharge");
  assert.deepEqual(charge?.guards, ["requireAuth", "Number"]);
  const refund = res.symbols.find((s) => s.name === "handleRefund");
  assert.ok(!refund?.guards?.includes("requireAuth"));
  assert.ok(refund?.calls?.includes("billingService.refund"));
  assert.deepEqual(res.skipped, ["README.md"]);
});

test("resolveInRepo refuses escapes", () => {
  assert.throws(() => resolveInRepo(trap, "../../etc/passwd"), /escapes/);
  assert.throws(() => resolveInRepo(trap, "/etc/passwd"), /relative/);
});

test("detect on the trap", () => {
  const info = detect({ repo_root: trap });
  assert.equal(info.language, "typescript");
  assert.equal(info.has_typecheck, false);
});

test("stdio protocol round trip", async () => {
  const child = spawn(process.execPath, [path.join(here, "index.js")], { stdio: ["pipe", "pipe", "pipe"] });
  const lines: string[] = [];
  let buf = "";
  child.stdout.on("data", (d: Buffer) => {
    buf += d.toString();
    let i: number;
    while ((i = buf.indexOf("\n")) >= 0) {
      lines.push(buf.slice(0, i));
      buf = buf.slice(i + 1);
    }
  });
  child.stdin.write(JSON.stringify({ id: "1", method: "capabilities" }) + "\n");
  child.stdin.write("not json\n");
  child.stdin.write(JSON.stringify({ id: "3", method: "bogus" }) + "\n");
  child.stdin.end();
  await new Promise((resolve) => child.on("close", resolve));

  const frames = lines.map((l) => JSON.parse(l));
  assert.equal(frames.length, 3);
  assert.deepEqual(frames[0], { id: "1", ok: true, result: { name: "typescript", capabilities: ["detect", "symbols", "typecheck", "test", "mutate", "exec_snippet", "fuzz", "slop"] } });
  assert.equal(frames[1].ok, false);
  assert.equal(frames[2].id, "3");
  assert.match(frames[2].error, /unsupported method/);
});

function tmpProject(files: Record<string, string>): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "litmus-tc-"));
  for (const [rel, text] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(dir, rel)), { recursive: true });
    fs.writeFileSync(path.join(dir, rel), text);
  }
  return dir;
}

const TSCONFIG = JSON.stringify({
  compilerOptions: { strict: true, target: "ES2022", module: "ES2022", moduleResolution: "Bundler", lib: ["ES2022"], types: [] },
  include: ["src"],
});

test("typecheck: clean project passes", () => {
  const dir = tmpProject({ "tsconfig.json": TSCONFIG, "src/a.ts": "export const x: number = 1;\n" });
  const res = typecheck({ worktree: dir });
  assert.equal(res.passed, true, res.output);
  assert.deepEqual(res.diagnostics, []);
});

test("typecheck: structured diagnostics with related locations", () => {
  const dir = tmpProject({
    "tsconfig.json": TSCONFIG,
    "src/money.ts": "export function fmt(cents: number, currency: string): string {\n  return currency + cents;\n}\n",
    "src/use.ts": 'import { fmt } from "./money";\n\nexport const s = fmt(1);\n',
  });
  const res = typecheck({ worktree: dir });
  assert.equal(res.passed, false);
  assert.equal(res.diagnostics.length, 1);
  const d = res.diagnostics[0]!;
  assert.equal(d.code, 2554);
  assert.equal(d.file, "src/use.ts");
  assert.equal(d.line, 3);
  assert.equal(d.column, 18);
  assert.deepEqual(d.related?.map((r) => [r.file, r.line]), [["src/money.ts", 1]]);
  assert.match(res.output, /^src\/use\.ts\(3,18\): error TS2554: Expected 2 arguments, but got 1\.$/);
});

test("typecheck: requires the worktree's own tsconfig", () => {
  const dir = tmpProject({ "src/a.ts": "export {};\n" });
  assert.throws(() => typecheck({ worktree: dir }), /no tsconfig\.json/);
  assert.throws(() => typecheck({ worktree: "relative/dir" }), /absolute/);
});
