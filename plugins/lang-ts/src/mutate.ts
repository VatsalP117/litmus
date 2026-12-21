import * as fs from "node:fs";
import ts from "typescript";

export interface Mutant {
  id: string;
  file: string;
  line: number;
  kind: string; // delete_guard | flip_comparison | invert_bool | drop_await | flip_arithmetic
  description: string;
  original: string;
  replacement: string;
  patched_src: string;
}

interface CandidateMutant extends Mutant {
  priority: number;
}

const COMPARISON_FLIPS = new Map<ts.SyntaxKind, { op: string; flip: string }>([
  [ts.SyntaxKind.GreaterThanToken, { op: ">", flip: ">=" }],
  [ts.SyntaxKind.GreaterThanEqualsToken, { op: ">=", flip: ">" }],
  [ts.SyntaxKind.LessThanToken, { op: "<", flip: "<=" }],
  [ts.SyntaxKind.LessThanEqualsToken, { op: "<=", flip: "<" }],
  [ts.SyntaxKind.EqualsEqualsEqualsToken, { op: "===", flip: "!==" }],
  [ts.SyntaxKind.ExclamationEqualsEqualsToken, { op: "!==", flip: "===" }],
  [ts.SyntaxKind.EqualsEqualsToken, { op: "==", flip: "!=" }],
  [ts.SyntaxKind.ExclamationEqualsToken, { op: "!=", flip: "==" }],
  [ts.SyntaxKind.AmpersandAmpersandToken, { op: "&&", flip: "||" }],
  [ts.SyntaxKind.BarBarToken, { op: "||", flip: "&&" }],
]);

export function generateMutants(
  absFilePath: string,
  relFile: string,
  changedLines: number[],
  maxMutants: number
): Mutant[] {
  if (!fs.existsSync(absFilePath)) return [];
  const src = fs.readFileSync(absFilePath, "utf8");
  const lineSet = new Set(changedLines);
  const sf = ts.createSourceFile(absFilePath, src, ts.ScriptTarget.Latest, true);

  const candidates: CandidateMutant[] = [];
  let seq = 0;

  function lineOf(pos: number): number {
    return sf.getLineAndCharacterOfPosition(pos).line + 1;
  }

  function splice(start: number, end: number, replacement: string): string {
    return src.slice(0, start) + replacement + src.slice(end);
  }

  function addMutant(
    priority: number,
    line: number,
    kind: string,
    description: string,
    start: number,
    end: number,
    replacement: string
  ): void {
    if (lineSet.size > 0 && !lineSet.has(line)) return;
    const original = src.slice(start, end);
    if (original === replacement) return;
    seq++;
    candidates.push({
      priority,
      id: `mut-${seq}`,
      file: relFile,
      line,
      kind,
      description,
      original,
      replacement,
      patched_src: splice(start, end, replacement),
    });
  }

  function isTypeContext(node: ts.Node): boolean {
    let cur: ts.Node | undefined = node;
    while (cur) {
      if (
        ts.isTypeNode(cur) ||
        ts.isInterfaceDeclaration(cur) ||
        ts.isTypeAliasDeclaration(cur) ||
        ts.isImportDeclaration(cur)
      ) {
        return true;
      }
      cur = cur.parent;
    }
    return false;
  }

  function isConsoleLog(node: ts.Node): boolean {
    if (!ts.isCallExpression(node)) return false;
    const txt = node.expression.getText(sf);
    return txt.startsWith("console.");
  }

  function containsEarlyExit(stmt: ts.Statement): boolean {
    if (ts.isReturnStatement(stmt) || ts.isThrowStatement(stmt)) return true;
    if (ts.isBlock(stmt)) {
      return stmt.statements.some((s) => ts.isReturnStatement(s) || ts.isThrowStatement(s));
    }
    return false;
  }

  function visit(node: ts.Node): void {
    if (isTypeContext(node) || isConsoleLog(node)) return;

    // 1. Guard deletion: if (cond) { return/throw ... } -> if (false) { ... }
    if (ts.isIfStatement(node) && containsEarlyExit(node.thenStatement)) {
      const exprStart = node.expression.getStart(sf);
      const exprEnd = node.expression.getEnd();
      const ln = lineOf(exprStart);
      addMutant(
        1,
        ln,
        "delete_guard",
        `Disable guard condition \`if (${node.expression.getText(sf)})\` by forcing false`,
        exprStart,
        exprEnd,
        "false"
      );
    }

    // 2. Comparison / logical operator flip
    if (ts.isBinaryExpression(node)) {
      const flip = COMPARISON_FLIPS.get(node.operatorToken.kind);
      if (flip) {
        const opStart = node.operatorToken.getStart(sf);
        const opEnd = node.operatorToken.getEnd();
        const ln = lineOf(opStart);
        addMutant(
          2,
          ln,
          "flip_comparison",
          `Flip operator \`${flip.op}\` to \`${flip.flip}\` in \`${node.getText(sf)}\``,
          opStart,
          opEnd,
          flip.flip
        );
      } else if (
        (node.operatorToken.kind === ts.SyntaxKind.PlusToken ||
          node.operatorToken.kind === ts.SyntaxKind.MinusToken ||
          node.operatorToken.kind === ts.SyntaxKind.AsteriskToken) &&
        !ts.isStringLiteral(node.left) &&
        !ts.isStringLiteral(node.right) &&
        !ts.isNoSubstitutionTemplateLiteral(node.left) &&
        !ts.isNoSubstitutionTemplateLiteral(node.right)
      ) {
        const opMap: Record<number, [string, string]> = {
          [ts.SyntaxKind.PlusToken]: ["+", "-"],
          [ts.SyntaxKind.MinusToken]: ["-", "+"],
          [ts.SyntaxKind.AsteriskToken]: ["*", "/"],
        };
        const pair = opMap[node.operatorToken.kind];
        if (pair) {
          const opStart = node.operatorToken.getStart(sf);
          const opEnd = node.operatorToken.getEnd();
          const ln = lineOf(opStart);
          addMutant(
            5,
            ln,
            "flip_arithmetic",
            `Flip arithmetic \`${pair[0]}\` to \`${pair[1]}\` in \`${node.getText(sf)}\``,
            opStart,
            opEnd,
            pair[1]
          );
        }
      }
    }

    // 3. Boolean literal inversion
    if (node.kind === ts.SyntaxKind.TrueKeyword || node.kind === ts.SyntaxKind.FalseKeyword) {
      const start = node.getStart(sf);
      const end = node.getEnd();
      const ln = lineOf(start);
      const repl = node.kind === ts.SyntaxKind.TrueKeyword ? "false" : "true";
      addMutant(
        3,
        ln,
        "invert_bool",
        `Invert boolean literal \`${src.slice(start, end)}\` to \`${repl}\``,
        start,
        end,
        repl
      );
    }

    // 4. Drop await
    if (ts.isAwaitExpression(node)) {
      const start = node.getStart(sf);
      const end = node.getEnd();
      const ln = lineOf(start);
      addMutant(
        4,
        ln,
        "drop_await",
        `Drop \`await\` from \`${node.getText(sf)}\``,
        start,
        end,
        node.expression.getText(sf)
      );
    }

    ts.forEachChild(node, visit);
  }

  visit(sf);

  candidates.sort((a, b) => a.priority - b.priority || a.line - b.line);
  const limit = maxMutants > 0 ? maxMutants : 15;
  return candidates.slice(0, limit).map(({ priority: _p, ...m }, idx) => ({
    ...m,
    id: `mut-${idx + 1}`,
  }));
}
