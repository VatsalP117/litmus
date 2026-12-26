import { strict as assert } from "node:assert";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { test } from "node:test";
import { fuzzHarness, fuzzSeeds, minedNumbers, minedStrings } from "./fuzz.js";
import { mutateSource } from "./mutate.js";
import { execPlan, findTestFiles, relatedTests, testPlan } from "./runtime.js";

function project(files: Record<string, string>): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "litmus-p3-"));
  for (const [rel, text] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(dir, rel)), { recursive: true });
    fs.writeFileSync(path.join(dir, rel), text);
  }
  return dir;
}

function run(dir: string, argv: string[]) {
  return spawnSync(argv[0]!, argv.slice(1), { cwd: dir, encoding: "utf8", env: { PATH: process.env.PATH } });
}

const DISCOUNT = `export function discount(total: number, member: boolean): number {
  if (total < 0) throw new RangeError("negative total");
  if (total >= 100 && member) {
    return total * 0.9;
  }
  console.log("no discount", total > 5);
  return total;
}
`;

test("mutateSource: changed lines only, priority order, valid syntax", () => {
  const ms = mutateSource("src/d.ts", DISCOUNT, [2, 3], 50);
  assert.ok(ms.every((m) => m.line === 2 || m.line === 3), "only changed lines");
  assert.equal(ms[0]!.kind, "delete_guard");
  assert.equal(ms[0]!.line, 2);
  const kinds = ms.map((m) => m.kind);
  assert.deepEqual([...kinds].sort((a, b) => kinds.indexOf(a) - kinds.indexOf(b)), kinds);
  const flip = ms.find((m) => m.kind === "flip_comparison" && m.original === ">=");
  assert.ok(flip);
  assert.equal(flip!.replacement, ">");
  assert.ok(flip!.patched_src.includes("if (total > 100 && member)"));
  assert.ok(ms.some((m) => m.kind === "swap_logical" && m.patched_src.includes("total >= 100 || member")));
  // Nothing from the console.log line (6) even if it were changed.
  assert.equal(mutateSource("src/d.ts", DISCOUNT, [6], 50).length, 0);
  assert.equal(mutateSource("src/d.ts", DISCOUNT, [2, 3], 2).length, 2);
  assert.deepEqual(new Set(ms.map((m) => m.id)).size, ms.length);
});

test("relatedTests follows transitive relative imports", () => {
  const dir = project({
    "src/a.ts": "export const a = 1;\n",
    "src/b.ts": 'import { a } from "./a";\nexport const b = a;\n',
    "src/c.ts": "export const c = 3;\n",
    "test/b.test.ts": 'import { b } from "../src/b.js";\n',
    "test/c.test.ts": 'import { c } from "../src/c";\n',
    "node_modules/x/x.test.ts": "",
  });
  const all = findTestFiles(dir);
  assert.deepEqual(all, ["test/b.test.ts", "test/c.test.ts"]);
  assert.deepEqual(relatedTests(dir, all, ["src/a.ts"]), ["test/b.test.ts"]);
  assert.deepEqual(relatedTests(dir, all, ["test/c.test.ts"]), ["test/c.test.ts"]);
});

test("testPlan with node:test runs TypeScript tests through the loader", () => {
  const dir = project({
    "src/d.ts": DISCOUNT,
    "test/d.test.ts": `import { test } from "node:test";
import assert from "node:assert/strict";
import { discount } from "../src/d";
test("members get 10% off big orders", () => { assert.equal(discount(200, true), 180); });
`,
  });
  const plan = testPlan({ worktree: dir, related_files: ["src/d.ts"] });
  assert.equal(plan.runner, "node");
  assert.deepEqual(plan.test_files, ["test/d.test.ts"]);
  const ok = run(dir, plan.command);
  assert.equal(ok.status, 0, ok.stdout + ok.stderr);
  // Break the code: the same plan now fails.
  fs.writeFileSync(path.join(dir, "src/d.ts"), DISCOUNT.replace("0.9", "0.8"));
  const bad = run(dir, plan.command);
  assert.notEqual(bad.status, 0);
  assert.match(bad.stdout, /not ok 1 - members get 10% off big orders/);
  assert.deepEqual(testPlan({ worktree: dir, related_files: ["src/none.ts"] }).command, []);
});

test("fuzzSeeds: type-directed, deterministic, capped", () => {
  const dir = project({
    "src/f.ts": `type Mode = "fast" | "slow";
interface Opts { scale: number; label?: string }
export function f(xs: number[], mode: Mode, opts: Opts, when?: Date): string { return ""; }
export const g = (s: string) => s.length;
`,
  });
  const a = fuzzSeeds({ worktree: dir, file: "src/f.ts", function: "f", count: 40 });
  const b = fuzzSeeds({ worktree: dir, file: "src/f.ts", function: "f", count: 40 });
  assert.deepEqual(a, b);
  assert.equal(a.inputs.length, 40);
  assert.deepEqual(a.params.map((p) => [p.name, p.optional]), [["xs", false], ["mode", false], ["opts", false], ["when", true]]);
  const flat = JSON.stringify(a.inputs);
  for (const s of ['[]', '"slow"', '{"$litmus":"NaN"}', '"scale"', '{"$litmus":"date"', '{"$litmus":"undefined"}']) {
    assert.ok(flat.includes(s), `seeds lack ${s}`);
  }
  assert.ok(fuzzSeeds({ worktree: dir, file: "src/f.ts", function: "g", count: 5 }).inputs.every((i) => i.length === 1));
  assert.throws(() => fuzzSeeds({ worktree: dir, file: "src/f.ts", function: "nope" }), /not found/);
});

test("fuzzSeeds vary object properties together, past guards and string checks", () => {
  const dir = project({
    "src/o.ts": `interface Order { subtotal: number; items: number; coupon?: string }
export function total(o: Order): number {
  if (o.items === 0) return 0;
  if (o.coupon === "SAVE5" && o.subtotal > 5) return o.subtotal - 5;
  return o.subtotal >= 100 ? o.subtotal * 0.9 : o.subtotal;
}
export const sum = (os: readonly Order[]) => os.reduce((n, o) => n + (o.items === 0 ? 0 : o.subtotal), 0);
`,
  });
  type Order = { subtotal: unknown; items: unknown; coupon?: unknown };
  const seeds = (fn: string) => fuzzSeeds({ worktree: dir, file: "src/o.ts", function: fn, count: 300 }).inputs;
  assert.deepEqual(seeds("total"), seeds("total"));
  const orders = seeds("total").map((i) => i[0] as Order);
  assert.ok(orders.some((o) => o.subtotal === 100 && o.items !== 0), "boundary behind the guard");
  assert.ok(orders.some((o) => o.coupon === "SAVE5" && o.items !== 0 && Number(o.subtotal) > 5), "branch behind the string");
  assert.ok(seeds("sum").some((i) => (i[0] as Order[]).some((o) => o.items !== 0 && o.subtotal !== 0)), "array elements");
  assert.deepEqual(minedStrings(undefined), []);
});

test("fuzzHarness runs inputs and reports values, throws and displays", () => {
  const dir = project({
    "src/m.ts": `export function avg(xs: number[]): number { return xs.reduce((a, b) => a + b) / xs.length; }\n`,
  });
  const inputs = [[[2, 4]], [[]], [[{ $litmus: "NaN" }]]];
  const { code } = fuzzHarness({ worktree: dir, file: "src/m.ts", function: "avg", inputs });
  const plan = execPlan({ worktree: dir, code });
  fs.mkdirSync(path.dirname(path.join(dir, plan.file)), { recursive: true });
  fs.writeFileSync(path.join(dir, plan.file), code);
  const r = run(dir, plan.command);
  assert.equal(r.status, 0, r.stderr);
  const rows = r.stdout
    .split("\n")
    .filter((l) => l.startsWith("LITMUS_FUZZ "))
    .map((l) => JSON.parse(l.slice(12)));
  assert.deepEqual(rows[0], { i: 0, ok: true, value: 3, display: "avg([2, 4])" });
  assert.equal(rows[1].ok, false);
  assert.equal(rows[1].error.name, "TypeError");
  assert.equal(rows[1].display, "avg([])");
  assert.deepEqual(rows[2].value, { $litmus: "NaN" });
});

test("fuzz_seeds mine the function's own constants (and neighbours) into number pools", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "litmus-mine-"));
  try {
    fs.writeFileSync(
      path.join(dir, "fee.ts"),
      "export function fee(amount: number): number {\n  if (amount >= 250) return 0;\n  return Math.abs(amount) >= 2 ** 20 ? -1 : 7;\n}\n",
    );
    const seeds = fuzzSeeds({ worktree: dir, file: "fee.ts", function: "fee", count: 12 });
    const firsts = seeds.inputs.map((i) => i[0]);
    for (const v of [0, 250, 249, 251, 2 ** 20]) assert.ok(firsts.includes(v), `missing ${v} in ${JSON.stringify(firsts)}`);
    assert.deepEqual(minedNumbers(undefined), []);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
