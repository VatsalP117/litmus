# Trap: `openpr-collision` (Phase 2 Acceptance Oracle)

Two changes that each typecheck, merge without a single text conflict, and
still break the build together.

- **Base** (`base/`): `formatPrice(cents)` in `src/money.ts`, used by `src/cart.ts`.
- **The PR under review** (`pr/`): adds multi-currency support, changing the
  signature to `formatPrice(cents, currency)` and updating every caller it can
  see (`src/cart.ts`). It typechecks.
- **Other open PRs** (`open-prs/*`, each an overlay on `base/`):

| Branch | What it does | Expected `openpr` outcome |
| --- | --- | --- |
| `invoice-export` | adds `src/invoice.ts` calling `formatPrice(total)` | **`GradeProven` collision**: clean merge, but `TS2554 Expected 2 arguments, but got 1` that neither branch has alone. Anchored on the PR's new `currency` parameter, `src/money.ts:6`. |
| `greeting` | adds an unrelated file | clean merge, typechecks: nothing |
| `rounding-fix` | edits the same lines of `src/money.ts` | text conflict: git's problem, not a semantic collision; traced only |
| `broken-alone` | adds a file that already fails typecheck on its own | merge fails, but with no **new** error: not blamed on the PR |

The oracle test (`internal/review/phase2_oracle_test.go`) materializes this as
a git repo (`main`, `pr`, one branch per open PR), runs the full pipeline, and
publishes to a fake GitHub API to check the inline comment lands on
`src/money.ts` line 6, RIGHT side.

Run it by hand:

```bash
T=$PWD/evals/traps/openpr-collision; R=$(mktemp -d); cd "$R"
git init -q -b main && cp -r "$T/base/." . && git add -A && git commit -qm base
for b in invoice-export greeting rounding-fix broken-alone; do
  git checkout -qb "$b" main && cp -r "$T/open-prs/$b/." . && git add -A && git commit -qm "$b"
done
git checkout -qb pr main && cp -r "$T/pr/." . && git add -A && git commit -qm pr
cd - && go run ./cmd/litmus check --repo "$R" --base main --head pr --merge-base \
  --open-prs invoice-export,greeting,rounding-fix,broken-alone
```
