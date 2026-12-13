# Litmus eval scorecard

Suite `evals` · Litmus 0.5.0-dev · LLM off · line tolerance ±3 · fingerprint `b3da7f4ade43adfa`

Recall = expected findings caught / expected. Precision = kept findings that match ground truth / kept findings. Clean PRs must get zero comments. Cost and latency vary between runs; every other number is reproducible with the LLM off (same fingerprint).

The LLM was off, so the Skeptic did not run: findings it would cross-examine are kept unverified, and intentional exceptions it would drop count as false positives.

## Summary

| Scope | Cases | Caught / expected | Recall | Correct / findings | Precision | Clean PRs silent | Avg cost | Avg latency | p95 latency |
| :-- | --: | --: | --: | --: | --: | --: | --: | --: | --: |
| synthetic | 12 | 12 / 12 | 100% | 12 / 13 | 92% | 5 / 5 | $0.0000 | 2440ms | 9547ms |
| replay | 5 | 0 / 2 | 0% | 0 / 0 | n/a | 4 / 4 | $0.0000 | 23.6s | 57.7s |
| all | 17 | 12 / 14 | 86% | 12 / 13 | 92% | 9 / 9 | $0.0000 | 8658ms | 57.7s |

## By analyzer

| Analyzer | Caught / expected | Recall | Correct / findings | Precision |
| :-- | --: | --: | --: | --: |
| (any) | 0 / 2 | 0% | 0 / 0 | n/a |
| aislop | 7 / 7 | 100% | 7 / 7 | 100% |
| difffuzz | 2 / 2 | 100% | 2 / 2 | 100% |
| invariants | 1 / 1 | 100% | 1 / 2 | 50% |
| mutation | 1 / 1 | 100% | 1 / 1 | 100% |
| openpr | 1 / 1 | 100% | 1 / 1 | 100% |

`(any)` holds expectations that do not name an analyzer, such as replay ground truth derived from a later fix commit.

## Cases

| Case | Kind | Status | Caught / expected | Findings | False positives | Cost | Latency |
| :-- | :-- | :-- | --: | --: | --: | --: | --: |
| ai-slop-client | synthetic | ok | 4 / 4 | 4 | 0 | $0.0000 | 825ms |
| clean-auth-route (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 754ms |
| clean-docs-only (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 369ms |
| clean-error-handling (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 1307ms |
| clean-refactor (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 3372ms |
| clean-tested-discount (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 2393ms |
| edge-crash | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 9547ms |
| missing-auth | synthetic | ok | 1 / 1 | 2 | 1 | $0.0000 | 789ms |
| nan-average | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 2260ms |
| openpr-collision | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 3388ms |
| test-gaming | synthetic | ok | 3 / 3 | 3 | 0 | $0.0000 | 868ms |
| weak-tests | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 3414ms |
| es-toolkit-isjsonvalue-nan (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 6960ms |
| es-toolkit-maxby-leading-nan | replay | ok | 0 / 2 | 0 | 0 | $0.0000 | 57.7s |
| es-toolkit-pullat-negative (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 12.3s |
| es-toolkit-round-decimals (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 33.9s |
| es-toolkit-unzipwith-empty (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 7021ms |

## Misses, false positives and errors

### missing-auth

- false positive: `src/routes/health.ts:4` invariants OBSERVED — handleHealth does not call requireAuth() unlike 5/5 sibling functions (the Skeptic should have dropped this (intentional exception))

### es-toolkit-maxby-leading-nan

- source: https://github.com/toss/es-toolkit PR #1176 (`b97684bff79a..6a22f4dd3cfb`)
- missed: `src/array/maxBy.ts:73` (any analyzer)
- missed: `src/array/minBy.ts:73` (any analyzer)
