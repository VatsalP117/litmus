# Trap: `ai-slop-client` (Phase 5 aislop and `@litmus fix` oracle)

A plausible-looking new API module with the usual generated-code mistakes.

- **Base** (`base/`): `src/lib/strings.ts` exports `slugify`; `src/api/users.ts`
  uses the `fake-http` client correctly. `fake-http` ships with the case as
  `_node_modules/fake-http` (a `.d.ts` only), which the eval materializer
  copies to `node_modules/`.
- **The PR** (`pr/`) adds `src/api/posts.ts`:
  - line 3: `createClient({ …, timout: 5_000 })`. `ClientOptions` has
    `timeout`, so the typo is silently ignored at runtime;
  - line 11: `toSlug`, a renamed copy of `slugify`;
  - line 19: `client.getJson(…)`, a method the client does not have, hidden
    behind a `// @ts-ignore` on line 18;
  - line 21: `catch { return null; }`: every failure becomes "post not found".

Expected `aislop` findings:

| Line | Kind | Grade | Suggestion |
| --: | :-- | :-- | :-- |
| 3 | `unknown_api` | PROVEN | applicable: `timout` → `timeout` (TypeScript's "Did you mean") |
| 11 | `reinvented_utility` | OBSERVED | `import { slugify } from "../lib/strings.js";` |
| 19 | `unknown_api` | PROVEN | — (the message notes the `@ts-ignore`) |
| 21 | `swallowed_error` | OBSERVED | — |

`TestPhase5OracleFix` (`cmd/litmus/fix_test.go`) replies `@litmus fix` under
the line 3 finding. Litmus applies the suggestion in a worktree and verifies
it: no new type errors, no related tests failing, `aislop` no longer reporting
it. It then pushes the commit to the PR branch and answers in the thread.
