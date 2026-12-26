/**
 * Imported first by index.ts: turns on Node's V8 compile cache (Node >= 22.1).
 *
 * The plugin loads `typescript` with `import ts = require("typescript")`
 * rather than `import ts from "typescript"`: importing the ~9 MB CommonJS
 * bundle through the ESM loader makes Node scan it for module syntax and
 * lex it for named exports (~350 ms), and the compile cache only covers
 * the CommonJS loader.
 */
import * as module from "node:module";

(module as { enableCompileCache?: () => unknown }).enableCompileCache?.();
