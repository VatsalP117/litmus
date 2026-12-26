# Litmus eval scorecard

Suite `evals` · Litmus 0.5.0-dev · LLM off · line tolerance ±3 · fingerprint `b3446b6474dab6f1`

Recall = expected findings caught / expected. Precision = kept findings that match ground truth / kept findings. Clean PRs must get zero comments. Cost and latency vary between runs; every other number is reproducible with the LLM off (same fingerprint).

The LLM was off, so the Skeptic did not run: findings it would cross-examine are kept unverified, and intentional exceptions it would drop count as false positives.

## Summary

| Scope | Cases | Caught / expected | Recall | Correct / findings | Precision | Clean PRs silent | Avg cost | Avg latency | p95 latency |
| :-- | --: | --: | --: | --: | --: | --: | --: | --: | --: |
| synthetic | 13 | 13 / 13 | 100% | 13 / 14 | 93% | 5 / 5 | $0.0000 | 916ms | 2114ms |
| replay | 5 | 0 / 3 | 0% | 0 / 0 | n/a | 3 / 3 | $0.0000 | 21.5s | 48.4s |
| all | 18 | 13 / 16 | 81% | 13 / 14 | 93% | 8 / 8 | $0.0000 | 6627ms | 48.4s |

## By analyzer

| Analyzer | Caught / expected | Recall | Correct / findings | Precision |
| :-- | --: | --: | --: | --: |
| (any) | 0 / 3 | 0% | 0 / 0 | n/a |
| aislop | 7 / 7 | 100% | 7 / 7 | 100% |
| difffuzz | 2 / 2 | 100% | 2 / 2 | 100% |
| invariants | 1 / 1 | 100% | 1 / 2 | 50% |
| mutation | 2 / 2 | 100% | 2 / 2 | 100% |
| openpr | 1 / 1 | 100% | 1 / 1 | 100% |

`(any)` holds expectations that do not name an analyzer, such as replay ground truth derived from a later fix commit.

## Cases

| Case | Kind | Status | Caught / expected | Findings | False positives | Cost | Latency |
| :-- | :-- | :-- | --: | --: | --: | --: | --: |
| ai-slop-client | synthetic | ok | 4 / 4 | 4 | 0 | $0.0000 | 627ms |
| clean-auth-route (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 599ms |
| clean-docs-only (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 404ms |
| clean-error-handling (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 774ms |
| clean-refactor (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 986ms |
| clean-tested-discount (clean) | synthetic | ok | 0 / 0 | 0 | 0 | $0.0000 | 883ms |
| edge-crash | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 1542ms |
| guarded-boundary | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 2114ms |
| missing-auth | synthetic | ok | 1 / 1 | 2 | 1 | $0.0000 | 580ms |
| nan-average | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 743ms |
| openpr-collision | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 1264ms |
| test-gaming | synthetic | ok | 3 / 3 | 3 | 0 | $0.0000 | 420ms |
| weak-tests | synthetic | ok | 1 / 1 | 1 | 0 | $0.0000 | 977ms |
| es-toolkit-isjsonvalue-nan (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 5325ms |
| es-toolkit-maxby-leading-nan | replay | ok | 0 / 2 | 0 | 0 | $0.0000 | 48.4s |
| es-toolkit-pullat-negative | replay | ok | 0 / 1 | 0 | 0 | $0.0000 | 12.4s |
| es-toolkit-round-decimals (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 36.5s |
| es-toolkit-unzipwith-empty (clean) | replay | ok | 0 / 0 | 0 | 0 | $0.0000 | 4786ms |

## Misses, false positives and errors

### missing-auth

- false positive: `src/routes/health.ts:4` invariants OBSERVED — handleHealth does not call requireAuth() unlike 5/5 sibling functions (the Skeptic should have dropped this (intentional exception))

### es-toolkit-maxby-leading-nan

- source: https://github.com/toss/es-toolkit PR #1176 (`b97684bff79a..6a22f4dd3cfb`)
- missed: `src/array/maxBy.ts:73` (any analyzer)
- missed: `src/array/minBy.ts:73` (any analyzer)

### es-toolkit-pullat-negative

- source: https://github.com/toss/es-toolkit PR #1613 (`658bc937f967..6d18625796a9`)
- missed: `src/array/pullAt.ts:21` (any analyzer)
