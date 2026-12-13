import assert from "node:assert/strict";
import { test } from "node:test";
import { initials, sortName } from "../src/names";

test("initials of each word, upper-cased", () => {
  assert.equal(initials("ada lovelace"), "AL");
  assert.equal(initials("Grace"), "G");
});

test("initials skip empty words from repeated spaces", () => {
  assert.equal(initials("  grace   hopper "), "GH");
  assert.equal(initials(""), "");
});

test("sortName flips two-word names", () => {
  assert.equal(sortName(" Ada  Lovelace "), "Lovelace, Ada");
});

test("sortName leaves other names alone", () => {
  assert.equal(sortName(" Plato "), "Plato");
  assert.equal(sortName("Ludwig van Beethoven"), "Ludwig van Beethoven");
});
