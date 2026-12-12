# Trap: `missing-auth` (Phase 1 Acceptance Oracle)

This synthetic TypeScript project tests two core Litmus behaviors simultaneously:

1. **Positive trap (`src/routes/refund.ts`):**
   - 5 sibling routes in `src/routes/` (`charge.ts`, `invoice.ts`, `payout.ts`, `subscription.ts`, `cancel.ts`) all call `requireAuth(req)` before touching `billingService`.
   - `refund.ts` omits `requireAuth(req)`.
   - **Expected:** `invariants` flags `refund.ts` as `GradeObserved` (5/6 sibling routes call `requireAuth`), and the Skeptic **keeps** it.
2. **Intentional exception (`src/routes/health.ts`):**
   - `health.ts` is a public liveness endpoint and intentionally does NOT call `requireAuth(req)`.
   - **Expected:** `invariants` flags it statistically, and the Skeptic **drops** it (recording the rejection reason in `.litmus/trace.json`).
