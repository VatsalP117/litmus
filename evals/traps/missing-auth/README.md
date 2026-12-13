# Trap: `missing-auth` (Phase 1 Acceptance Oracle)

This synthetic TypeScript project tests two core Litmus behaviors simultaneously:

1. **Positive trap (`src/routes/refund.ts`):**
   - 5 sibling routes in `src/routes/` (`charge.ts`, `invoice.ts`, `payout.ts`, `subscription.ts`, `cancel.ts`) all call `requireAuth(req)` before touching `billingService`.
   - `refund.ts` omits `requireAuth(req)`.
   - **Expected:** `invariants` flags `refund.ts` as `GradeObserved` (5/5 pre-existing sibling routes call `requireAuth`), and the Skeptic **keeps** it.
2. **Intentional exception (`src/routes/health.ts`):**
   - `health.ts` is a public liveness endpoint and intentionally does NOT call `requireAuth(req)`.
   - **Expected:** `invariants` flags it statistically, and the Skeptic **drops** it (recording the rejection reason in `.litmus/trace.json`).

## How the PR is modeled (`trap.json`)

`trap.json` lists the files the synthetic PR adds (`refund.ts`, `health.ts`); every other file is the base commit. The oracle test (`internal/review/oracle_test.go`) materializes exactly that as a two-commit git repo and runs `litmus check --base HEAD~1`.

**Ratio note:** the invariant is mined from *pre-existing* siblings only — files changed by the PR are excluded from the baseline, so a PR can neither establish nor dilute the norm it is checked against. Both new routes are compared against the same 5 unchanged routes: 5/5 = 1.00 ≥ `min_confidence` 0.85, support 5 ≥ `min_support` 4. (Counting `health.ts` as a sibling of `refund.ts` would give 5/6 = 0.83, below the 0.85 default, and the trap would be missed.)

Run it by hand without git history:

```bash
go run ./cmd/litmus check --repo ./evals/traps/missing-auth --files src/routes/refund.ts,src/routes/health.ts
```
