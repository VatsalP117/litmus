# Litmus — Specification & System Architecture

> **An evidence-first, proof-carrying AI PR review harness built in Go.**
> Instead of asking an LLM to eyeball static diffs and guess bugs, Litmus pairs deterministic verification engines (AST invariant mining, speculative open-PR merges, diff-scoped mutation testing, and `base`-vs-`head` differential fuzzing) with an adversarial LLM Skeptic—so every PR comment carries concrete evidence.

---

## 1. Core Harness Engineering Principles

1. **Deterministic Evidence Grading (Never Trust LLM Self-Grading)**
   - The LLM is **never** allowed to mark its own findings `PROVEN` or `OBSERVED`.
   - Only deterministic Go code stamps `GradeProven` (after an objective execution result: surviving mutant, `tsc`/test failure on clean merge, differential fuzz crash) or `GradeObserved` (deterministic AST frequency outlier).
   - Any finding originating from an LLM is automatically forced to `GradeInferred` and must survive the Skeptic (Defense Attorney) pass before it can be published.
2. **Two-Axis Orthogonal Plugin Architecture (No N×M Explosion)**
   - **Axis 1 — `LanguageAdapter`:** Encapsulates how Litmus talks to a language (detect, symbols/AST, typecheck, tests, mutants, snippet execution). Adding Python, Go, or Rust later means adding **one** language adapter—zero changes to analyzers.
   - **Axis 2 — `Analyzer`:** Encapsulates a review method (`invariants`, `openpr`, `mutation`, `difffuzz`, `llmreview`, `aislop`, or future research ideas). Written once against `ReviewContext` and `LanguageAdapter` capabilities.
3. **Strict Plugin Boundaries**
   - Plugins **CAN**: read diff/context, call `LanguageAdapter` capabilities, run inside throwaway `git worktree` sandboxes, invoke the core `LLMClient` (subject to budget), emit `[]Finding`, log trace events.
   - Plugins **CANNOT**: post directly to GitHub, modify the user's real working directory or git branch, access API secrets (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GITHUB_TOKEN`) inside target repo subprocesses, or bypass timeouts/budgets.
4. **Zero CGO in Go Core**
   - The Go binary compiles cleanly with `CGO_ENABLED=0` for fast, single-binary distribution locally and in GitHub Actions.
   - Language-specific AST/compiler intelligence lives in lightweight JSON-over-stdio plugins (e.g., `plugins/lang-ts` uses the real TypeScript Compiler API).
5. **Full Observability & Empirical Evals**
   - Every run writes `.litmus/trace.json` recording plugin timings, mutants tested/survived, LLM prompts/tool calls/tokens/cost, and **every finding rejected by the Skeptic (with reason)**.
   - `litmus eval` replays the harness against synthetic ground-truth trap repos and historical PRs to track recall, precision, latency, and cost.

---

## 2. System Architecture

```text
               ┌────────────────────────────────────────────┐
               │  Triggers: Local CLI (`litmus check`)      │
               │            GitHub Action (`litmus review`) │
               └─────────────────────┬──────────────────────┘
                                     ▼
               ┌────────────────────────────────────────────┐
               │  Core Workspace & Context Compiler (Go)    │
               │  • Unified diff + GitHub hunk line-mapper  │
               │  • Git worktree pool (base / head / PRs)   │
               │  • Env-scrubbed sandbox runner (Setpgid)   │
               │  • LanguageAdapter (stdio bridge: lang-ts) │
               │  • Git archaeology (blame / log)           │
               └─────────────────────┬──────────────────────┘
                                     ▼
   ┌──────────────────────────────────────────────────────────────────┐
   │               Analyzer Registry (Parallel via errgroup)          │
   │  [1. invariants] [2. openpr] [3. mutation] [4. difffuzz]         │
   │  [5. llmreview]  [6. aislop (Phase 5)]  [external stdio plugins] │
   └─────────────────────────────────┬────────────────────────────────┘
                                     ▼
               ┌────────────────────────────────────────────┐
               │  Verification, Skeptic & Ranker Gate (Go)  │
               │  • Deduplicate by (file, line-range)       │
               │  • GradeProven  → keep + format/test-gen   │
               │  • GradeObserved → Skeptic intent check    │
               │  • GradeInferred → Skeptic cross-exam      │
               │  • Hard comment cap (default: 5)           │
               └─────────────────────┬──────────────────────┘
                                     ▼
               ┌────────────────────────────────────────────┐
               │  Publishers & Observability                │
               │  • TerminalPublisher (rich CLI / Markdown) │
               │  • GitHubPublisher (inline + suggestions)  │
               │  • Flight Recorder (.litmus/trace.json)    │
               │  • Offline Eval Runner (`litmus eval`)     │
               └────────────────────────────────────────────┘
```

---

## 3. Core Contracts & Data Model

### 3.1 Evidence Grades & Findings (`internal/core/types.go`)
- `GradeInferred` (1): LLM hypothesis. Lowest priority; must survive Skeptic pass.
- `GradeObserved` (2): Deterministic static/statistical anomaly (e.g., `9/10` sibling routes call `requireAuth()`). Skeptic checks whether the exception is intentional.
- `GradeProven` (3): Deterministically verified via execution (surviving mutant, `tsc`/test failure on clean open-PR merge, differential fuzz crash). Never deleted by the Skeptic.

### 3.2 LanguageAdapter Capabilities (`internal/lang/adapter.go`)
Capabilities are declared explicitly so analyzers gracefully skip if a language adapter doesn't support a feature yet:
- `CapDetect` — identify project root, package manager, test runner, tsconfig.
- `CapSymbols` — AST symbols, changed function bodies/signatures, callers, sibling call-pattern fingerprints.
- `CapTypecheck` — fast compile/type check (`tsc --noEmit`).
  - *(Amended in Phase 2)* `CheckResult` gains optional structured `diagnostics` (`file`, `line`, `column`, `code`, `message`, `related[]` locations; paths relative to the checked worktree). `plugins/lang-ts` implements it in-process with the TypeScript Compiler API against the worktree's own `tsconfig.json` (never one found by walking up), so no target-repo code or scripts run.
- `CapTest` — run related tests (`vitest run --related`, `jest --findRelatedTests`).
- `CapMutate` — generate syntactically valid AST mutants scoped strictly to changed lines.
- `CapExecSnippet` — run a temporary generated test/fuzz file inside a worktree and capture structured stdout/stderr/exit code.
- *(Amended in Phase 3)* **Plugin plans, core executes.** `CapTest` and `CapExecSnippet` are implemented as two plan methods, `test_plan` (`{command[], test_files[], runner}`) and `exec_plan` (`{file, command[]}`); the plugin never spawns target-repo code itself. The Go bridge runs every plan through the sandbox runner (§5) in the worktree, with `CI=true NODE_ENV=test`. `test_plan` picks vitest (`related --run`) or jest (`--findRelatedTests`) when installed in the worktree, else `node --test` with TAP output over test files reaching the changed files through relative imports. An empty `command` means "no related tests" (reported as passed with no `test_files`). Snippet files must be worktree-local (`filepath.IsLocal`) and are deleted after the run. TypeScript sources run under Node through a loader shipped with the plugin (`--import dist/register.js`), which transpiles with the plugin's own `typescript` so target repos need no build step.
- *(Amended in Phase 3)* `CapMutate` takes `repo_root` (the worktree) plus `file` and `changed_lines`, and returns mutants with the full `patched_src`. `plugins/lang-ts` operators, in priority order: `delete_guard` (an `if` that always exits, with no `else`), `negate_condition`, `flip_comparison` (`>`↔`>=`, `<`↔`<=`, `==`↔`!=`), `swap_logical` (`&&`↔`||`), `invert_bool`, `drop_await`. Logging calls, test files and `.d.ts` are skipped; every mutant must parse.
- *(Amended in Phase 3)* New `CapFuzz` (Go: `lang.Fuzzer`), two methods: `fuzz_seeds` reads a function's declared parameter types and returns `{params[], inputs[][]}`. The inputs are deterministic, type-directed edge cases: numeric boundaries, `NaN`, `±Infinity`, `-0`, `""`, Unicode/RTL, empty and singleton arrays, invalid and leap-year dates, union and literal members, object fields, and `undefined` for optional params. Each param is varied in turn, then seeded random combinations fill the rest. `fuzz_harness` returns an ES module that imports the function by absolute URL, calls it once per input (async results time out after 2s), and prints one `LITMUS_FUZZ {"i","ok","value"|"error":{name,message},"display"}` line per input, or `{"fatal"}`. Values use **tagged JSON**: plain JSON plus `{"$litmus":"NaN"|"Infinity"|"-Infinity"|"-0"|"undefined"}`, `{"$litmus":"date","iso":…|"invalid"}` and `{"$litmus":"bigint","value":…}`. Outputs may also carry `function`, `symbol`, `cycle`, `error`, `map` and `set` tags. `plugins/lang-ts` capabilities are now `detect, symbols, typecheck, test, mutate, exec_snippet, fuzz`.

- *(Amended in Phase 5)* New `CapSlop` (Go: `lang.SlopScanner`), method `slop_scan`: `{repo_root, files: [{path, changed_lines[], base_src?}]}` → `{signals[], stats}`. A signal is `{kind, file, line, end_line, symbol?, message, evidence, related?, fix?: {start_line, end_line, replacement}}`; kinds are listed under `aislop` (§4). Signals are facts, not findings: the plugin never assigns a grade or severity. `fuzz_seeds` number pools now start with `0`, then the numeric constants in the function's body (with `**`/`*` of literals folded) and each constant's ±1 neighbours, then the fixed edge cases. `plugins/lang-ts` capabilities are now `detect, symbols, typecheck, test, mutate, exec_snippet, fuzz, slop`.
- *(Amended in Phase 5)* `core.Finding` gains `suggestion_file`: when set, `suggestion` is the full content of a new file at that path (relative to the reviewed dir), e.g. a verified killing test. Publishers render it as a suggested file, not a patch.

### 3.3 External Plugin Wire Protocol (NDJSON over stdio)
Used by `plugins/lang-ts` and any future external language or analyzer plugin:
- One JSON object per line on `stdin` → one JSON object per line on `stdout`.
- Request: `{"id":"1","method":"symbols","params":{...}}`
- Response: `{"id":"1","ok":true,"result":{...}}` or `{"id":"1","ok":false,"error":"..."}`
- `stderr` is forwarded to the Litmus debug/trace log, never parsed as protocol frames.
- *(Amended in Phase 1)* Handshake: the first request is `capabilities` → `{"name", "capabilities": [...]}`; adapters declare only what they implement (`plugins/lang-ts` currently: `detect`, `symbols`, `typecheck`). The plugin process runs in its own process group with a scrubbed env.

---

## 4. Analyzer Plugin Specifications (Priority Order)

### Priority 1: `invariants` — Statistical Deviant-Behavior Miner (Zero-Config Rules)
- **Requires:** `[CapSymbols]`
- **How it works:**
  1. For each changed file, identify sibling files in the same directory/layer (e.g., `src/routes/*.ts`, `src/services/*.ts`).
  2. Ask `LanguageAdapter.Symbols` for normalized AST call/guard/option patterns per exported handler/function:
     - Guards/middleware called before mutating/returning (e.g., `requireAuth`, `requireVerifiedEmail`, `validateBody`).
     - Required option keys passed to common helpers (e.g., `httpClient.get(url, { timeout })`).
     - Resource cleanup pairs (`acquire` → `release` inside `finally`).
  3. Pure Go statistical check: flag any pattern present in `>= min_support` siblings (default `4`) with `>= min_confidence` frequency (default `0.85`) that is missing from the PR's new/modified function.
     - *(Amended in Phase 1)* The sibling baseline contains **pre-existing exported functions only**: every file changed by the PR is excluded, so a PR cannot dilute (or establish) the invariant it is checked against. Guards are calls made by top-level statements before a function's first `return`/`throw`; a guard deviation subsumes the plain-call deviation for the same name.
  4. Stamp **`GradeObserved`** with exact ratio proof (`9/10 sibling routes in src/routes/billing/`).
  5. Pass to Skeptic LLM to drop legitimate intentional exceptions (e.g., `/health` or `/webhooks/public` skipping user auth).

### Priority 2: `openpr` — Open-PR Semantic Collision Oracle
- **Requires:** `[CapTypecheck]` (optional: `[CapTest]`)
- **How it works:**
  1. Fetch up to `max_open_prs` (default `8`) active open PRs (prioritizing PRs touching overlapping directories/packages).
  2. For each candidate PR, check out an ephemeral worktree of current `HEAD` and run `git merge --no-commit --no-ff <other-pr-sha>`.
  3. If git reports a plain text conflict, record as low-priority merge conflict info (or skip per config).
  4. If git merges **cleanly** (zero text conflict), run `Typecheck` (`tsc --noEmit`) and affected `RunTests` inside the scrubbed sandbox.
  5. If either fails → stamp **`GradeProven`**: *"Clean git merge with open PR #X, but fails typecheck/tests."*
  6. Optional fast LLM check on overlapping exported types/constants when both PRs touch shared contracts (stamped `GradeInferred`).
- *(Amended in Phase 2)* Attribution is three-way: Litmus typechecks `HEAD`, the other PR's head **alone**, and the clean merge. `GradeProven` requires errors in the merge that neither side has on its own, compared as `(file, code, message)` multisets so line shifts don't matter (adapters without structured diagnostics: both sides pass alone and the merge fails). A PR already broken on its own, a PR already contained in `HEAD`, and text conflicts produce **no finding** (each outcome is traced). The finding is anchored on a location this PR added—the error site or a related location such as the declaration a broken call points to—else in a file it changed, else the first error site. `CapTest` is not used yet (it arrives with the Phase 3 sandbox runner). Open PRs come from an `analyzer.PRSource`: the GitHub API in `litmus review` (filtered to the same base branch, heads fetched lazily into the object store with no local refs written) or local refs via `litmus check --open-prs a,b`. `analyzers.openpr.timeout_sec` (default `120`) bounds each typecheck.

### Priority 3: `mutation` — Diff-Scoped Mutation Testing
- **Requires:** `[CapMutate, CapTest]`
- **How it works:**
  1. First run baseline `RunTests` on `HEAD` worktree; if baseline tests already fail, skip mutation testing cleanly and record why in trace.
  2. Request AST mutants **strictly on added/modified executable lines** (prioritize guards, conditionals, comparisons `>`/`>=`, boolean negations, dropped `await`, early returns; skip logs/comments/types).
  3. Cap at `max_mutants` (default `15`), execute in a bounded worktree worker pool (`max_workers: 2`, `timeout_sec: 30` per mutant).
  4. Any mutant where tests **still pass** (`exit_code == 0`) → stamp **`GradeProven`**.
  5. Ask strong LLM to draft a minimal missing unit test that kills the mutant; optionally verify the generated test fails on the mutant and passes on `HEAD` before attaching it as a `Suggestion`.
- *(Amended in Phase 3)* Semantics as implemented (`internal/analyzer/mutation`):
  - The baseline runs once on a `HEAD` worktree with `4 × timeout_sec`. With no related test files, mutation is skipped and traced: "tests still pass" proves nothing when no test exercises the file.
  - Mutants are spread round-robin across changed files. Each pool worker owns one worktree and writes the mutant in, then restores the original afterwards.
  - A mutant **survives** only if the run exits 0, does not time out, and ran at least one test file. Timeouts count as killed.
  - Generated killing tests are **always** verified, not optionally. Each is written next to an existing related test as `litmus-kill-<id>.test.ts`, and must run and pass on `HEAD` and fail, without timing out, on the mutant. Only then is it attached as the `Suggestion`. Rejections are traced.
  - Config additions: `analyzers.mutation.generate_tests` (default `true`) and `analyzers.mutation.max_test_suggestions` (default `3`).
- *(Amended in Phase 5)* **Equivalent-mutant check** (`analyzers.mutation.equivalence_check`, default `true`). Before reporting, each survivor's enclosing top-level function is fuzzed on HEAD and on the mutant with the same `fuzz_seeds` inputs (`max(inputs_per_fn, 300)`; *raised from 30*), in one worktree. Seeds use the function's own number and string constants, change one value at a time, then vary object properties together, so a guard on one property cannot hide the rest. Only exported functions in modules without I/O (`pure_hint`) are run.
  - If an input's outcome differs (return value or thrown error; `-0` counts as `0`), the finding is kept and quotes the shortest such call ("`f(x)` returns 90 on HEAD but returns 100 with the mutant").
  - If at least 8 inputs ran on both sides and none differs, the mutant is dropped as likely equivalent: no test could kill it. The verdict is traced, and the dropped mutants are subtracted from `mutants_survived`.
  - Otherwise (not pure, not exported, harness failure) the finding is kept unchanged.
  - Verified killing tests are now attached with `suggestion_file` set.

### Priority 4: `difffuzz` — `base` vs `head` Differential Fuzzing
- **Requires:** `[CapSymbols, CapExecSnippet]`
- **How it works:**
  1. Select up to `max_functions` (default `5`) modified exported pure/low-side-effect functions (skipping functions importing DB/HTTP/FS unless isolated).
  2. Read exact TS parameter types; ask fast LLM to generate `inputs_per_fn` (default `30`) adversarial edge-case inputs (`""`, `0`, `-1`, `NaN`, `Infinity`, empty arrays, Unicode/RTL, DST/leap-year dates, boundary ints).
  3. Run the identical input batch against both `base` worktree and `head` worktree via `ExecSnippet`.
  4. Compare return values and thrown errors. Any new crash/throw or unintended divergence → shrink to minimal failing input → stamp **`GradeProven`**.
- *(Amended in Phase 3)* As implemented (`internal/analyzer/difffuzz`, also requires `CapFuzz`):
  - `base` is `merge-base(base_ref, HEAD)`. Only modified files are considered; new, deleted and renamed files are skipped. Targets must exist on `base` with the same name.
  - Inputs are the adapter's `fuzz_seeds`, plus up to 10 fast-LLM inputs when a model is configured. LLM inputs are treated as data; every grade still comes from execution.
  - Only two outcomes are **reported**: `head` throws where `base` returned (`crash`, high severity), or `head` returns an invalid value (`NaN`, `undefined`, invalid `Date`) where `base` returned a valid one (`invalid`, medium). Plain value divergences are often the point of the PR, so they are traced, not reported. Hangs and harness timeouts are not attributed.
  - Shrinking is greedy, at most 24 rounds of 48 candidates, preferring shorter encodings and then smaller magnitudes. The finding body shows the shrunk call (e.g. `sparkline([-2])`), the original input, and both outcomes.
  - Config addition: `analyzers.difffuzz.timeout_sec` (default `30`) per harness run.

### Always-On Core: `llmreview` + `verifier` (Skeptic / Defense Attorney)
- `llmreview` runs a custom Go tool-calling loop (max `6` turns) with read-only tools: `read_file`, `find_references`, `git_blame`, `read_pkg_types` (reads installed `.d.ts` from `node_modules`). All output is forced to **`GradeInferred`**.
- *(Amended after Phase 5)* `llmreview` implementation (`internal/analyzer/llmreview`):
  - Runs only when an LLM provider is configured (it is skipped under `--no-llm` and without credentials) and `analyzers.llmreview.enabled` (default `true`); `analyzers.llmreview.max_tool_turns` (default `6`) caps the loop. It needs no adapter capability, so it also runs when the language adapter is unavailable. Strong tier, static prompt-cached system prompt.
  - Input: the diff with new-file line numbers (lockfiles, generated/vendored paths and deleted files skipped; at most 60 KiB, the rest named as omitted). Output contract: `{"findings":[{file,start_line,end_line,severity,title,body,evidence[],confidence}]}`.
  - Tools: `read_file` (shared with the Skeptic), `find_references` (whole-word identifier search, `node_modules` excluded), `git_blame` (at the head revision, at most 200 lines, path confined to the repo), `read_pkg_types` (only `.d.ts` files under `node_modules/<pkg>` or `node_modules/@types/<pkg>`, entry resolved from `types`/`typings`). Nothing writes to disk or runs target-repo code.
  - Deterministic validation of the answer: the file must be a reviewed file, the range (at most 60 lines) must include a line the PR added, title and body are required, confidence must be in `[0.6, 1]`, one finding per start line, at most 5 per review ranked by severity then confidence; unknown severities become `medium`. The grade is stamped `GradeInferred` in Go, whatever the model says, and `review.Run` rejects any non-deterministic analyzer emitting `PROVEN`/`OBSERVED`. Discarded proposals are traced with their reason. IDs are `llmreview:<file>:<start_line>` so re-runs do not re-post. No suggestion blocks are produced; `@litmus fix` can draft a verified patch.
- `verifier` deduplicates findings by `(file, line-range)`, sends `GradeObserved` & `GradeInferred` findings to the **Skeptic** (whose explicit goal is to refute false positives using repo tools), ranks `GradeProven > GradeObserved > GradeInferred` then by severity/confidence, and enforces `max_comments` (default `5`).
- *(Amended in Phase 2)* GitHub publishing (`litmus review`, `internal/publisher/github.go`): the diff is computed against `merge-base(base, head)` with 3 context lines, exactly as GitHub renders the PR, and `internal/git.LineMap` maps findings onto it. One review is posted with event `COMMENT` (Litmus never approves or requests changes) using the `line`/`side: RIGHT` API: a finding becomes a single-line comment on the first diff line of its range, or a multi-line ```` ```suggestion ```` block only when `Finding.ReplacesLines` is set and the range lies wholly inside one hunk. Findings that touch no diff line go to the review body. The body starts with an evidence summary card of at most 10 lines. Every comment carries a hidden fingerprint of its finding ID and the body a per-commit marker, so re-runs post nothing twice; if GitHub rejects an inline placement (HTTP 422) the review is re-posted with all findings in the body. `--dry-run` prints the review JSON instead.
- *(Amended in Phase 1)* Skeptic contract: it returns only `{"verdict":"keep"|"drop","reason","evidence"}` and can never change a grade. Its tools (`read_file`, `list_dir`, `grep`) are in-process, read-only and confined to the repo root (symlink escapes refused). Failure policy: if the Skeptic cannot run (no credentials, budget exhausted, error, unparsable answer), `GradeObserved` findings are **kept and marked unverified** (the deterministic evidence stands) while `GradeInferred` findings are **dropped** (fail closed). Every drop is recorded in `.litmus/trace.json` with its reason.

### `@litmus fix` — Verified Fix Handler *(Amended in Phase 5)*
- **Trigger.** `litmus fix` reads an `issue_comment` or `pull_request_review_comment` event. It acts only on newly created comments with a line starting `@litmus fix` (optionally followed by a 16-hex finding fingerprint) whose author association is `OWNER`, `MEMBER` or `COLLABORATOR`. Bots and Litmus's own comments are ignored, and other authors get a refusal. PRs from forks are refused unless `--allow-forks`, and are never pushed to.
- **Which finding.** The fingerprint is taken from the comment, else from the replied-to comment's `<!-- litmus:finding … -->` marker. With neither, Litmus replies with the current findings and their ids. The PR head is re-reviewed (`review.Run`), and the finding is looked up among the **raw** findings by fingerprint; if it no longer reproduces, Litmus says so.
- **Candidates** (`internal/fixer`), in order:
  1. the finding's own patch: `suggestion_file`, or `suggestion` with `replaces_lines` applied to head;
  2. then, with an LLM configured, up to `2` strong-tier drafts.
  - A draft is JSON `{summary, files[{path, content}]}` limited to 1–3 files: the finding's file or test files. It is rejected for unclean paths, paths under `node_modules`/`.git`/`.github`/`.litmus`, `.litmus.yaml`, or added `@ts-ignore`/`@ts-nocheck`/`eslint-disable`. Drafts share the `llm.max_cost_usd` budget, and each later draft is told why the previous one was rejected.
- **Verification.** Each candidate is committed (fixed identity, hooks off, no ref written) on top of head in an ephemeral worktree and must pass, in order:
  1. **typecheck**: `openpr.NewErrors(patched, head, head)` is empty, i.e. no type error that head lacks;
  2. **tests**: the adapter's tests related to the patched files pass (none related is allowed);
  3. **re-check**: `review.Run` on the patched commit with only the finding's analyzer and no LLM produces no raw finding that `Reproduces` it (same analyzer and the same ID, or the same file and title). An `openpr` finding needs the PR source.
  - INFERRED findings skip gate 3 (they cannot be re-derived by execution), and the reply says so.
- **Output.** The answer goes in the comment's thread (review comments) or on the PR (issue comments). It lists each gate's result, the LLM cost, and the patch as a repo-root `git diff` ready for `git apply`. With `--push`, the verified commit is pushed as a fast-forward of the PR branch; a branch that moved since the review rejects the push, and the diff is posted instead.
  - The GitHub token reaches `git push` only through `GIT_CONFIG_*` environment variables, after all target-repo code has run. It never appears in argv, git config files, logs or target subprocesses.
  - The reusable `.github/workflows/litmus-fix.yml` checks out with `persist-credentials: false` and fetches `refs/pull/N/head` with a one-off auth header, so PR code run during verification cannot read the token from `.git/config`.
- Inline comments for findings with a patch, and all PROVEN findings, end with a hint: "Reply `@litmus fix` to get a verified patch."

### Phase 5 Bonus: `aislop` — AI-Slop & Test-Gaming Detector
- Flags weakened assertions / added `.skip` / over-broad `catch` blocks / reinvented repo utilities / hallucinated library flags checked against installed `.d.ts`.
- *(Amended in Phase 5)* As implemented (`internal/analyzer/aislop`, requires `[CapSlop]`, `analyzers.aislop.enabled` now defaults to `true`). The Go analyzer sends each changed file's added lines, and its base-side source from `merge-base(base, head)` (none for new files and `check --files`). It maps signals to findings with a fixed table; unknown kinds are dropped, so a plugin cannot add a finding class or choose a grade. No LLM is used.

  | Signal | Grade · severity | Rule (only lines the change added count) |
  | :-- | :-- | :-- |
  | `unknown_api` | PROVEN · high | TS2353/2561 (object-literal option), TS2339/2551 (member), TS2305/2724/2694 (export) on an added line of a non-test file, where the contextual/receiver type or the module is declared in a `.d.ts` under `node_modules`. `@ts-ignore`/`@ts-expect-error` comments the change added are blanked before checking, and the message says so. The program uses the repo's own `tsconfig.json` (or strict defaults); nothing is executed. |
  | `skip_added` | OBSERVED · high | In test files: `describe/it/test/suite/context` with `.skip`, `.only`, `.skipIf`, `.runIf`; `xit`/`xdescribe`/`xtest`/`fit`/`fdescribe`; `{skip|only|todo}` options; `t.skip()`/`this.skip()` in a test body. Counted per (marker, test title) against the base file, so pre-existing skips are ignored. |
  | `swallowed_assertion` | OBSERVED · high | A new `catch` in a test file whose `try` block asserts and whose handler neither asserts nor throws. |
  | `assertion_weakened` | OBSERVED · medium | A test present on both sides (same describe path and title) whose body changed and whose count of exact assertions dropped without the total growing. Exact: `toBe`, `toEqual`, `toStrictEqual`, `toMatchObject`, `toThrow(arg)`, `toHaveBeenCalledWith`, numeric comparisons and similar, and `assert.equal`/`deepEqual`/`strictEqual`/`match`/`throws(fn, x)`. Weak: `toBeDefined`, `toBeTruthy`, any `.not`, `assert.ok`/`assert(x)` and similar. |
  | `swallowed_error` | OBSERVED · medium | A new `catch`, or a `.catch(fn)` handler, that neither throws, nor uses the error, nor calls anything but `console`/`logger`, and returns a constant or nothing. Exempt: handlers containing a comment (a documented intentional ignore) and handlers returning `true`/`false` (the `isValidJSON` predicate idiom). |
  | `reinvented_utility` | OBSERVED · low | A function the change added in full, structurally identical to an exported function elsewhere in the repo. "Identical" means the same alpha-normalized AST (parameters and locals renamed by first use, types ignored, literals and property names kept), with at least 20 nodes. Up to 3000 non-test files are indexed; files changed by the PR are excluded, so moved code does not count. |

- Finding IDs are `aislop:<kind>:<file>:<symbol>` (the test title or function name), or `…:<symbol>@<line>` for catches and `unknown_api`. A signal's `fix` becomes an applicable `suggestion` (`replaces_lines`) only when it covers exactly the finding's lines. Fixes exist for removing `.skip`/`.only`/the `x` prefix, and for renaming to TypeScript's "Did you mean" candidate. For `reinvented_utility`, the import of the existing function is suggested.

---

## 5. Sandbox & Security Model

1. **Environment Scrubbing:** Every repo command (`tsc`, `vitest`, `jest`, `node`, fuzz scripts) is launched with an explicit minimal env allowlist (`PATH`, `HOME`, `TMPDIR`, `CI=true`, `NODE_ENV=test`). `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GITHUB_TOKEN`, and all other host secrets are **stripped**.
2. **Process-Group Cleanup:** All child processes use `SysProcAttr{Setpgid: true}` so timeouts kill the entire process tree (`-pid`) with zero zombie Node processes.
3. **Worktree Isolation:** All experiments (`base`, `head`, open-PR merges, mutants) run in ephemeral `git worktree` directories under OS temp dir, symlinking `node_modules` read-only where safe, and cleaned up via `defer` + `git worktree prune`.
   - *(Amended in Phase 2)* `internal/git.Pool` bounds live worktrees to `review.max_workers`. Worktree git commands run with hooks disabled (`core.hooksPath=/dev/null`), `GIT_LFS_SKIP_SMUDGE=1`, no system config, a scrubbed env and their own process group. `node_modules` (of the reviewed dir and the repo root) is shared by symlink—not enforced read-only; only in-process type checking reads it in Phase 2—and the symlink is unlinked before a worktree is removed so cleanup can never reach the real directory.
   - *(Amended in Phase 3)* The sandbox runner (`internal/sandbox`) caps captured stdout/stderr at 4 MiB each (`Truncated` is set when hit) and uses `WaitDelay` so an orphaned grandchild holding a pipe cannot hang a run. It kills the process group on timeout and again after the leader exits. A timeout returns exit code `-1` with no error; cancellation returns an error. Phase 3 runs target tests and fuzz harnesses in worktrees whose `node_modules` is still a symlink to the real directory, so a test that writes into `node_modules` (e.g. a cache) writes into the user's copy. Making that copy-on-write or read-only remains open.
4. **Budget Guardrails:** Hard `max_cost_usd` per run (default `0.25`) enforced inside the `LLMProvider` wrapper; once reached, remaining LLM calls short-circuit gracefully while deterministic `GradeProven` findings still publish.
   - *(Amended in Phase 1)* The cap is enforced by **reservation**: before each call the wrapper reserves a worst-case cost (all input at the cache-write rate + full `max_tokens` of output) and refuses the call if it would cross the cap, so actual spend can never exceed `max_cost_usd`. Models without a known price are billed at a deliberately pessimistic rate.

---

## 6. LLM Provider & Model Routing

- **`LLMProvider` interface (`internal/llm/provider.go`):**
  - `anthropic.go`: Native Anthropic Messages API with `cache_control` prompt caching + tool use.
  - `openai_compat.go`: Standard `/v1/chat/completions` client supporting OpenAI, OpenRouter, Gemini OpenAI-compat endpoint, and local Ollama via configurable `base_url`.
- *(Amended in Phase 1)* Config additions: `llm.api_key_env` (env var holding the key; keys are never read from YAML), `llm.base_url` now applies to either provider, `review.skeptic_max_turns` (default `6`). Unknown YAML keys are rejected.
- *(Amended)* `llm.headers`: optional map of extra non-secret HTTP headers sent with every provider call; credential/protocol headers (`Authorization`, `X-Api-Key`, `Anthropic-Version`, ...) are refused. When `base_url` is on `opencode.ai`, a random per-run `x-opencode-session` header is added unless configured (the OpenCode Go gateway rejects requests without one). `litmus eval --config FILE` applies one config to every case.
- *(Amended)* `llm.max_output_tokens` (default `0`): raises every LLM call's output-token limit to at least this value; calls that ask for more keep their own limit. Hidden reasoning counts against the limit, so reasoning models need ~16000. The budget's worst-case reservation uses the raised limit. A response that stops at the limit without a tool call now fails with `ErrOutputTruncated` instead of a JSON parse error, so the Skeptic's fail-closed policy records the real cause.
- *(Amended)* `litmus eval --baseline` scores a plain-LLM reviewer (one call, same strong model and rendered diff as `llmreview`, no tools/analyzers/Skeptic, capped at `review.max_comments`) on file/line location only, as a comparison point for the harness. The Skeptic may also name a stronger-evidence finding on overlapping lines in `duplicate_of`; the finding is then dropped by policy if that one survives.
- **Tiered Routing:**
  - `fast_model`: fuzz seed generation, triage summary, deduplication helpers.
  - `strong_model`: Skeptic cross-examination, `llmreview` deep pass, verified test/fix suggestions.
- *(Amended in Phase 3)* The LLM provider and budget are set up **before** analyzers run, so `mutation` (killing tests, strong tier) and `difffuzz` (seed inputs, fast tier) share the run's single `max_cost_usd` cap with the Skeptic. Without a key, both analyzers still run deterministically.

---

## 7. Phased Implementation Roadmap & Acceptance Oracles

| Phase | Deliverables | Automated "Done" Oracle |
| :--- | :--- | :--- |
| **Phase 1** | Core Go CLI (`litmus check`), `.litmus.yaml`, `Anthropic` + `OpenAI-compat` providers, custom tool-calling agent loop, `.litmus/trace.json`, `plugins/lang-ts` (TS Compiler API over stdio), `invariants` analyzer, `verifier` Skeptic + ranker, `TerminalPublisher`. | Running `litmus check` on `evals/traps/missing-auth` catches the missing `requireAuth()` on the new billing route (`GradeObserved`), **drops** the `/health` route via Skeptic, and writes a valid `.litmus/trace.json`. |
| **Phase 2** | GitHub diff hunk line-mapper, `GitHubPublisher` (inline comments, ```` ```suggestion ```` blocks, 10-line evidence summary card), reusable `.github/workflows/litmus.yml`, Worktree Pool, `openpr` collision analyzer. | Unit tests verify exact GitHub hunk line offsets; `openpr` catches a clean-merge TypeScript break in a two-branch synthetic trap repo (`GradeProven`). |
| **Phase 3** | Env-scrubbed sandbox runner (`Setpgid`), TS AST mutator on changed lines, `mutation` analyzer (bounded 2-worker pool + verified missing-test generator), `difffuzz` analyzer (`base` vs `head` edge-case fuzzer). | Synthetic trap PR with weak tests triggers a `GradeProven` surviving-mutant finding with a verified killing test; trap PR with an edge-case crash triggers a `GradeProven` shrunk counterexample. |
| **Phase 4** | Offline Eval Harness (`litmus eval`), full synthetic trap suite (including clean PRs requiring 0 comments) + real historical TS PR replay scorecard (Recall, Precision, Avg Cost, Latency). | `litmus eval` runs end-to-end and outputs a reproducible JSON + Markdown scorecard. |
| **Phase 5** | `aislop` analyzer, `@litmus fix` GitHub comment handler, polish & README benchmark report. | End-to-end verification on real PRs + updated eval scorecard. |

*(Amended in Phase 4)* Eval harness contract (`internal/evalcase`, `internal/eval`, `litmus eval`):
- **Cases.** A case is a directory with a `trap.json` (unknown fields rejected), in one of three layouts:
  - `pr_files`: the case directory is the base commit plus these files.
  - overlay: `base/` + `pr/` + `open-prs/<name>/`.
  - replay: `source.repo` at pinned 40-hex `base`/`head` SHAs.
  - Every case is materialized as a fresh git repo, with branch `main` = base, branch `pr` = head (checked out), and one branch per open PR. Synthetic commits use a fixed identity and date, so their SHAs are stable.
  - Replay sources are bare-cloned once into a cache. `--offline` never fetches, and an unavailable replay is `skipped`, not failed. Each case is reviewed with `review.Run` (`--merge-base`, `main`…`pr`) and a per-case trace.
- **Replay ground truth.** It is listed explicitly, or derived from `source.fix`, SZZ-style. The fix commit's deleted or rewritten lines in non-test files the PR touched are blamed at `fix^`. Lines last written by `head` become expected ranges, numbered as at `head` and merged when closer than 3 lines.
- **Replay tools.** `source.tools` lists exact-version npm packages, such as the project's test runner. They are installed into the cache with `npm install --ignore-scripts` and symlinked as the reviewed dir's `node_modules`. The install runs through the sandbox runner with the default allowlist plus proxy, CA and npm-config variables only, never API keys or tokens.
- **Scoring.**
  - A kept finding matches an expectation when it is in the same file, its lines are within `tolerance` (default 3) of the expected range, and its analyzer and grade match when the expectation names them.
  - Each expectation is satisfied by at most one finding, the nearest. A finding is correct if it matches any expectation.
  - Recall = matched expectations ÷ expectations. Precision = correct findings ÷ kept findings. Cases with no expectations are "clean" and must receive zero comments.
  - Findings in `dropped_by_skeptic` files count as false positives. A case that errors keeps its expectations as misses.
- **Scorecard.** `scorecard.json` (schema `litmus.eval/v1`) and `scorecard.md` hold:
  - summaries for `synthetic`, `replay` and `all`;
  - per-analyzer and per-case results, listing each miss and false positive;
  - average cost, and average, p50 and p95 latency (review wall time).
  - Cases are ordered synthetic first, then by name. Temp paths are scrubbed from messages.
  - A `fingerprint` (SHA-256 over every field except cost, latency and trace paths) identifies a result. With the LLM off, two runs of the same suite produce the same fingerprint, which the Phase 4 oracle test checks.
  - `--strict` exits 1 if any synthetic bug is missed, any clean synthetic case gets a comment, or any case errors.

*(Amended in Phase 5)* Phase 5 as delivered:
- **Oracles.** `TestPhase5OracleAISlop` (the `test-gaming`, `ai-slop-client` and `clean-error-handling` traps: exact IDs, grades, lines and applicable suggestions; silence on the clean trap). `TestPhase5OracleFix` (an `@litmus fix` reply under the PROVEN `timout` finding against a fake GitHub API: the fix is verified by all three gates, pushed as a fast-forward of the PR branch to a bare remote, and answered in the thread without leaking the token). `internal/fixer` tests include an LLM draft rejected by the tests gate, then a corrected draft accepted by the mutation re-check.
- **Eval.** The suite has 17 cases: 12 synthetic and 5 replays. The committed scorecard (`evals/results/`) is the baseline the README's benchmark report quotes.
- **Committed dependencies.** A case may ship committed dependencies under `_node_modules/`, copied as `node_modules/`. A real `node_modules/` (a local install) is never copied.
- **Review options.** `review.Options.OnlyAnalyzers` restricts a run to the named enabled analyzers, and `review.Result.Raw` exposes findings before the Skeptic, dedupe and cap.
