/**
 * Imported first by index.ts: caches V8 bytecode for the plugin and the
 * TypeScript compiler between runs (Node >= 22.1; a no-op elsewhere).
 */
import * as module from "node:module";

(module as { enableCompileCache?: () => unknown }).enableCompileCache?.();
