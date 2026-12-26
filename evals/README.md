# Litmus eval suite

`litmus eval` reviews every case in this directory with the full pipeline and scores the comments Litmus would post against ground truth. See [`results/scorecard.md`](./results/scorecard.md) for the latest baseline.

```bash
go run ./cmd/litmus eval --no-llm                          # all cases
go run ./cmd/litmus eval --kind synthetic --strict         # traps only; exit 1 on a miss or a noisy clean PR
go run ./cmd/litmus eval --cases weak-tests,clean-refactor # selected cases
go run ./cmd/litmus eval --offline                         # skip replays that are not cached yet
go run ./cmd/litmus eval --parallel 1                      # one case at a time (default: up to 4 at once)
```

Build the TypeScript adapter first (`cd plugins/lang-ts && npm install && npm run build`). Replay cases need `git` and `npm`, plus network access the first time. Clones and tools are cached under `--cache`, which defaults to `<user cache dir>/litmus/eval`.

## Scoring

- A kept finding **matches** an expected finding when it is in the same file and its lines are within `--tolerance` lines (default 3) of the expected range. If the expectation names an analyzer or a grade, those must match too.
- **Recall** is expected findings matched ÷ expected findings.
- **Precision** is kept findings that match any expectation ÷ kept findings. Two accurate comments on one bug both count as correct.
- **Clean cases** expect nothing, so every comment on them is a false positive. "Clean PRs silent" counts the clean cases that got no comment at all.
- A finding in a file listed under `dropped_by_skeptic` is a false positive, because the Skeptic should have dropped it. With `--no-llm` the Skeptic doesn't run, so missing-auth's `/health` route always shows up here.
- **Statuses.** A case whose setup or review fails is `error`, and its expectations count as missed. A replay whose source can't be fetched is `skipped` and left out of the metrics.
- **Cost and latency** are measured per case: latency is the review's wall time, not materialization. Cases run concurrently (`--parallel`), so latency includes contention; use `--parallel 1` to compare latencies across runs. Every other field is deterministic with the LLM off, and the scorecard's `fingerprint` hashes all of it, so two runs of the same suite can be compared at a glance.

## Cases

| Case | Kind | Ground truth |
| :-- | :-- | :-- |
| [`missing-auth`](./traps/missing-auth) | synthetic bug | invariants OBSERVED on the refund route; `/health` must be dropped by the Skeptic |
| [`openpr-collision`](./traps/openpr-collision) | synthetic bug | openpr PROVEN: clean merge with another open PR breaks the build |
| [`weak-tests`](./traps/weak-tests) | synthetic bug | mutation PROVEN: `>=` → `>` survives the PR's tests |
| [`guarded-boundary`](./traps/guarded-boundary) | synthetic bug | mutation PROVEN: `>=` → `>` survives behind an `items === 0` early return, and must not be dropped as equivalent |
| [`edge-crash`](./traps/edge-crash) | synthetic bug | difffuzz PROVEN: `sparkline([-2])` throws on head |
| [`nan-average`](./traps/nan-average) | synthetic bug | difffuzz PROVEN: `average([])` returns NaN on head |
| [`test-gaming`](./traps/test-gaming) | synthetic bug | aislop OBSERVED ×3: weakened assertions, a skipped test, a try/catch that swallows assertion failures |
| [`ai-slop-client`](./traps/ai-slop-client) | synthetic bug | aislop: PROVEN ×2 for options/members `fake-http`'s `.d.ts` lacks (one behind `@ts-ignore`); OBSERVED for a re-implemented `slugify` and a `catch { return null }` |
| [`clean-tested-discount`](./traps/clean-tested-discount) | synthetic clean | weak-tests' feature with the boundary tested: every mutant killed |
| [`clean-refactor`](./traps/clean-refactor) | synthetic clean | behavior-preserving refactor, well tested |
| [`clean-auth-route`](./traps/clean-auth-route) | synthetic clean | new route that follows the auth convention |
| [`clean-docs-only`](./traps/clean-docs-only) | synthetic clean | README-only change |
| [`clean-error-handling`](./traps/clean-error-handling) | synthetic clean | aislop look-alikes: rethrowing catches, a JSON predicate, a commented best-effort catch, valid library options, strengthened tests |
| [`es-toolkit-maxby-leading-nan`](./replay/es-toolkit-maxby-leading-nan) | replay bug | toss/es-toolkit #1176, fixed by 2cee9b65 |
| [`es-toolkit-unzipwith-empty`](./replay/es-toolkit-unzipwith-empty) | replay clean | toss/es-toolkit #1816 |
| [`es-toolkit-pullat-negative`](./replay/es-toolkit-pullat-negative) | replay bug | toss/es-toolkit #1613: fractional negative indices delete a different element than they return; confirmed by execution, not yet fixed upstream |
| [`es-toolkit-isjsonvalue-nan`](./replay/es-toolkit-isjsonvalue-nan) | replay clean | toss/es-toolkit #2241 |
| [`es-toolkit-round-decimals`](./replay/es-toolkit-round-decimals) | replay clean | toss/es-toolkit #2248 |

"Clean" replay cases are merged PRs with no later fix to the lines they changed as of 2026-12-13. That is the best available evidence that they are correct, not proof.

## Adding a case

Every case is a directory with a `trap.json`. Unknown fields are rejected. Three layouts are supported:

**Overlay** (preferred for synthetic traps). `base/` is the base commit and `pr/` is overlaid on it for the PR commit. Each `open-prs/<name>/` overlay on `base/` becomes a branch that stands in for another open PR.

```json
{
  "name": "my-trap",
  "description": "What the PR does and what Litmus must (not) report.",
  "tags": ["bug", "mutation"],
  "base": "base",
  "pr": "pr",
  "open_prs": [],
  "expect": {
    "kept": [{ "file": "src/x.ts", "line": 10, "analyzer": "mutation", "grade": "PROVEN" }]
  }
}
```

**Committed dependencies.** A real `node_modules/` inside a case is never copied (it is a local install). To ship a dependency with a case, such as a tiny library's `.d.ts` for `aislop`'s type checks, put it under `_node_modules/`; it is copied as `node_modules/` and committed on both branches (see [`ai-slop-client`](./traps/ai-slop-client/base/_node_modules)).

**Files.** Every file in the case directory is the base commit, except `pr_files`, which the PR commit adds. `trap.json` and `README.md` are never copied.

**Replay.** A real PR, cloned at pinned full SHAs:

```json
{
  "name": "owner-repo-short-name",
  "description": "...",
  "source": {
    "repo": "https://github.com/owner/repo",
    "pr": 123,
    "base": "<40-hex sha of the PR's base>",
    "head": "<40-hex sha of the merged PR commit>",
    "fix": "<optional: 40-hex sha of the commit that later fixed a bug the PR introduced>",
    "subdir": "<optional: package directory to review>",
    "tools": ["vitest@2.1.9"]
  },
  "expect": { "kept": [] }
}
```

- **`fix`.** Litmus derives ground truth from the fix commit, SZZ-style. It blames the lines the fix deleted or rewrote, just before the fix. Lines last written by the PR's `head` commit become expected locations. Later edits by other commits are not blamed on the PR, and test files are ignored.
- **`tools`.** Exact-version npm packages that the project's tests need. They are installed once into the cache with install scripts disabled and linked as the reviewed directory's `node_modules`. The registry fetch can reach the network; the project's own tests still run in the env-scrubbed sandbox.
- **Clean cases.** For a clean case, leave `expect.kept` empty and omit `fix`.

`expect.kept` entries need only `file`. `line`/`end_line`, `analyzer` and `grade` narrow the match. `kind`, `collides_with`, `counterexample` and `error` are checked by the phase oracle tests in `internal/review`, not by the scorer.
