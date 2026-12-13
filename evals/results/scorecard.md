# Litmus eval scorecard

Suite `evals` · Litmus 0.4.0-dev · LLM off · line tolerance ±3 · fingerprint `f93783dc1faff8e5`

Recall = expected findings caught / expected. Precision = kept findings that match ground truth / kept findings. Clean PRs must get zero comments. Cost and latency vary between runs; every other number is reproducible with the LLM off (same fingerprint).

The LLM was off, so the Skeptic did not run: findings it would cross-examine are kept unverified, and intentional exceptions it would drop count as false positives.

## Summary

| Scope | Cases | Caught / expected | Recall | Correct / findings | Precision | Clean PRs silent | Avg cost | Avg latency | p95 latency |
| :-- | --: | --: | --: | --: | --: | --: | --: | --: | --: |
| synthetic | 9 | 5 / 5 | 100% | 5 / 6 | 83% | 4 / 4 | $0.0000 | 2868ms | 10.1s |
| replay | 5 | 0 / 2 | 0% | 0 / 2 | 0% | 3 / 4 | $0.0000 | 23.0s | 57.6s |
| all | 14 | 5 / 7 | 71% | 5 / 8 | 62% | 7 / 8 | $0.0000 | 10.0s | 57.6s |

## By analyzer

| Analyzer | Caught / expected | Recall | Correct / findings | Precision |
| :-- | --: | --: | --: | --: |
| (any) | 0 / 2 | 0% | 0 / 0 | n/a |
| difffuzz | 2 / 2 | 100% | 2 / 2 | 100% |
| invariants | 1 / 1 | 100% | 1 / 2 | 50% |
| mutation | 1 / 1 | 100% | 1 / 3 | 33% |
| openpr | 1 / 1 | 100% | 1 / 1 | 100% |

`(any)` holds expectations that do not name an analyzer, such as replay ground truth derived from a later fix commit.

## Cases

| Case | Kind | Status | Caught / expected | Findings | False positives | Cost | Latency |
| :-- | :-- | :-- | --: | --: | --: | --: | --: |
| clean-auth-route (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 488ms |
| clean-docs-only (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 453ms |
| clean-refactor (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 3942ms |
| clean-tested-discount (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 2574ms |
| edge-crash | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 10.1s |
| missing-auth | synthetic | ok | 1 / 1 | 2 | 1 | $0.0000 | 386ms |
| nan-average | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 2258ms |
| openpr-collision | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 3381ms |
| weak-tests | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 2229ms |
| es-toolkit-isjsonvalue-nan (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 6863ms |
| es-toolkit-maxby-leading-nan | replay | ok | 0 / 2 | 0 | 0 | $0.0000 | 57.6s |
| es-toolkit-pullat-negative (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 11.6s |
| es-toolkit-round-decimals (clean) | replay | ok | 0 / 0 | 2 | 2 | $0.0000 | 32.7s |
| es-toolkit-unzipwith-empty (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 6001ms |

## Misses, false positives and errors

### missing-auth

- false positive: `src/routes/health.ts:4` invariants OBSERVED — handleHealth does not call requireAuth() unlike 5/5 sibling functions (the Skeptic should have dropped this (intentional exception))

### es-toolkit-maxby-leading-nan

- source: https://github.com/toss/es-toolkit PR #1176 (`b97684bff79a..6a22f4dd3cfb`)
- missed: `src/array/maxBy.ts:73` (any analyzer)
- missed: `src/array/minBy.ts:73` (any analyzer)

### es-toolkit-round-decimals

- source: https://github.com/toss/es-toolkit PR #2248 (`c6e9b7c5f44d..3fa33c95a942`)
- false positive: `src/math/round.ts:26` mutation PROVEN — Tests still pass when remove guard `if (precision <= 0) …` on line 26 (clean case: no finding expected)
- false positive: `src/math/round.ts:31` mutation PROVEN — Tests still pass when `>=` → `>` on line 31 (clean case: no finding expected)
