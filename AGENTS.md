# AGENTS.md — Instructions for AI Coding Agents

This repository (**Litmus**) uses `SPEC.md` as the architecture specification and `CLAUDE.md` as the primary engineering guide. Read both before editing code.

## Quick Architecture Map
- `cmd/litmus/` — CLI entrypoints (`check`, `review`, `eval`, `trace`).
- `internal/core/` — Shared domain types (`Finding`, `EvidenceGrade`, `Diff`, `ReviewContext`, `ReviewReport`).
- `internal/config/` — `.litmus.yaml` loading, defaults, and budget caps.
- `internal/git/` — Unified diff parser, GitHub hunk line-mapper, ephemeral `git worktree` pool, git archaeology (`blame`/`log`).
- `internal/sandbox/` — Env-scrubbed command execution with `Setpgid` process-group timeouts and worker pools.
- `internal/lang/` — `LanguageAdapter` interface, capability enums, and NDJSON-over-stdio plugin bridge.
- `internal/llm/` — `LLMProvider` (`anthropic`, `openai_compat`), tiered model router, USD budget enforcer, custom tool-calling agent loop.
- `internal/analyzer/` — Orthogonal analyzer registry + plugins (`invariants`, `openpr`, `mutation`, `difffuzz`, `llmreview`, `aislop`).
- `internal/verifier/` — Deduplicator, Skeptic (Defense Attorney) filter, ranker, hard comment cap.
- `internal/publisher/` — `TerminalPublisher` (CLI) and `GitHubPublisher` (inline PR comments + suggestions).
- `internal/trace/` — Flight-recorder writing `.litmus/trace.json`.
- `internal/eval/` — Offline benchmark runner (`litmus eval`).
- `plugins/lang-ts/` — External TypeScript language adapter using the TypeScript Compiler API over stdio.
- `evals/` — Synthetic TypeScript trap repos and historical PR benchmark manifests.

## Hard Rules (Enforced on Every Change)
1. `CGO_ENABLED=0 go build ./...` and `go test -race ./...` must pass.
2. Only deterministic Go code assigns `GradeProven` or `GradeObserved`; all LLM findings default to `GradeInferred`.
3. Never leak API keys or tokens into subprocesses executing target repo code.
4. Never mutate the user's real working directory—all experiments run in temporary `git worktree` sandboxes.
5. Keep analyzers language-agnostic; route language specifics through `LanguageAdapter` capabilities.
6. Verify every phase against its acceptance oracle in `SPEC.md` Section 7 before finishing.
