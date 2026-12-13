/**
 * `node --import <dist/register.js>` installs the Litmus TypeScript loader in
 * target-repo processes (tests, mutants, fuzz harnesses) so TypeScript with
 * extensionless relative imports runs without a build step.
 */
import { register } from "node:module";

register("./loader.js", import.meta.url);
