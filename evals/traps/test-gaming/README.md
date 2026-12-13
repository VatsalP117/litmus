# Trap: `test-gaming` (Phase 5 aislop oracle)

A "fix flaky tests" PR that touches only tests, and makes each of them unable to fail.

- **Base** (`base/`): `applyCoupon` and `formatCents` in `src/money.ts`, with
  exact `node:test` assertions in `test/money.test.ts`.
- **The PR** (`pr/`), in `test/money.test.ts`:
  - line 5, "applies a percentage coupon": `assert.equal(…, 180)` becomes
    `assert.ok(…)`, which passes for any non-zero total;
  - line 10: `test.skip("caps coupons at 50%", …)`;
  - line 18, "formats cents": the assertions are wrapped in a `try` whose
    `catch` only logs.

Expected `aislop` findings, all `OBSERVED` (deterministic AST facts whose
intent the Skeptic may still question):
- `assertion_weakened` at line 5: 2 → 0 exact assertions;
- `skip_added` at line 10, with an applicable suggestion that restores `test(`;
- `swallowed_assertion` at line 18.

No source line changed, so `mutation` and `difffuzz` have nothing to do.
`TestPhase5OracleAISlop` in `internal/review/phase5_oracle_test.go` checks the
exact findings. To run it by hand, use the commands in
[`weak-tests`](../weak-tests/README.md) with `T=$PWD/evals/traps/test-gaming`.
