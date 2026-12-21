import * as fs from "node:fs";
import * as path from "node:path";
import ts from "typescript";

export interface SymbolInfo {
  file: string;
  name: string;
  kind: string; // function | method | route | handler
  start_line: number;
  end_line: number;
  signature: string;
  calls: string[];
  guards: string[];
  exported: boolean;
  pure_hint: boolean;
}

const BUILTIN_IGNORE = new Set([
  "Number",
  "String",
  "Boolean",
  "BigInt",
  "Symbol",
  "Array",
  "Object",
  "Map",
  "Set",
  "Date",
  "RegExp",
  "Error",
  "TypeError",
  "RangeError",
  "Promise",
  "parseInt",
  "parseFloat",
  "isNaN",
  "isFinite",
  "encodeURIComponent",
  "decodeURIComponent",
  "JSON.stringify",
  "JSON.parse",
  "Math.max",
  "Math.min",
  "Math.floor",
  "Math.ceil",
  "Math.round",
  "Math.abs",
  "console.log",
  "console.warn",
  "console.error",
  "console.debug",
  "Array.isArray",
  "Object.keys",
  "Object.values",
  "Object.entries",
]);

const IO_IMPORT_PATTERNS = [
  /^(node:)?(fs|http|https|net|tls|dgram|child_process|cluster|worker_threads|dns|os|process)$/,
  /^(pg|mysql|mysql2|sqlite3|better-sqlite3|prisma|@prisma\/client|drizzle-orm|mongoose|redis|ioredis|axios|got|undici|node-fetch|express|fastify|koa)$/,
];

const ROUTE_METHODS = new Set(["get", "post", "put", "patch", "delete", "all", "use"]);

export function extractSymbolsForFiles(
  repoRoot: string,
  files: string[]
): SymbolInfo[] {
  const seen = new Set<string>();
  const out: SymbolInfo[] = [];

  for (const rel of files) {
    const normRel = rel.split(path.sep).join("/");
    if (seen.has(normRel)) continue;
    seen.add(normRel);

    const absPath = path.isAbsolute(rel) ? rel : path.join(repoRoot, rel);
    if (!fs.existsSync(absPath) || !fs.statSync(absPath).isFile()) continue;

    const src = fs.readFileSync(absPath, "utf8");
    const scriptKind = absPath.endsWith(".tsx")
      ? ts.ScriptKind.TSX
      : absPath.endsWith(".jsx")
      ? ts.ScriptKind.JSX
      : absPath.endsWith(".js") || absPath.endsWith(".mjs")
      ? ts.ScriptKind.JS
      : ts.ScriptKind.TS;

    const sf = ts.createSourceFile(absPath, src, ts.ScriptTarget.Latest, true, scriptKind);
    const hasIOImport = fileHasIOImport(sf);

    visitTopLevel(sf, normRel, hasIOImport, out);
  }

  return out;
}

function fileHasIOImport(sf: ts.SourceFile): boolean {
  for (const stmt of sf.statements) {
    if (ts.isImportDeclaration(stmt) && ts.isStringLiteral(stmt.moduleSpecifier)) {
      const mod = stmt.moduleSpecifier.text;
      if (IO_IMPORT_PATTERNS.some((re) => re.test(mod))) {
        return true;
      }
    }
  }
  return false;
}

function hasExportModifier(node: ts.Node): boolean {
  if (!ts.canHaveModifiers(node)) return false;
  const mods = ts.getModifiers(node);
  return !!mods?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
}

function lineOf(sf: ts.SourceFile, pos: number): number {
  return sf.getLineAndCharacterOfPosition(pos).line + 1;
}

function formatSignature(sf: ts.SourceFile, fn: ts.SignatureDeclarationBase): string {
  const params = fn.parameters.map((p) => p.getText(sf)).join(", ");
  const ret = fn.type ? `: ${fn.type.getText(sf)}` : "";
  return `(${params})${ret}`;
}

function normalizeCallee(expr: ts.LeftHandSideExpression, sf: ts.SourceFile): string {
  if (ts.isIdentifier(expr)) {
    return expr.text;
  }
  if (ts.isPropertyAccessExpression(expr)) {
    const left = ts.isIdentifier(expr.expression)
      ? expr.expression.text
      : ts.isPropertyAccessExpression(expr.expression)
      ? normalizeCallee(expr.expression, sf)
      : expr.expression.kind === ts.SyntaxKind.ThisKeyword
      ? "this"
      : "";
    if (left) return `${left}.${expr.name.text}`;
    return expr.name.text;
  }
  return expr.getText(sf).replace(/\s+/g, "");
}

function analyzeBody(
  sf: ts.SourceFile,
  body: ts.Node | undefined,
  extraGuards: string[],
  hasIOImport: boolean
): { calls: string[]; guards: string[]; pureHint: boolean } {
  const callsSet = new Set<string>();
  const guardsSet = new Set<string>(extraGuards);
  let hasSideEffectCall = false;

  if (!body) {
    return { calls: [], guards: Array.from(guardsSet), pureHint: !hasIOImport };
  }

  // Collect all calls in body and inspect statement-level guard calls.
  function collectCalls(node: ts.Node, inGuardPosition: boolean): void {
    if (ts.isCallExpression(node)) {
      const callee = normalizeCallee(node.expression, sf);
      if (callee) {
        callsSet.add(callee);
        if (/^(fetch|process\.|fs\.|db\.|console\.)/.test(callee)) {
          hasSideEffectCall = true;
        }
        if (inGuardPosition && !BUILTIN_IGNORE.has(callee) && !callee.startsWith("Math.") && !callee.startsWith("Object.") && !callee.startsWith("Array.")) {
          guardsSet.add(callee);
        }
      }
    }
    ts.forEachChild(node, (child) => collectCalls(child, inGuardPosition));
  }

  if (ts.isBlock(body)) {
    const stmts = body.statements;
    // Statements before the final statement (or inside early if-guards) are treated as guard candidates.
    const lastIdx = stmts.length - 1;
    stmts.forEach((stmt, idx) => {
      const isReturn = ts.isReturnStatement(stmt);
      const isEarlyGuard =
        (!isReturn && idx < lastIdx) ||
        ts.isIfStatement(stmt) ||
        ts.isExpressionStatement(stmt);
      collectCalls(stmt, isEarlyGuard && !isReturn);
    });
  } else {
    collectCalls(body, false);
  }

  return {
    calls: Array.from(callsSet).sort(),
    guards: Array.from(guardsSet).sort(),
    pureHint: !hasIOImport && !hasSideEffectCall,
  };
}

function visitTopLevel(
  sf: ts.SourceFile,
  relFile: string,
  hasIOImport: boolean,
  out: SymbolInfo[]
): void {
  for (const stmt of sf.statements) {
    // 1. FunctionDeclaration
    if (ts.isFunctionDeclaration(stmt) && stmt.name) {
      const { calls, guards, pureHint } = analyzeBody(sf, stmt.body, [], hasIOImport);
      const exported = hasExportModifier(stmt);
      const kind = /^handle[A-Z]/.test(stmt.name.text) ? "handler" : "function";
      out.push({
        file: relFile,
        name: stmt.name.text,
        kind,
        start_line: lineOf(sf, stmt.getStart(sf)),
        end_line: lineOf(sf, stmt.getEnd()),
        signature: formatSignature(sf, stmt),
        calls,
        guards,
        exported,
        pure_hint: exported && pureHint,
      });
      continue;
    }

    // 2. Exported or top-level const foo = (...) => { ... }
    if (ts.isVariableStatement(stmt)) {
      const exported = hasExportModifier(stmt);
      for (const decl of stmt.declarationList.declarations) {
        if (!ts.isIdentifier(decl.name) || !decl.initializer) continue;
        if (ts.isArrowFunction(decl.initializer) || ts.isFunctionExpression(decl.initializer)) {
          const fn = decl.initializer;
          const { calls, guards, pureHint } = analyzeBody(sf, fn.body, [], hasIOImport);
          const kind = /^handle[A-Z]/.test(decl.name.text) ? "handler" : "function";
          out.push({
            file: relFile,
            name: decl.name.text,
            kind,
            start_line: lineOf(sf, stmt.getStart(sf)),
            end_line: lineOf(sf, stmt.getEnd()),
            signature: formatSignature(sf, fn),
            calls,
            guards,
            exported,
            pure_hint: exported && pureHint,
          });
        }
      }
      continue;
    }

    // 3. ClassDeclaration methods
    if (ts.isClassDeclaration(stmt) && stmt.name) {
      const classExported = hasExportModifier(stmt);
      for (const member of stmt.members) {
        if (ts.isMethodDeclaration(member) && ts.isIdentifier(member.name)) {
          const { calls, guards, pureHint } = analyzeBody(sf, member.body, [], hasIOImport);
          out.push({
            file: relFile,
            name: `${stmt.name.text}.${member.name.text}`,
            kind: "method",
            start_line: lineOf(sf, member.getStart(sf)),
            end_line: lineOf(sf, member.getEnd()),
            signature: formatSignature(sf, member),
            calls,
            guards,
            exported: classExported,
            pure_hint: false,
          });
        }
      }
      continue;
    }

    // 4. Express/Fastify-style router.post("/path", middleware..., handler)
    if (ts.isExpressionStatement(stmt) && ts.isCallExpression(stmt.expression)) {
      const call = stmt.expression;
      if (
        ts.isPropertyAccessExpression(call.expression) &&
        ROUTE_METHODS.has(call.expression.name.text.toLowerCase()) &&
        call.arguments.length >= 2 &&
        ts.isStringLiteral(call.arguments[0])
      ) {
        const routePath = call.arguments[0].text;
        const middlewareGuards: string[] = [];
        for (let i = 1; i < call.arguments.length - 1; i++) {
          const arg = call.arguments[i];
          if (ts.isIdentifier(arg)) {
            middlewareGuards.push(arg.text);
          } else if (ts.isCallExpression(arg)) {
            middlewareGuards.push(normalizeCallee(arg.expression, sf));
          }
        }
        const handlerArg = call.arguments[call.arguments.length - 1];
        const body =
          ts.isArrowFunction(handlerArg) || ts.isFunctionExpression(handlerArg)
            ? handlerArg.body
            : undefined;
        const { calls, guards } = analyzeBody(sf, body, middlewareGuards, hasIOImport);
        out.push({
          file: relFile,
          name: `${call.expression.name.text.toUpperCase()} ${routePath}`,
          kind: "route",
          start_line: lineOf(sf, stmt.getStart(sf)),
          end_line: lineOf(sf, stmt.getEnd()),
          signature: routePath,
          calls: Array.from(new Set([...calls, ...middlewareGuards])).sort(),
          guards,
          exported: true,
          pure_hint: false,
        });
      }
    }
  }
}
