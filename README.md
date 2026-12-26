# Litmus

**An evidence-first, proof-carrying AI PR review harness built in Go.**

Litmus pairs deterministic verification engines with an adversarial LLM Skeptic so every PR comment is backed by concrete evidence rather than static-diff guesswork:

1. **Statistical Invariant Miner (`invariants`)** — Mines sibling AST patterns (zero config) to catch deviant behavior (e.g., *9/10 billing routes call `requireAuth()`, this new route doesn't*), filtered by an LLM Skeptic for intentional exceptions.
2. **Open-PR Semantic Collision Oracle (`openpr`)** — Speculatively merges your PR with other open PRs in ephemeral worktrees to catch clean-merge type/test breakages before either PR lands.
3. **Diff-Scoped Mutation Testing (`mutation`)** — Mutates only your PR's changed executable lines and runs related tests to prove where your tests are theater—and drafts a verified test to kill each surviving mutant.
4. **Differential Fuzzing (`difffuzz`)** — Throws adversarial edge-case inputs at modified functions across `base` vs `head` to surface shrunk minimal crash/regression counterexamples.
5. **AI-Slop & Test-Gaming Detector (`aislop`)** — Catches disabled tests, weakened assertions, catch blocks that swallow errors or assertion failures, utilities re-implemented next to an existing export, and options or members the installed `.d.ts` does not declare (even behind `@ts-ignore`).
6. **`@litmus fix`** — Reply `@litmus fix` under a finding and Litmus answers with a patch it has verified by execution: no new type errors, related tests pass, and the analyzer no longer reproduces the finding.
7. **LLM Review Pass (`llmreview`)** — With an LLM key set, a bounded agent (6 turns, read-only tools: `read_file`, `find_references`, `git_blame`, `read_pkg_types`) looks for logic and edge-case bugs the deterministic engines have no oracle for. Its findings are always graded `INFERRED`, must sit on lines the PR added, and are only posted if the Skeptic fails to refute them.
8. **Adversarial Skeptic & Flight Recorder** — Enforces deterministic evidence grades (`PROVEN > OBSERVED > INFERRED`), caps noise (max 5 comments), and writes a full `.litmus/trace.json` + offline `litmus eval` scorecard.

## Quick Start
```bash
CGO_ENABLED=0 go build ./...
(cd plugins/lang-ts && npm install && npm test)   # builds the TypeScript adapter
go test -race ./...

# Review the current branch against main (set ANTHROPIC_API_KEY to enable llmreview and the Skeptic)
go run ./cmd/litmus check --repo . --base main

# Or review explicit files without git history
go run ./cmd/litmus check --repo ./evals/traps/missing-auth --files src/routes/refund.ts,src/routes/health.ts
```

Each run writes `.litmus/trace.json` (analyzer timings, every LLM call with tokens and cost, Skeptic verdicts and rejection reasons).

### Open-PR collision check (local)
Treat other local branches as open PRs: Litmus merges each into your branch in a throwaway `git worktree` and typechecks the result. A clean merge that fails to typecheck with errors neither branch has alone is reported as `PROVEN`.
```bash
go run ./cmd/litmus check --repo . --base main --head HEAD --merge-base --open-prs feature-a,feature-b
```

### Mutation testing and differential fuzzing
When you review a branch (not `--files`), two analyzers run the target repo's code in throwaway worktrees. The env is scrubbed and each run gets its own process group:
- **`mutation`** breaks your changed lines one at a time, for example `>=` → `>`, a negated condition, a deleted guard or a dropped `await`, then runs the related tests (vitest, jest or `node --test`). A mutant the tests don't catch is reported as `PROVEN`. With an LLM key, Litmus drafts a test that catches it, and attaches it only after seeing it pass on your code and fail on the mutant.
- **`difffuzz`** calls each changed exported function on base and on head with the same type-directed edge cases. If head throws, or returns `NaN`, `undefined` or an invalid date, where base returned a valid value, the input is shrunk to a minimal counterexample and reported as `PROVEN`.

Before reporting a surviving mutant in a pure exported function, Litmus runs that function on HEAD and on the mutant with the same fuzz inputs (seeded with the function's own constants). If an input tells them apart, the finding quotes it, e.g. `orderTotal({ subtotal: 100, … })` returns 90 on HEAD but 100 with the mutant. If no input does, the mutant is likely equivalent (no test could catch it) and is dropped, with the reason in the trace.

See the [`weak-tests`](./evals/traps/weak-tests) and [`edge-crash`](./evals/traps/edge-crash) traps for examples.

### AI slop and test gaming: `aislop`
`aislop` looks only at lines the PR added, compares test files with their base versions, and needs no LLM:

| Signal | Grade | Example |
| :-- | :-- | :-- |
| option, member or export the installed library types don't declare | `PROVEN` | `createClient({ timout: 5000 })`; `client.getJson()` behind `@ts-ignore` |
| test disabled | `OBSERVED` | new `it.skip`, `test.only`, `xit`, `{ skip: true }`, `t.skip()` |
| assertions weakened | `OBSERVED` | `assert.equal(x, 180)` → `assert.ok(x)`; `toEqual` → `toBeDefined` |
| catch swallows a test's assertion failures | `OBSERVED` | `try { expect(…) } catch { console.warn(…) }` |
| catch silently discards an error | `OBSERVED` | `catch { return null }`, `.catch(() => undefined)` |
| re-implemented utility | `OBSERVED` | `toSlug` structurally identical to the existing exported `slugify` |

Look-alikes stay silent: catches that rethrow, use or report the error, `try { JSON.parse(s); return true } catch { return false }` predicates, commented best-effort cleanups, and catches in tests that assert on the expected error. Where the fix is mechanical (the misspelled option TypeScript suggests, removing `.skip`), the comment carries an applicable ```` ```suggestion ````. See the [`test-gaming`](./evals/traps/test-gaming), [`ai-slop-client`](./evals/traps/ai-slop-client) and [`clean-error-handling`](./evals/traps/clean-error-handling) traps.

### On GitHub pull requests
Add a workflow to the repository you want reviewed; it calls the reusable [`litmus.yml`](./.github/workflows/litmus.yml):
```yaml
on:
  pull_request:
    types: [opened, synchronize, reopened, ready_for_review]
jobs:
  litmus:
    uses: VatsalP117/litmus/.github/workflows/litmus.yml@main
    permissions:
      contents: read
      pull-requests: write
    secrets:
      ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}  # optional: enables llmreview and the Skeptic
```
Litmus posts a single `COMMENT` review: a 10-line evidence card, inline comments on the diff (with ```` ```suggestion ```` blocks for verified patches), and everything else in the review body. Re-runs on the same commit post nothing twice. To preview without posting: `litmus review --pr 12 --dry-run` (with `GITHUB_REPOSITORY` and, for private repos, `GITHUB_TOKEN` set).

### Verified fixes: `@litmus fix`
Reply `@litmus fix` under a Litmus inline comment (or comment `@litmus fix` on the PR to get a list of finding ids, then `@litmus fix <id>`). Litmus re-reviews the PR head, takes the finding's own patch (an applicable suggestion, a verified test) or, with an LLM key, drafts one, and commits it in a throwaway worktree. It is offered only if it passes three gates:
1. **typecheck**: no type errors that head doesn't already have;
2. **tests**: the tests related to the patched files pass;
3. **re-check**: re-running the finding's analyzer on the patched commit no longer reproduces it.

A rejected draft goes back to the LLM with the reason (at most two drafts). The answer, posted in the thread, lists each gate's result and the patch as a `git apply`-able diff, or a pushed commit with `push: true`. Only owners, members and collaborators can trigger it, and fork PRs are refused. Wire it up with the reusable [`litmus-fix.yml`](./.github/workflows/litmus-fix.yml) (`issue_comment` and `pull_request_review_comment` triggers; the file's header has the snippet). Locally: `litmus fix --pr 12 --finding <id> --dry-run`.

### Measuring Litmus: `litmus eval`
`litmus eval` runs the whole pipeline on every case under [`evals/`](./evals) and scores what it would have posted:
- **Synthetic traps** in `evals/traps/`. Bug PRs Litmus must catch, and clean PRs that must get zero comments.
- **Real historical PRs** in `evals/replay/`, replayed from pinned commits of [toss/es-toolkit](https://github.com/toss/es-toolkit). For a PR that introduced a bug, the ground truth comes from the later commit that fixed it.

```bash
go run ./cmd/litmus eval --no-llm                   # whole suite; writes .litmus/eval/scorecard.{json,md}
go run ./cmd/litmus eval --kind synthetic --strict  # CI gate: every trap caught, clean PRs silent
```
The scorecard reports recall, precision, clean PRs left silent, average cost and latency, overall, per analyzer and per case, with every miss and false positive listed. With `--no-llm` every number except cost and latency is reproducible; a fingerprint in the scorecard makes that checkable. The latest baseline is in [`evals/results/`](./evals/results/scorecard.md), and [`evals/README.md`](./evals/README.md) explains how to add a case.

### Benchmark report
The current baseline ([`evals/results/scorecard.md`](./evals/results/scorecard.md)), with the LLM off, so the Skeptic did not run and every number except latency is reproducible (fingerprint `b3446b6474dab6f1`):

| Scope | Cases | Recall | Precision | Clean PRs silent | p95 latency |
| :-- | --: | --: | --: | --: | --: |
| Synthetic traps | 13 | 13 / 13 (100%) | 13 / 14 (93%) | 5 / 5 | 2.1s |
| Real es-toolkit PRs | 5 | 0 / 3 (0%) | no findings | 3 / 3 | 48.4s |

| Analyzer | Recall | Precision |
| :-- | --: | --: |
| `aislop` | 7 / 7 | 7 / 7 |
| `difffuzz` | 2 / 2 | 2 / 2 |
| `mutation` | 2 / 2 | 2 / 2 |
| `openpr` | 1 / 1 | 1 / 1 |
| `invariants` | 1 / 1 | 1 / 2 |

What these numbers say, and what they don't:
- **The one false positive** is the `/health` route in `missing-auth`: an intentional exception to the auth convention, which the Skeptic drops when an LLM key is set. It is counted here because the Skeptic was off.
- **Real PRs: silent on all three clean ones.** In Phase 4 two equivalent mutants in es-toolkit's `round()` were reported; the mutant equivalence check now drops them.
- **The real bugs are still missed.** es-toolkit #1613 made `pullAt` delete a different element than it returns for fractional negative indices. es-toolkit #1176 made `maxBy`/`minBy` skip a leading `NaN` differently. That is a change in returned value, which `difffuzz` deliberately doesn't report (most value changes are the point of a PR), and the function takes a callback the fuzzer can't synthesize.
- **The suite is small.** 18 cases measure regressions in Litmus itself, not real-world precision; the synthetic traps were written alongside the analyzers. Treat the replay rows as the honest signal, and add cases (see [`evals/README.md`](./evals/README.md)).

Reproduce with `go run ./cmd/litmus eval --no-llm` (the replays need network access once, to clone es-toolkit and install `vitest`).

See [SPEC.md](./SPEC.md) for full architecture and roadmap, and [CLAUDE.md](./CLAUDE.md) for agentic development rules.

## License
[MIT](./LICENSE)
