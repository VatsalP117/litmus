# Litmus

**An evidence-first, proof-carrying AI PR review harness built in Go.**

Litmus pairs deterministic verification engines with an adversarial LLM Skeptic so every PR comment is backed by concrete evidence rather than static-diff guesswork:

1. **Statistical Invariant Miner (`invariants`)** — Mines sibling AST patterns (zero config) to catch deviant behavior (e.g., *9/10 billing routes call `requireAuth()`, this new route doesn't*), filtered by an LLM Skeptic for intentional exceptions.
2. **Open-PR Semantic Collision Oracle (`openpr`)** — Speculatively merges your PR with other open PRs in ephemeral worktrees to catch clean-merge type/test breakages before either PR lands.
3. **Diff-Scoped Mutation Testing (`mutation`)** — Mutates only your PR's changed executable lines and runs related tests to prove where your tests are theater—and drafts a verified test to kill each surviving mutant.
4. **Differential Fuzzing (`difffuzz`)** — Throws adversarial edge-case inputs at modified functions across `base` vs `head` to surface shrunk minimal crash/regression counterexamples.
5. **Adversarial Skeptic & Flight Recorder** — Enforces deterministic evidence grades (`PROVEN > OBSERVED > INFERRED`), caps noise (max 5 comments), and writes a full `.litmus/trace.json` + offline `litmus eval` scorecard.

## Quick Start
```bash
CGO_ENABLED=0 go build ./...
(cd plugins/lang-ts && npm install && npm test)   # builds the TypeScript adapter
go test -race ./...

# Review the current branch against main (set ANTHROPIC_API_KEY to enable the Skeptic)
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

See the [`weak-tests`](./evals/traps/weak-tests) and [`edge-crash`](./evals/traps/edge-crash) traps for examples.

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
      ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}  # optional: enables the Skeptic
```
Litmus posts a single `COMMENT` review: a 10-line evidence card, inline comments on the diff (with ```` ```suggestion ```` blocks for verified patches), and everything else in the review body. Re-runs on the same commit post nothing twice. To preview without posting: `litmus review --pr 12 --dry-run` (with `GITHUB_REPOSITORY` and, for private repos, `GITHUB_TOKEN` set).

### Measuring Litmus: `litmus eval`
`litmus eval` runs the whole pipeline on every case under [`evals/`](./evals) and scores what it would have posted:
- **Synthetic traps** in `evals/traps/`. Bug PRs Litmus must catch, and clean PRs that must get zero comments.
- **Real historical PRs** in `evals/replay/`, replayed from pinned commits of [toss/es-toolkit](https://github.com/toss/es-toolkit). For a PR that introduced a bug, the ground truth comes from the later commit that fixed it.

```bash
go run ./cmd/litmus eval --no-llm                   # whole suite; writes .litmus/eval/scorecard.{json,md}
go run ./cmd/litmus eval --kind synthetic --strict  # CI gate: every trap caught, clean PRs silent
```
The scorecard reports recall, precision, clean PRs left silent, average cost and latency, overall, per analyzer and per case, with every miss and false positive listed. With `--no-llm` every number except cost and latency is reproducible; a fingerprint in the scorecard makes that checkable. The latest baseline is in [`evals/results/`](./evals/results/scorecard.md), and [`evals/README.md`](./evals/README.md) explains how to add a case.

See [SPEC.md](./SPEC.md) for full architecture and roadmap, and [CLAUDE.md](./CLAUDE.md) for agentic development rules.
