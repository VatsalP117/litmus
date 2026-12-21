import test from "node:test";
import assert from "node:assert/strict";
import { applyDiscount } from "./discount.ts";

test("basic amount", () => {
  assert.equal(applyDiscount(50), 50);
});
