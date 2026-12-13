import assert from "node:assert/strict";
import { test } from "node:test";
import { orderTotal } from "../src/pricing";

test("plain orders cost their subtotal", () => {
  assert.equal(orderTotal({ subtotal: 42, items: 2 }), 42);
});

test("SAVE5 takes five dollars off, never below zero", () => {
  assert.equal(orderTotal({ subtotal: 20, items: 1, coupon: "SAVE5" }), 15);
  assert.equal(orderTotal({ subtotal: 3, items: 1, coupon: "SAVE5" }), 0);
});

// New in this PR, with both sides of the $100 boundary pinned.
test("orders of $100 or more get 10% off", () => {
  assert.equal(orderTotal({ subtotal: 250, items: 5 }), 225);
  assert.equal(orderTotal({ subtotal: 100, items: 1 }), 90);
  assert.equal(orderTotal({ subtotal: 99.99, items: 1 }), 99.99);
});

test("the discount applies before the coupon", () => {
  assert.equal(orderTotal({ subtotal: 100, items: 1, coupon: "SAVE5" }), 85);
});
