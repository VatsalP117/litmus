/**
 * Differential fuzzing support (SPEC 4, Priority 4).
 *
 * Values cross the wire as "tagged JSON": plain JSON for finite numbers,
 * strings, booleans, null, arrays and objects, plus objects of the form
 * {"$litmus": tag, ...} for what JSON cannot hold:
 *   NaN | Infinity | -Infinity | -0 | undefined
 *   {"$litmus":"date","iso":"<ISO-8601>|invalid"}   {"$litmus":"bigint","value":"<decimal>"}
 * and, in outputs only: function, symbol, cycle, error {name,message}, map, set.
 */
import * as fs from "node:fs";
import { pathToFileURL } from "node:url";
import ts = require("typescript"); // require(): see compile-cache.ts
import { resolveInRepo } from "./handlers.js";

export type Tagged = unknown;

const T = (tag: string, extra: Record<string, unknown> = {}) => ({ $litmus: tag, ...extra });

const NUMBERS: Tagged[] = [0, 1, -1, 2, 0.5, -0.5, 100, -100, 1e-7, 2 ** 31, -(2 ** 31), Number.MAX_SAFE_INTEGER,
  1e21, -1e21, T("-0"), T("NaN"), T("Infinity"), T("-Infinity")];
const STRINGS: Tagged[] = ["", " ", "a", "A", "0", "-1", "abc", "  padded  ", "ü", "😀", "‮RTL", "a\nb", "null",
  "<b>x</b>", "a".repeat(256)];
const DATES: Tagged[] = ["2024-02-29T12:00:00.000Z", "2023-03-12T10:30:00.000Z", "2023-11-05T06:30:00.000Z",
  "1970-01-01T00:00:00.000Z", "2000-12-31T23:59:59.999Z", "invalid"].map((iso) => T("date", { iso }));
const BIGINTS: Tagged[] = ["0", "1", "-1", "18446744073709551616"].map((value) => T("bigint", { value }));
const MIXED: Tagged[] = [null, T("undefined"), 0, -1, "", "a", true, [], {}, T("NaN")];

export interface Param {
  name: string;
  type: string;
  optional: boolean;
}

interface Ctx {
  sf: ts.SourceFile;
  aliases: Map<string, ts.TypeNode | ts.InterfaceDeclaration>;
  depth: number;
  /** Number pool: 0, then constants mined from the function body, then NUMBERS. */
  numbers: Tagged[];
  /** String pool: "", then literals mined from the function body, then STRINGS. */
  strings: Tagged[];
}

/**
 * Numeric constants a function compares against are where its behavior
 * changes (`total >= 100`): seed each with its neighbours. Constant
 * products/powers of literals (`2 ** 52`) are folded.
 */
export function minedNumbers(body: ts.Node | undefined, cap = 12): number[] {
  const out: number[] = [];
  const add = (v: number) => {
    for (const x of [v, v - 1, v + 1]) {
      if (Number.isFinite(x) && !out.includes(x) && out.length < cap * 3) out.push(x);
    }
  };
  const value = (e: ts.Node): number | undefined => {
    if (ts.isNumericLiteral(e)) return Number(e.text);
    if (ts.isParenthesizedExpression(e)) return value(e.expression);
    if (ts.isPrefixUnaryExpression(e) && e.operator === ts.SyntaxKind.MinusToken) {
      const v = value(e.operand);
      return v === undefined ? undefined : -v;
    }
    if (ts.isBinaryExpression(e)) {
      const l = value(e.left), r = value(e.right);
      if (l === undefined || r === undefined) return undefined;
      if (e.operatorToken.kind === ts.SyntaxKind.AsteriskAsteriskToken) return l ** r;
      if (e.operatorToken.kind === ts.SyntaxKind.AsteriskToken) return l * r;
    }
    return undefined;
  };
  const visit = (n: ts.Node) => {
    const v = value(n);
    if (v !== undefined) {
      add(v);
      return;
    }
    ts.forEachChild(n, visit);
  };
  if (body) visit(body);
  return out.slice(0, cap * 3);
}

/** String literals in a function body (`coupon === "SAVE5"`): code behind them is unreachable otherwise. */
export function minedStrings(body: ts.Node | undefined, cap = 12): string[] {
  const out = new Set<string>();
  const visit = (n: ts.Node) => {
    if (ts.isStringLiteralLike(n) && n.text.length <= 256 && out.size < cap) out.add(n.text);
    ts.forEachChild(n, visit);
  };
  if (body) visit(body);
  return [...out];
}

/** Value pool for a type annotation (AST only; local aliases/interfaces are expanded). */
function pool(t: ts.TypeNode | undefined, c: Ctx): Tagged[] {
  if (!t || c.depth > 3) return MIXED;
  const sub = (n: ts.TypeNode | undefined) => pool(n, { ...c, depth: c.depth + 1 });
  switch (t.kind) {
    case ts.SyntaxKind.NumberKeyword:
      return c.numbers;
    case ts.SyntaxKind.StringKeyword:
      return c.strings;
    case ts.SyntaxKind.BooleanKeyword:
      return [true, false];
    case ts.SyntaxKind.BigIntKeyword:
      return BIGINTS;
    case ts.SyntaxKind.UndefinedKeyword:
    case ts.SyntaxKind.VoidKeyword:
      return [T("undefined")];
    case ts.SyntaxKind.NullKeyword:
      return [null];
  }
  if (ts.isParenthesizedTypeNode(t)) return pool(t.type, c);
  if (ts.isLiteralTypeNode(t)) {
    const l = t.literal;
    if (ts.isStringLiteral(l)) return [l.text];
    if (ts.isNumericLiteral(l)) return [Number(l.text)];
    if (l.kind === ts.SyntaxKind.TrueKeyword) return [true];
    if (l.kind === ts.SyntaxKind.FalseKeyword) return [false];
    if (l.kind === ts.SyntaxKind.NullKeyword) return [null];
    if (ts.isPrefixUnaryExpression(l) && ts.isNumericLiteral(l.operand)) return [-Number(l.operand.text)];
    return MIXED;
  }
  if (ts.isUnionTypeNode(t)) return interleave(t.types.map((m) => pool(m, c)));
  if (ts.isArrayTypeNode(t)) return arrays(sub(t.elementType));
  if (ts.isTupleTypeNode(t)) {
    const pools = t.elements.map((e) => sub(ts.isNamedTupleMember(e) ? e.type : e));
    return combos(pools, 12);
  }
  if (ts.isTypeLiteralNode(t)) return objects(t.members, c);
  if (ts.isTypeReferenceNode(t)) {
    const name = t.typeName.getText(c.sf);
    const args = t.typeArguments ?? ts.factory.createNodeArray();
    if ((name === "Array" || name === "ReadonlyArray") && args.length === 1) return arrays(sub(args[0]));
    if (name === "Date") return DATES;
    const alias = c.aliases.get(name);
    if (alias) return ts.isInterfaceDeclaration(alias) ? objects(alias.members, c) : sub(alias);
  }
  if (ts.isTypeOperatorNode(t)) return pool(t.type, c); // readonly T[]
  return MIXED;
}

function arrays(elems: Tagged[]): Tagged[] {
  const e = elems.length ? elems : MIXED;
  const out: Tagged[] = [[], [e[0]], [e[1 % e.length]], [e[2 % e.length]], e.slice(0, 3), [e[0], e[0]], e.slice(), [...e].reverse()];
  for (let i = 0; i + 1 < e.length; i++) out.push([e[i], e[i + 1]]); // neighbouring pairs
  return out;
}

function objects(members: ts.NodeArray<ts.TypeElement>, c: Ctx): Tagged[] {
  const props: { key: string; pool: Tagged[]; optional: boolean }[] = [];
  for (const m of members) {
    if (ts.isPropertySignature(m) && m.name && (ts.isIdentifier(m.name) || ts.isStringLiteral(m.name))) {
      props.push({ key: m.name.text, pool: pool(m.type, { ...c, depth: c.depth + 1 }), optional: !!m.questionToken });
    }
  }
  const base: Record<string, Tagged> = {};
  for (const p of props) base[p.key] = p.pool[0];
  const out: Tagged[] = [base];
  for (const p of props) {
    for (const v of p.pool.slice(1, 6)) out.push({ ...base, [p.key]: v });
    if (p.optional) {
      const rest = { ...base };
      delete rest[p.key];
      out.push(rest);
    }
  }
  return out;
}

type Rand = () => number;
type Sampler = (r: Rand) => Tagged;

const pick = <V>(xs: V[], r: Rand): V => xs[Math.floor(r() * xs.length)]!;

/**
 * Random values for a type whose parts should vary together, or undefined when
 * picking from its pool is enough. Pools change one property at a time, so a
 * guard on one property (`if (o.items === 0) return 0`) can hide every change
 * to the others; only joint variation gets past it.
 */
function sampler(t: ts.TypeNode | undefined, c: Ctx): Sampler | undefined {
  if (!t || c.depth > 3) return undefined;
  const deeper = { ...c, depth: c.depth + 1 };
  const orPool = (n: ts.TypeNode | undefined): Sampler => {
    const s = sampler(n, deeper);
    if (s) return s;
    const p = pool(n, deeper);
    return (r) => pick(p.length ? p : MIXED, r);
  };
  const object = (members: ts.NodeArray<ts.TypeElement>): Sampler => {
    const props: { key: string; optional: boolean; value: Sampler }[] = [];
    for (const m of members) {
      if (ts.isPropertySignature(m) && m.name && (ts.isIdentifier(m.name) || ts.isStringLiteral(m.name))) {
        props.push({ key: m.name.text, optional: !!m.questionToken, value: orPool(m.type) });
      }
    }
    return (r) => {
      const o: Record<string, Tagged> = {};
      for (const p of props) if (!p.optional || r() < 0.5) o[p.key] = p.value(r);
      return o;
    };
  };
  const array = (elem: ts.TypeNode): Sampler | undefined => {
    const s = sampler(elem, deeper);
    return s && ((r) => Array.from({ length: 1 + Math.floor(r() * 3) }, () => s(r)));
  };
  if (ts.isParenthesizedTypeNode(t)) return sampler(t.type, c);
  if (ts.isTypeOperatorNode(t)) return sampler(t.type, c); // readonly T[]
  if (ts.isTypeLiteralNode(t)) return object(t.members);
  if (ts.isArrayTypeNode(t)) return array(t.elementType);
  if (ts.isUnionTypeNode(t)) {
    if (!t.types.some((m) => sampler(m, c))) return undefined;
    const each = t.types.map(orPool);
    return (r) => pick(each, r)(r);
  }
  if (ts.isTypeReferenceNode(t)) {
    const name = t.typeName.getText(c.sf);
    const args = t.typeArguments;
    if ((name === "Array" || name === "ReadonlyArray") && args?.length === 1) return array(args[0]!);
    const alias = c.aliases.get(name);
    if (alias) return ts.isInterfaceDeclaration(alias) ? object(alias.members) : sampler(alias, deeper);
  }
  return undefined;
}

function interleave(pools: Tagged[][]): Tagged[] {
  const out: Tagged[] = [];
  for (let i = 0; pools.some((p) => i < p.length); i++) for (const p of pools) if (i < p.length) out.push(p[i]);
  return out;
}

function combos(pools: Tagged[][], max: number): Tagged[][] {
  const base = pools.map((p) => p[0]);
  const out: Tagged[][] = [base];
  pools.forEach((p, i) => p.slice(1).forEach((v) => out.length < max && out.push(base.map((b, j) => (j === i ? v : b)))));
  return out;
}

/** Deterministic PRNG (mulberry32) so seeds are reproducible run to run. */
function rng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function findFunction(sf: ts.SourceFile, name: string): ts.SignatureDeclaration | undefined {
  for (const s of sf.statements) {
    if (ts.isFunctionDeclaration(s) && s.name?.text === name) return s;
    if (ts.isVariableStatement(s)) {
      for (const d of s.declarationList.declarations) {
        if (ts.isIdentifier(d.name) && d.name.text === name && d.initializer) {
          let init: ts.Expression = d.initializer;
          while (ts.isParenthesizedExpression(init) || ts.isAsExpression(init) || ts.isSatisfiesExpression(init)) init = init.expression;
          if (ts.isArrowFunction(init) || ts.isFunctionExpression(init)) return init;
        }
      }
    }
  }
  return undefined;
}

export interface FuzzParams {
  worktree?: string;
  file?: string;
  function?: string;
  count?: number;
  inputs?: Tagged[][];
}

/** Type-directed edge-case argument lists for an exported function. */
export function fuzzSeeds(params: FuzzParams): { params: Param[]; inputs: Tagged[][] } {
  const { worktree, file, function: fn } = params;
  if (!worktree || !file || !fn) throw new Error("fuzz_seeds: worktree, file and function are required");
  const text = fs.readFileSync(resolveInRepo(worktree, file), "utf8");
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true);
  const decl = findFunction(sf, fn);
  if (!decl) throw new Error(`fuzz_seeds: function ${fn} not found in ${file}`);
  const aliases = new Map<string, ts.TypeNode | ts.InterfaceDeclaration>();
  for (const s of sf.statements) {
    if (ts.isTypeAliasDeclaration(s)) aliases.set(s.name.text, s.type);
    if (ts.isInterfaceDeclaration(s)) aliases.set(s.name.text, s);
  }
  const body = (decl as ts.FunctionLikeDeclaration).body;
  const mined = minedNumbers(body);
  const numbers: Tagged[] = [];
  const keys = new Set<string>();
  for (const v of [0, ...mined, ...NUMBERS]) {
    const k = JSON.stringify(v);
    if (!keys.has(k)) {
      keys.add(k);
      numbers.push(v);
    }
  }
  const strings: Tagged[] = [...new Set(["", ...minedStrings(body), ...(STRINGS as string[])])];
  const ctx: Ctx = { sf, aliases, depth: 0, numbers, strings };
  const ps: Param[] = [];
  const pools: Tagged[][] = [];
  const samplers: Sampler[] = [];
  for (const p of decl.parameters) {
    const optional = !!p.questionToken || !!p.initializer;
    ps.push({ name: p.name.getText(sf), type: p.type ? p.type.getText(sf) : "any", optional });
    let pl = p.dotDotDotToken ? [] : pool(p.type, ctx);
    if (optional) pl = [...pl, T("undefined")];
    const values = pl.length ? pl : MIXED;
    pools.push(values);
    const joint = p.dotDotDotToken ? undefined : sampler(p.type, ctx);
    samplers.push((r) => (joint && !(optional && r() < 0.1) ? joint(r) : pick(values, r)));
  }
  const count = Math.max(1, params.count ?? 30);
  const seen = new Set<string>();
  const inputs: Tagged[][] = [];
  const push = (args: Tagged[]) => {
    const k = JSON.stringify(args);
    if (!seen.has(k) && inputs.length < count) {
      seen.add(k);
      inputs.push(args);
    }
  };
  // One parameter at a time, others at their first value, interleaved across
  // parameters so a long pool for one parameter cannot use up the budget…
  const base = pools.map((p) => p[0]);
  if (pools.length === 0) push([]);
  const longest = Math.max(0, ...pools.map((p) => p.length));
  for (let k = 0; k < longest; k++) {
    pools.forEach((p, i) => {
      if (k < p.length) push(base.map((b, j) => (j === i ? p[k] : b)));
    });
  }
  // …then reproducible random combinations, varying object properties together.
  const r = rng(0x5eed);
  for (let tries = 0; inputs.length < count && tries < count * 20 && pools.length > 0; tries++) {
    push(samplers.map((s) => s(r)));
  }
  return { params: ps, inputs };
}

/**
 * A self-contained ES module that imports `function` from `file` in the given
 * worktree, calls it once per input, and prints one result per line:
 *   LITMUS_FUZZ {"i":0,"ok":true,"value":<tagged>,"display":"f(1)"}
 *   LITMUS_FUZZ {"i":1,"ok":false,"error":{"name":"TypeError","message":"…"},"display":"f([])"}
 * The function's own console output is sent to stderr.
 */
export function fuzzHarness(params: FuzzParams): { code: string } {
  const { worktree, file, function: fn, inputs } = params;
  if (!worktree || !file || !fn || !Array.isArray(inputs)) throw new Error("fuzz_harness: worktree, file, function and inputs are required");
  const url = pathToFileURL(resolveInRepo(worktree, file)).href;
  const code = `// Generated by Litmus difffuzz.
const write = (o) => process.stdout.write("LITMUS_FUZZ " + JSON.stringify(o) + "\\n");
for (const k of ["log", "info", "warn", "error", "debug"]) console[k] = (...a) => process.stderr.write(a.map(String).join(" ") + "\\n");
const NAME = ${JSON.stringify(fn)};
const INPUTS = ${JSON.stringify(inputs)};
const isTag = (v) => v !== null && typeof v === "object" && !Array.isArray(v) && typeof v.$litmus === "string";
function dec(v) {
  if (Array.isArray(v)) return v.map(dec);
  if (isTag(v)) {
    switch (v.$litmus) {
      case "NaN": return NaN;
      case "Infinity": return Infinity;
      case "-Infinity": return -Infinity;
      case "-0": return -0;
      case "undefined": return undefined;
      case "date": return new Date(v.iso === "invalid" ? NaN : v.iso);
      case "bigint": return BigInt(v.value);
    }
    return v;
  }
  if (v !== null && typeof v === "object") return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, dec(x)]));
  return v;
}
function enc(v, seen = new Set(), depth = 0) {
  if (v === undefined) return { $litmus: "undefined" };
  if (typeof v === "number") {
    if (Number.isNaN(v)) return { $litmus: "NaN" };
    if (v === Infinity) return { $litmus: "Infinity" };
    if (v === -Infinity) return { $litmus: "-Infinity" };
    if (Object.is(v, -0)) return { $litmus: "-0" };
    return v;
  }
  if (typeof v === "bigint") return { $litmus: "bigint", value: v.toString() };
  if (typeof v === "function") return { $litmus: "function" };
  if (typeof v === "symbol") return { $litmus: "symbol", value: String(v.description) };
  if (v === null || typeof v !== "object") return v;
  if (seen.has(v) || depth > 8) return { $litmus: "cycle" };
  seen.add(v);
  try {
    if (v instanceof Date) return { $litmus: "date", iso: Number.isNaN(v.getTime()) ? "invalid" : v.toISOString() };
    if (v instanceof Error) return { $litmus: "error", name: v.name, message: v.message };
    if (v instanceof Map) return { $litmus: "map", entries: [...v.entries()].map((e) => enc(e, seen, depth + 1)) };
    if (v instanceof Set) return { $litmus: "set", values: [...v.values()].map((e) => enc(e, seen, depth + 1)) };
    if (Array.isArray(v)) return v.map((x) => enc(x, seen, depth + 1));
    return Object.fromEntries(Object.keys(v).sort().map((k) => [k, enc(v[k], seen, depth + 1)]));
  } finally {
    seen.delete(v);
  }
}
function show(v) {
  if (v === undefined) return "undefined";
  if (typeof v === "number") return Object.is(v, -0) ? "-0" : String(v);
  if (typeof v === "bigint") return v + "n";
  if (typeof v === "string") return JSON.stringify(v.length > 40 ? v.slice(0, 37) + "..." : v);
  if (v instanceof Date) return Number.isNaN(v.getTime()) ? "new Date(NaN)" : "new Date(" + JSON.stringify(v.toISOString()) + ")";
  if (Array.isArray(v)) return "[" + v.map(show).join(", ") + "]";
  if (v !== null && typeof v === "object") return "{ " + Object.entries(v).map(([k, x]) => k + ": " + show(x)).join(", ") + " }";
  return String(v);
}
const timeout = (p, ms) => Promise.race([p, new Promise((_, rej) => setTimeout(() => rej(Object.assign(new Error("promise did not settle in " + ms + "ms"), { name: "LitmusTimeout" })), ms).unref())]);
let mod;
try {
  mod = await import(${JSON.stringify(url)});
} catch (e) {
  write({ fatal: "import failed: " + (e && e.message ? e.message : String(e)) });
  process.exit(3);
}
const fn = mod[NAME];
if (typeof fn !== "function") {
  write({ fatal: NAME + " is not an exported function" });
  process.exit(3);
}
for (let i = 0; i < INPUTS.length; i++) {
  const args = INPUTS[i].map(dec);
  const display = NAME + "(" + args.map(show).join(", ") + ")";
  try {
    let r = fn(...args);
    if (r && typeof r.then === "function") r = await timeout(r, 2000);
    write({ i, ok: true, value: enc(r), display });
  } catch (e) {
    const name = e && typeof e === "object" && e.name ? String(e.name) : typeof e;
    const message = e && typeof e === "object" && "message" in e ? String(e.message) : String(e);
    write({ i, ok: false, error: { name, message }, display });
  }
}
process.exit(0);
`;
  return { code };
}
