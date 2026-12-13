import { strict as assert } from "node:assert";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { test } from "node:test";
import { slopScan, type SlopSignal } from "./slop.js";

/** Writes files into a fresh temp repo and returns its path. */
function repo(files: Record<string, string>): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "litmus-slop-"));
  for (const [rel, text] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(dir, rel)), { recursive: true });
    fs.writeFileSync(path.join(dir, rel), text);
  }
  return dir;
}

/** Lines of `head` that differ from `base` (a crude line diff: enough for tests). */
function addedLines(base: string | undefined, head: string): number[] {
  const b = new Set((base ?? "").split("\n"));
  return head.split("\n").flatMap((l, i) => (base === undefined || !b.has(l) ? [i + 1] : []));
}

function scan(files: Record<string, string>, changed: Record<string, { base?: string }>): SlopSignal[] {
  const root = repo(files);
  try {
    return slopScan({
      repo_root: root,
      files: Object.entries(changed).map(([p, c]) => ({
        path: p,
        base_src: c.base,
        changed_lines: addedLines(c.base, files[p]!),
      })),
    }).signals;
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
}

const kinds = (s: SlopSignal[]) => s.map((x) => `${x.kind}@${x.line}`);

test("skip_added: new .skip/.only/xit/options are flagged with fixes; pre-existing ones are not", () => {
  const base = `import { it, test } from "vitest";
it.skip("legacy flake", () => {});
it("adds", () => { expect(1 + 1).toBe(2); });
test("subtracts", () => { expect(2 - 1).toBe(1); });
`;
  const head = `import { it, test } from "vitest";
it.skip("legacy flake", () => {});
it.skip("adds", () => { expect(1 + 1).toBe(2); });
test.only("subtracts", () => { expect(2 - 1).toBe(1); });
xit("multiplies", () => {});
test("divides", { skip: true }, () => {});
`;
  const s = scan({ "src/math.test.ts": head }, { "src/math.test.ts": { base } });
  assert.deepEqual(kinds(s), ["skip_added@3", "skip_added@4", "skip_added@5", "skip_added@6"]);
  assert.equal(s[0]!.fix?.replacement, `it("adds", () => { expect(1 + 1).toBe(2); });`);
  assert.equal(s[1]!.fix?.replacement, `test("subtracts", () => { expect(2 - 1).toBe(1); });`);
  assert.match(s[1]!.message, /every other test/);
  assert.equal(s[2]!.fix?.replacement, `it("multiplies", () => {});`);
  assert.equal(s[3]!.fix, undefined);
});

test("assertion_weakened: exact checks replaced by weak ones; strengthened or untouched tests are silent", () => {
  const base = `import { expect, it } from "vitest";
it("totals the cart", () => {
  const t = total([1, 2]);
  expect(t).toBe(3);
  expect(t).toBeGreaterThan(0);
});
it("formats", () => {
  expect(format(1)).toBeDefined();
});
`;
  const head = `import { expect, it } from "vitest";
it("totals the cart", () => {
  const t = total([1, 2]);
  expect(t).toBeDefined();
  expect(t).toBeGreaterThan(0);
});
it("formats", () => {
  expect(format(1)).toEqual("$1.00");
});
`;
  const s = scan({ "test/cart.test.ts": head }, { "test/cart.test.ts": { base } });
  assert.deepEqual(kinds(s), ["assertion_weakened@2"]);
  assert.match(s[0]!.message, /2 → 1 exact/);
  assert.match(s[0]!.message, /removed `toBe`/);
  assert.match(s[0]!.message, /added only `toBeDefined`/);
});

test("assertion_weakened: node:assert strict → ok", () => {
  const base = `import assert from "node:assert";
import { test } from "node:test";
test("parses", () => { assert.deepEqual(parse("a=1"), { a: 1 }); });
`;
  const head = `import assert from "node:assert";
import { test } from "node:test";
test("parses", () => { assert.ok(parse("a=1")); });
`;
  assert.deepEqual(kinds(scan({ "a.test.ts": head }, { "a.test.ts": { base } })), ["assertion_weakened@3"]);
});

test("swallowed_error: empty / constant catches flagged; handled, rethrown, commented, predicate ones not", () => {
  const head = `export async function load(id: string) {
  try {
    return await fetchUser(id);
  } catch {
    return null;
  }
}
export function parse(s: string) {
  try { return JSON.parse(s); } catch (e) { throw new Error("bad config", { cause: e }); }
}
export function isJSON(s: string) {
  try { JSON.parse(s); return true; } catch { return false; }
}
export function quiet() {
  try { cleanup(); } catch { /* best effort: temp dir may already be gone */ }
}
export function handled(res: any) {
  try { work(); } catch (err) { res.status(500).send(String(err)); }
}
export const p = fetchUser("x").catch(() => undefined);
export const q = fetchUser("y").catch((e) => report(e));
declare function fetchUser(id: string): Promise<unknown>;
declare function cleanup(): void;
declare function work(): void;
declare function report(e: unknown): void;
`;
  const s = scan({ "src/users.ts": head }, { "src/users.ts": {} });
  assert.deepEqual(kinds(s).filter((k) => k.startsWith("swallowed")), ["swallowed_error@4", "swallowed_error@20"]);
  assert.match(s.find((x) => x.line === 4)!.message, /`null`/);
});

test("swallowed_assertion: try/catch around an assertion in a test", () => {
  const head = `import { expect, it } from "vitest";
it("rounds", () => {
  try {
    expect(round(1.005, 2)).toBe(1.01);
  } catch (e) {
    console.warn("flaky", e);
  }
});
it("throws on bad input", () => {
  try { round(NaN, 2); } catch (e) { expect(e).toBeInstanceOf(RangeError); }
});
declare function round(n: number, d: number): number;
`;
  assert.deepEqual(kinds(scan({ "src/round.test.ts": head }, { "src/round.test.ts": {} })), ["swallowed_assertion@5"]);
});

test("reinvented_utility: structurally identical to an existing export, modulo names", () => {
  const util = `export function slugify(title: string): string {
  const cleaned = title.trim().toLowerCase();
  return cleaned.replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
}
`;
  const head = `export function toSlug(input: string) {
  const s = input.trim().toLowerCase();
  return s.replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
}
export function shout(input: string) {
  const s = input.trim().toUpperCase();
  return s.replace(/[^A-Z0-9]+/g, "_").replace(/^_+|_+$/g, "");
}
`;
  const s = scan({ "src/lib/strings.ts": util, "src/blog/post.ts": head }, { "src/blog/post.ts": {} });
  assert.deepEqual(kinds(s), ["reinvented_utility@1"]);
  assert.deepEqual(s[0]!.related, { file: "src/lib/strings.ts", line: 1 });
  assert.match(s[0]!.evidence, /import \{ slugify \} from "\.\.\/lib\/strings\.js"/);
});

const LIB_DTS = `export interface ClientOptions {
  baseUrl: string;
  timeout?: number;
  retries?: number;
}
export interface Client { get(path: string): Promise<string>; close(): void }
export declare function createClient(opts: ClientOptions): Client;
`;
const LIB_FILES = {
  "node_modules/fake-http/package.json": JSON.stringify({ name: "fake-http", version: "1.0.0", types: "index.d.ts" }),
  "node_modules/fake-http/index.d.ts": LIB_DTS,
  "tsconfig.json": JSON.stringify({
    compilerOptions: { strict: true, target: "ES2022", module: "NodeNext", moduleResolution: "NodeNext", noEmit: true },
    include: ["src"],
  }),
  "package.json": JSON.stringify({ name: "app", type: "module" }),
};

test("unknown_api: options, members and exports the installed .d.ts does not declare", () => {
  const base = `import { createClient } from "fake-http";
export const client = createClient({ baseUrl: "https://api" });
`;
  const head = `import { createClient, createPool } from "fake-http";
export const client = createClient({ baseUrl: "https://api", timout: 500, retries: 2 });
export async function ping() {
  // @ts-ignore
  return client.fetch("/ping");
}
export const local = { a: 1 }.b;
`;
  const s = scan({ ...LIB_FILES, "src/api.ts": head }, { "src/api.ts": { base } });
  assert.deepEqual(kinds(s), ["unknown_api@1", "unknown_api@2", "unknown_api@5"]);
  const [imp, opt, member] = s;
  assert.match(imp!.message, /`createPool` is not exported by `fake-http`/);
  assert.match(opt!.message, /`timout` is not an option of `createClient`/);
  assert.equal(opt!.related?.file, "node_modules/fake-http/index.d.ts");
  assert.equal(opt!.fix?.replacement, `export const client = createClient({ baseUrl: "https://api", timeout: 500, retries: 2 });`);
  assert.match(member!.message, /`client\.fetch` does not exist/);
  assert.match(member!.message, /hidden by a `@ts-ignore`/);
});

test("unknown_api: valid library usage is silent", () => {
  const head = `import { createClient } from "fake-http";
export const client = createClient({ baseUrl: "https://api", timeout: 500 });
export const close = () => client.close();
`;
  assert.deepEqual(scan({ ...LIB_FILES, "src/api.ts": head }, { "src/api.ts": {} }), []);
});
