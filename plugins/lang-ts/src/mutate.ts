/**
 * Diff-scoped AST mutation (SPEC 4, Priority 3): syntactically valid mutants
 * on changed lines only, guards and conditionals first.
 */
import * as fs from "node:fs";
import ts = require("typescript"); // require(): see compile-cache.ts
import { resolveInRepo } from "./handlers.js";
import { isTestFile } from "./runtime.js";

export interface MutateParams {
  repo_root?: string;
  file?: string;
  changed_lines?: number[];
  max_mutants?: number;
}

export interface Mutant {
  id: string;
  file: string;
  line: number;
  kind: string;
  description: string;
  original: string;
  replacement: string;
  patched_src: string;
}

// Lower is tried first when the cap bites.
const PRIORITY: Record<string, number> = {
  delete_guard: 0,
  negate_condition: 1,
  flip_comparison: 2,
  swap_logical: 3,
  invert_bool: 4,
  drop_await: 5,
};

const FLIP: Record<string, string> = {
  ">": ">=",
  ">=": ">",
  "<": "<=",
  "<=": "<",
  "===": "!==",
  "!==": "===",
  "==": "!=",
  "!=": "==",
};
const LOGICAL: Record<string, string> = { "&&": "||", "||": "&&" };

interface Edit {
  start: number;
  end: number;
  text: string;
  line: number;
  kind: string;
  description: string;
}

export function mutate(params: MutateParams): { mutants: Mutant[] } {
  const { repo_root: root, file } = params;
  if (!root || !file) throw new Error("mutate: repo_root and file are required");
  if (!/\.(ts|tsx|mts|cts)$/.test(file) || file.endsWith(".d.ts") || isTestFile(file)) return { mutants: [] };
  const text = fs.readFileSync(resolveInRepo(root, file), "utf8");
  return { mutants: mutateSource(file, text, params.changed_lines ?? [], params.max_mutants ?? 15) };
}

export function mutateSource(file: string, text: string, changedLines: number[], max: number): Mutant[] {
  const kind = file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, kind);
  const changed = new Set(changedLines);
  const lineOf = (pos: number) => sf.getLineAndCharacterOfPosition(pos).line + 1;
  const edits: Edit[] = [];
  const add = (start: number, end: number, replacement: string, k: string, description: string) => {
    const line = lineOf(start);
    if (changed.has(line)) edits.push({ start, end, text: replacement, line, kind: k, description });
  };
  const src = (n: ts.Node) => n.getText(sf);

  const visit = (n: ts.Node) => {
    if (isLoggingCall(n, sf)) return; // logs are not behavior worth pinning
    if (ts.isIfStatement(n)) {
      const cond = n.expression;
      add(cond.getStart(sf), cond.getEnd(), `!(${src(cond)})`, "negate_condition", `negate \`${short(src(cond))}\``);
      if (exits(n.thenStatement) && !n.elseStatement) {
        add(n.getStart(sf), n.getEnd(), "{}", "delete_guard", `remove guard \`if (${short(src(cond))}) …\``);
      }
    } else if (ts.isWhileStatement(n) || ts.isConditionalExpression(n)) {
      const cond = ts.isWhileStatement(n) ? n.expression : n.condition;
      add(cond.getStart(sf), cond.getEnd(), `!(${src(cond)})`, "negate_condition", `negate \`${short(src(cond))}\``);
    } else if (ts.isBinaryExpression(n)) {
      const op = n.operatorToken.getText(sf);
      const tok = n.operatorToken;
      if (FLIP[op]) add(tok.getStart(sf), tok.getEnd(), FLIP[op]!, "flip_comparison", `\`${op}\` → \`${FLIP[op]}\``);
      else if (LOGICAL[op]) add(tok.getStart(sf), tok.getEnd(), LOGICAL[op]!, "swap_logical", `\`${op}\` → \`${LOGICAL[op]}\``);
    } else if (n.kind === ts.SyntaxKind.TrueKeyword || n.kind === ts.SyntaxKind.FalseKeyword) {
      const flipped = n.kind === ts.SyntaxKind.TrueKeyword ? "false" : "true";
      add(n.getStart(sf), n.getEnd(), flipped, "invert_bool", `\`${src(n)}\` → \`${flipped}\``);
    } else if (ts.isPrefixUnaryExpression(n) && n.operator === ts.SyntaxKind.ExclamationToken) {
      add(n.getStart(sf), n.getEnd(), `(${src(n.operand)})`, "invert_bool", `drop \`!\` in \`${short(src(n))}\``);
    } else if (ts.isAwaitExpression(n)) {
      add(n.getStart(sf), n.getEnd(), `(${src(n.expression)})`, "drop_await", `drop \`await\` in \`${short(src(n))}\``);
    }
    ts.forEachChild(n, visit);
  };
  visit(sf);

  edits.sort((a, b) => PRIORITY[a.kind]! - PRIORITY[b.kind]! || a.line - b.line || a.start - b.start);
  const out: Mutant[] = [];
  const seen = new Set<string>();
  for (const e of edits) {
    if (out.length >= max) break;
    const patched = text.slice(0, e.start) + e.text + text.slice(e.end);
    if (patched === text || seen.has(patched) || !parses(file, patched, kind)) continue;
    seen.add(patched);
    out.push({
      id: `m${out.length + 1}`,
      file,
      line: e.line,
      kind: e.kind,
      description: e.description,
      original: text.slice(e.start, e.end),
      replacement: e.text,
      patched_src: patched,
    });
  }
  return out;
}

/** True when a statement always leaves the function (return / throw). */
function exits(s: ts.Statement): boolean {
  if (ts.isReturnStatement(s) || ts.isThrowStatement(s)) return true;
  if (ts.isBlock(s) && s.statements.length > 0) return exits(s.statements[s.statements.length - 1]!);
  return false;
}

function isLoggingCall(n: ts.Node, sf: ts.SourceFile): boolean {
  if (!ts.isCallExpression(n)) return false;
  const callee = n.expression.getText(sf);
  return /^(console|logger|log)\./.test(callee);
}

function parses(file: string, text: string, kind: ts.ScriptKind): boolean {
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, false, kind);
  const diags = (sf as unknown as { parseDiagnostics?: readonly ts.Diagnostic[] }).parseDiagnostics ?? [];
  return diags.length === 0;
}

function short(s: string): string {
  const one = s.replace(/\s+/g, " ");
  return one.length > 60 ? one.slice(0, 57) + "..." : one;
}
