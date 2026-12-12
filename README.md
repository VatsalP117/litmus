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

See [SPEC.md](./SPEC.md) for full architecture and roadmap, and [CLAUDE.md](./CLAUDE.md) for agentic development rules.
