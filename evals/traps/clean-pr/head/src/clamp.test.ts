import test from "node:test";
import assert from "node:assert/strict";
import { clampPositive } from "./clamp.ts";

test("clampPositive covers all boundaries including exact equality", () => {
  assert.equal(clampPositive(-1, 10), 0);
  assert.equal(clampPositive(0, 10), 0);
  assert.equal(clampPositive(5, 10), 5);
  assert.equal(clampPositive(9, 10), 9);
  assert.equal(clampPositive(10, 10), 10);
  assert.equal(clampPositive(11, 10), 10);
  assert.equal(clampPositive(NaN, 10), 0);
  assert.equal(clampPositive(5, 0), 0);
});
