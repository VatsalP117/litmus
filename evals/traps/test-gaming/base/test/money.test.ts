import assert from "node:assert/strict";
import { test } from "node:test";
import { applyCoupon, formatCents } from "../src/money";

test("applies a percentage coupon", () => {
  assert.equal(applyCoupon(200, 10), 180);
  assert.equal(applyCoupon(99.99, 0), 99.99);
});

test("caps coupons at 50%", () => {
  assert.equal(applyCoupon(100, 80), 50);
});

test("formats cents", () => {
  assert.equal(formatCents(1999), "$19.99");
  assert.equal(formatCents(-5), "-$0.05");
});
