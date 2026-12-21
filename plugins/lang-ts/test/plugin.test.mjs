import test from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import * as path from "node:path";
import * as fs from "node:fs";
import * as os from "node:os";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const pluginEntry = path.resolve(__dirname, "..", "dist", "index.js");

function sendRPC(requests) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [pluginEntry], { stdio: ["pipe", "pipe", "pipe"] });
    let out = "";
    let err = "";
    child.stdout.on("data", (d) => (out += d.toString()));
    child.stderr.on("data", (d) => (err += d.toString()));
    child.on("error", reject);
    child.on("close", (code) => {
      if (code !== 0 && !out.trim()) {
        reject(new Error(`plugin exited ${code}: ${err}`));
        return;
      }
      const responses = out
        .trim()
        .split("\n")
        .filter(Boolean)
        .map((line) => JSON.parse(line));
      resolve(responses);
    });
    for (const r of requests) {
      child.stdin.write(JSON.stringify(r) + "\n");
    }
    child.stdin.end();
  });
}

test("capabilities, symbols, and mutate over NDJSON stdio", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "lang-ts-test-"));
  const filePath = path.join(tmpDir, "calc.ts");
  fs.writeFileSync(
    filePath,
    `export function clamp(x: number, max: number): number {\n  if (x > max) {\n    return max;\n  }\n  return x;\n}\n`,
    "utf8"
  );

  try {
    const responses = await sendRPC([
      { id: "1", method: "capabilities" },
      { id: "2", method: "symbols", params: { repo_root: tmpDir, changed_files: ["calc.ts"] } },
      { id: "3", method: "mutate", params: { file: filePath, changed_lines: [2], max_mutants: 5 } },
    ]);

    assert.equal(responses.length, 3);
    assert.equal(responses[0].ok, true);
    assert.equal(responses[0].result.name, "typescript");
    assert.ok(responses[0].result.capabilities.includes("symbols"));

    assert.equal(responses[1].ok, true);
    assert.equal(responses[1].result.symbols.length, 1);
    assert.equal(responses[1].result.symbols[0].name, "clamp");
    assert.equal(responses[1].result.symbols[0].pure_hint, true);

    assert.equal(responses[2].ok, true);
    assert.ok(responses[2].result.length >= 2);
    assert.ok(responses[2].result.some((m) => m.kind === "delete_guard"));
    assert.ok(responses[2].result.some((m) => m.kind === "flip_comparison"));
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
