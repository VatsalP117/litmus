/**
 * `node --import <dist/register.js>` installs the Litmus TypeScript loader in
 * target-repo processes (tests, mutants, fuzz harnesses) so TypeScript with
 * extensionless relative imports runs without a build step.
 */
import * as module from "node:module";

(module as { enableCompileCache?: () => unknown }).enableCompileCache?.();

module.register("./loader.js", import.meta.url);
