import assert from "node:assert/strict";
import { test } from "node:test";
import { orderTotal } from "../src/pricing";

test("a mid-size order costs its subtotal", () => {
  assert.equal(orderTotal({ subtotal: 60, items: 2 }), 60);
});

test("big orders get 10% off", () => {
  assert.equal(orderTotal({ subtotal: 250, items: 5 }), 225);
});

test("SAVE5 takes five dollars off", () => {
  assert.equal(orderTotal({ subtotal: 60, items: 2, coupon: "SAVE5" }), 55);
});

test("SAVE5 needs more than a five dollar order", () => {
  assert.equal(orderTotal({ subtotal: 5, items: 1, coupon: "SAVE5" }), 11);
});

test("small orders pay shipping", () => {
  assert.equal(orderTotal({ subtotal: 20, items: 1 }), 26);
});

test("shipping is free from $50", () => {
  assert.equal(orderTotal({ subtotal: 50, items: 1 }), 50);
});

test("pickup has no shipping", () => {
  assert.equal(orderTotal({ subtotal: 20, items: 1, pickup: true }), 20);
});

test("gift wrap costs four dollars", () => {
  assert.equal(orderTotal({ subtotal: 60, items: 2, giftWrap: true }), 64);
});

test("members get 5% off", () => {
  assert.equal(orderTotal({ subtotal: 60, items: 2, member: true }), 57);
});

test("customers can round up for charity", () => {
  assert.equal(orderTotal({ subtotal: 60.4, items: 2, roundUp: true }), 61);
});
