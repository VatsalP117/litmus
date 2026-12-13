# Trap: `weak-tests` (Phase 3 mutation oracle)

A PR whose new test passes but would also pass if the new code were wrong.

- **Base** (`base/`): `orderTotal(order)` in `src/pricing.ts`, with
  `node:test` tests in `test/pricing.test.ts`.
- **The PR** (`pr/`): adds a 10% bulk discount, `if (total >= 100)` on line 10.
  Its new test only checks a $250 order, so nothing pins the boundary.

Expected `mutation` outcome: flipping `>=` to `>` on line 10 **survives**: the
related tests still pass. This gives a `GradeProven` finding at
`src/pricing.ts:10` (kind `flip_comparison`). With an LLM configured, the
attached `Suggestion` is a killing test (e.g. asserting `orderTotal({subtotal:
100, items: 1}) === 90`) that Litmus has run and seen pass on `HEAD` and fail
on the mutant. An unverified test is never attached.

The oracle tests (`TestPhase3OracleSurvivingMutant` and
`TestPhase3UnverifiedKillingTestIsNotAttached` in
`internal/review/phase3_oracle_test.go`) build this as a git repo (`main`,
`pr`) and use a scripted model in place of the LLM.

Run it by hand (build `plugins/lang-ts` first):

```bash
T=$PWD/evals/traps/weak-tests; R=$(mktemp -d); cd "$R"
git init -q -b main && cp -r "$T/base/." . && git add -A && git commit -qm base
git checkout -qb pr && cp -r "$T/pr/." . && git add -A && git commit -qm pr
cd - && go run ./cmd/litmus check --repo "$R" --base main --head pr
```
