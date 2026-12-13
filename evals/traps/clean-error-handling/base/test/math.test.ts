import assert from "node:assert/strict";
import { test } from "node:test";
import { add, divide } from "../src/math";

test("adds", () => {
  assert.ok(add(1, 2));
});

test("divides", () => {
  assert.equal(divide(6, 3), 2);
});
