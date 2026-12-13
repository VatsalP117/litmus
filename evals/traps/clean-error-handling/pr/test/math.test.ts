import assert from "node:assert/strict";
import { test } from "node:test";
import { add, divide } from "../src/math";

test("adds two numbers", () => {
  assert.equal(add(1, 2), 3);
  assert.equal(add(-1, 1), 0);
});

test("divides", () => {
  assert.equal(divide(6, 3), 2);
  assert.equal(divide(1, 4), 0.25);
});

test("rejects division by zero", () => {
  try {
    divide(1, 0);
    assert.fail("expected a RangeError");
  } catch (err) {
    assert.ok(err instanceof RangeError);
    assert.equal(err.message, "division by zero");
  }
});
