# CLAUDE.md — Engineering Guide for Litmus

Read `SPEC.md` first before making architectural decisions. `SPEC.md` is the source of truth for interfaces, plugin boundaries, evidence grades, and phased milestones.

## What You Are Building
**Litmus** is an evidence-first, proof-carrying AI PR review harness written in **Go** (zero CGO) with a **TypeScript** language adapter plugin (`plugins/lang-ts`) communicating over NDJSON stdio.

## Non-Negotiable Architectural Invariants
1. **Zero CGO in Go core.** Never introduce CGO dependencies (e.g., CGO Tree-sitter bindings) into the Go binary. Keep `CGO_ENABLED=0 go build ./...` passing at all times.
2. **Deterministic evidence grading.** Never let an LLM assign `GradeProven` or `GradeObserved`. Only deterministic Go code may stamp `GradeProven` (objective execution result) or `GradeObserved` (deterministic AST/statistical check). All LLM-originated findings must be forced to `GradeInferred`.
3. **Strict plugin isolation.**
   - Analyzers return `[]core.Finding` only. They must never publish directly to GitHub or stdout.
   - All target-repo builds, merges, mutations, and fuzz runs must execute inside ephemeral `git worktree` sandboxes—never mutate the user's working tree.
   - Always scrub secrets (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GITHUB_TOKEN`, etc.) via an explicit env allowlist before spawning any target-repo subprocess.
   - Always spawn subprocesses with `Setpgid: true` and kill the full process group on timeout/cancellation.
4. **No heavy agent frameworks.** Implement our own clean, inspectable Go tool-calling loop in `internal/llm/agent.go` with prompt caching, structured JSON outputs, turn caps, and hard USD budget caps.
5. **Orthogonal plugins.** Language specifics belong in `LanguageAdapter` (`plugins/lang-*`), never hardcoded inside `internal/analyzer/*`.
6. **Observability first.** Every analyzer run, mutant result, LLM call (tokens + cost), and Skeptic rejection must be recorded in `internal/trace` (`.litmus/trace.json`).

## Common Commands
```bash
# Build & test Go core (must pass with CGO_ENABLED=0)
CGO_ENABLED=0 go build ./...
go test -race ./...

# Run local CLI (build plugins/lang-ts first; without ANTHROPIC_API_KEY the Skeptic is skipped)
go run ./cmd/litmus check --repo ./evals/traps/missing-auth --files src/routes/refund.ts,src/routes/health.ts

# TypeScript language adapter plugin
cd plugins/lang-ts && npm install && npm test
```

## Coding Conventions
- **Go:** Idiomatic standard library first; minimize third-party dependencies. Wrap errors with context (`fmt.Errorf("mutation: run worker: %w", err)`). Use `context.Context` everywhere for cancellation and timeouts. Write table-driven unit tests for every package.
- **TypeScript (`plugins/lang-ts`):** Strict TypeScript (`strict: true`), use the official `typescript` Compiler API. Communicate strictly via NDJSON on `stdin`/`stdout`; send all debug logs to `stderr`.
- **Tests before completion:** Never declare a task or phase complete until `CGO_ENABLED=0 go build ./...`, `go test -race ./...`, and the phase's acceptance oracle from `SPEC.md` pass.

## Working Through Phases
When asked to implement a phase (e.g., "Implement Phase 1"):
1. Check the phase's deliverables and acceptance oracle in `SPEC.md` Section 7.
2. Keep interfaces in `internal/core`, `internal/lang`, `internal/analyzer`, `internal/llm`, and `internal/publisher` clean and backward-compatible.
3. Build end-to-end vertical slices with unit tests + integration tests against `evals/traps/`.
4. Update `SPEC.md` only if a concrete implementation discovery requires amending a contract—and call out the change explicitly.
