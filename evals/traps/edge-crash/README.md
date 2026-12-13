# Trap: `edge-crash` (Phase 3 difffuzz oracle)

A refactor that looks equivalent but crashes on input the old code handled.

- **Base** (`base/`): `sparkline(values)` in `src/chart.ts` maps each value
  to one of eight bars, clamping out-of-range values.
- **The PR** (`pr/`): rewrites `sparkline` to draw `value + 1` blocks with
  `"█".repeat(...)`. `repeat` throws `RangeError` on a negative count, so any
  value `<= -2` now crashes. The PR also refactors `mean` with no behavior
  change, which must **not** be reported.

Expected `difffuzz` outcome: one `GradeProven` finding at `src/chart.ts:5`.
The first input that fails is a long array of boundary numbers. It shrinks to
the minimal counterexample `sparkline([-2])`: base returns `"▁"`, while head
throws `RangeError: Invalid count value: -1`.

The oracle test is `TestPhase3OracleShrunkCrash` in
`internal/review/phase3_oracle_test.go`. Run it by hand the same way as
`weak-tests`, replacing `weak-tests` with `edge-crash` in `T`.
