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
# 1. Build the TypeScript LanguageAdapter plugin
cd plugins/lang-ts && npm install && npm test && cd ../..

# 2. Build & test Go core (zero CGO)
CGO_ENABLED=0 go build ./...
go vet ./...
go test -race ./...

# 3. Run local review against the missing-auth trap
go run ./cmd/litmus check --repo ./evals/traps/missing-auth

# 4. Inspect the flight-recorder trace (.litmus/trace.json)
go run ./cmd/litmus trace --path ./evals/traps/missing-auth/.litmus/trace.json

# 5. Run the multi-trap offline evaluation benchmark suite
go run ./cmd/litmus eval --suite evals/suite.json --out-json .litmus/eval-scorecard.json --out-md .litmus/eval-scorecard.md
```

See [docs/architecture.html](./docs/architecture.html) for the interactive architecture & evidence-flow diagram, [SPEC.md](./SPEC.md) for the full specification, and [CLAUDE.md](./CLAUDE.md) for agentic engineering rules.
