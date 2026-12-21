package mutation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// Analyzer implements Priority 3: Diff-Scoped AST Mutation Testing.
// Mutates strictly added/modified executable lines, runs tests inside a bounded
// ephemeral git worktree pool with env-scrubbed Setpgid sandboxing, and stamps
// core.GradeProven for every mutant that survives the test suite.
type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (a *Analyzer) Name() string { return "mutation" }

func (a *Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapMutate, lang.CapTest}
}

func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if !rc.Config.Analyzers.Mutation.Enabled || rc.Worktrees == nil {
		return nil, nil
	}
	start := time.Now()

	headRef := rc.HeadRef
	if headRef == "" {
		headRef = "HEAD"
	}

	// Collect changed executable source files + changed line numbers.
	type changedTarget struct {
		path  string
		lines []int
	}
	var targets []changedTarget
	var changedPaths []string
	for _, fd := range rc.Diffs {
		if fd.IsDeleted || !isCodeFile(fd.Path) || isTestFile(fd.Path) {
			continue
		}
		lines := git.ChangedAddedLines(fd)
		if len(lines) == 0 {
			continue
		}
		norm := filepath.ToSlash(fd.Path)
		targets = append(targets, changedTarget{path: norm, lines: lines})
		changedPaths = append(changedPaths, norm)
	}
	if len(targets) == 0 {
		return nil, nil
	}

	// 1. Run baseline tests on a clean HEAD worktree first.
	baseWT, err := rc.Worktrees.Acquire(ctx, "mut-baseline", headRef)
	if err != nil {
		return nil, fmt.Errorf("mutation: acquire baseline worktree: %w", err)
	}
	if !hasTests(baseWT.Path) {
		_ = baseWT.Release()
		if rc.Trace != nil {
			rc.Trace.Record("analyzer", a.Name(), "skipped mutation testing: no test suite detected", time.Since(start), nil)
		}
		return nil, nil
	}

	baseRes, err := rc.Lang.RunTests(ctx, baseWT.Path, changedPaths)
	if err != nil || !baseRes.Passed {
		_ = baseWT.Release()
		reason := "baseline tests failed on HEAD"
		if err != nil {
			reason = err.Error()
		}
		if rc.Trace != nil {
			rc.Trace.Record("analyzer", a.Name(), "skipped mutation testing: "+reason, time.Since(start), map[string]any{
				"passed": baseRes != nil && baseRes.Passed,
			})
		}
		return nil, nil
	}

	// 2. Request AST mutants strictly on changed lines, capped at max_mutants.
	maxMutants := rc.Config.Analyzers.Mutation.MaxMutants
	if maxMutants <= 0 {
		maxMutants = 15
	}
	var mutants []lang.Mutant
	for _, tgt := range targets {
		remaining := maxMutants - len(mutants)
		if remaining <= 0 {
			break
		}
		absPath := filepath.Join(baseWT.Path, filepath.FromSlash(tgt.path))
		ms, mErr := rc.Lang.Mutate(ctx, lang.MutateRequest{
			File:         absPath,
			ChangedLines: tgt.lines,
			MaxMutants:   remaining,
		})
		if mErr != nil {
			continue
		}
		for _, m := range ms {
			m.File = tgt.path
			mutants = append(mutants, m)
		}
	}
	_ = baseWT.Release()

	if len(mutants) == 0 {
		if rc.Trace != nil {
			rc.Trace.Record("analyzer", a.Name(), "no executable mutants generated on changed lines", time.Since(start), nil)
		}
		return nil, nil
	}

	// 3. Evaluate mutants in a bounded ephemeral worktree worker pool (default 2 workers).
	workers := rc.Config.Review.MaxWorkers
	if workers <= 0 {
		workers = 2
	}
	if workers > len(mutants) {
		workers = len(mutants)
	}
	timeoutSec := rc.Config.Analyzers.Mutation.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	perMutantTimeout := time.Duration(timeoutSec) * time.Second

	jobs := make(chan lang.Mutant, len(mutants))
	for _, m := range mutants {
		jobs <- m
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		survived []lang.Mutant
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			wt, wtErr := rc.Worktrees.Acquire(ctx, fmt.Sprintf("mut-w%d", workerID), headRef)
			if wtErr != nil {
				return
			}
			defer wt.Release()

			for m := range jobs {
				if ctx.Err() != nil {
					return
				}
				targetPath := filepath.Join(wt.Path, filepath.FromSlash(m.File))
				origBytes, readErr := os.ReadFile(targetPath)
				if readErr != nil {
					continue
				}
				if writeErr := os.WriteFile(targetPath, []byte(m.PatchedSrc), 0o644); writeErr != nil {
					continue
				}

				mCtx, cancel := context.WithTimeout(ctx, perMutantTimeout)
				mStart := time.Now()
				res, runErr := rc.Lang.RunTests(mCtx, wt.Path, []string{m.File})
				mDur := time.Since(mStart)
				cancel()

				// Restore original source immediately for next mutant in this worker worktree.
				_ = os.WriteFile(targetPath, origBytes, 0o644)

				if rc.Stats != nil {
					rc.Stats.MutantsTested.Add(1)
				}

				didSurvive := runErr == nil && res != nil && res.Passed
				if rc.Trace != nil {
					status := "killed"
					if didSurvive {
						status = "survived"
					}
					rc.Trace.Record("analyzer", a.Name(), "mutant "+status, mDur, map[string]any{
						"mutant_id":   m.ID,
						"file":        m.File,
						"line":        m.Line,
						"kind":        m.Kind,
						"original":    m.Original,
						"replacement": m.Replacement,
						"status":      status,
					})
				}

				if didSurvive {
					if rc.Stats != nil {
						rc.Stats.MutantsSurvived.Add(1)
					}
					mu.Lock()
					survived = append(survived, m)
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()

	// 4. Convert surviving mutants into GradeProven findings (optionally with verified killing test).
	findings := make([]core.Finding, 0, len(survived))
	for i, m := range survived {
		sev := core.SeverityMedium
		if m.Kind == "delete_guard" || m.Kind == "flip_comparison" {
			sev = core.SeverityHigh
		}
		proof := fmt.Sprintf("Mutant %s (`%s` -> `%s` on %s:%d) survived full test suite (exit 0)",
			m.Kind, m.Original, m.Replacement, m.File, m.Line)

		suggestion := ""
		if rc.LLM != nil {
			if testCode, ok := a.generateAndVerifyKillingTest(ctx, rc, headRef, m); ok {
				suggestion = testCode
			}
		}

		findings = append(findings, core.Finding{
			ID:         fmt.Sprintf("mut-%d", i+1),
			Analyzer:   a.Name(),
			Grade:      core.GradeProven, // Execution-verified surviving mutant
			Severity:   sev,
			File:       m.File,
			StartLine:  m.Line,
			EndLine:    m.Line,
			Title:      fmt.Sprintf("Surviving mutant (%s): tests do not cover `%s`", m.Kind, m.Original),
			Body:       fmt.Sprintf("%s. Mutating line %d in `%s` still passes the existing test suite, proving missing branch/boundary test coverage.", m.Description, m.Line, m.File),
			Proof:      proof,
			Suggestion: suggestion,
			Confidence: 1.0,
		})
	}

	if rc.Trace != nil {
		rc.Trace.Record("analyzer", a.Name(), "completed diff-scoped mutation testing", time.Since(start), map[string]any{
			"mutants_total":    len(mutants),
			"mutants_survived": len(survived),
			"workers":          workers,
		})
	}
	return findings, nil
}

// generateAndVerifyKillingTest asks the strong LLM for a minimal Node/TS unit test that kills
// mutant m, then objectively verifies in an ephemeral worktree that the test PASSES on HEAD
// and FAILS on the mutated code before attaching it as a Suggestion.
func (a *Analyzer) generateAndVerifyKillingTest(ctx context.Context, rc *analyzer.ReviewContext, headRef string, m lang.Mutant) (string, bool) {
	origBytes, err := os.ReadFile(filepath.Join(rc.RepoRoot, filepath.FromSlash(m.File)))
	if err != nil {
		return "", false
	}

	prompt := fmt.Sprintf(
		"Write a minimal, self-contained Node ESM test snippet (using `node:assert/strict`) that imports from `./%s` and fails when line %d is mutated from `%s` to `%s`, but passes on the original code.\nReturn ONLY raw TypeScript/JavaScript code with no markdown fences.\n\nOriginal file (`%s`):\n%s",
		m.File, m.Line, m.Original, m.Replacement, m.File, string(origBytes),
	)
	resp, err := rc.LLM.Complete(ctx, llm.CompletionRequest{
		Tier:        llm.TierStrong,
		System:      "You write minimal, deterministic unit tests that kill surviving mutants. Output only runnable ESM TypeScript code.",
		Messages:    []llm.Message{{Role: "user", Content: prompt}},
		MaxTokens:   600,
		CacheSystem: true,
	})
	if err != nil {
		if errors.Is(err, llm.ErrBudgetExceeded) {
			return "", false
		}
		return "", false
	}
	code := stripCodeFences(resp.Content)
	if strings.TrimSpace(code) == "" {
		return "", false
	}

	// Verify generated test in an isolated worktree: MUST pass on HEAD and MUST fail on mutant!
	wt, err := rc.Worktrees.Acquire(ctx, "mut-verify-test", headRef)
	if err != nil {
		return "", false
	}
	defer wt.Release()

	headExec, err := rc.Lang.ExecSnippet(ctx, wt.Path, code)
	if err != nil || headExec.ExitCode != 0 {
		return "", false
	}

	targetPath := filepath.Join(wt.Path, filepath.FromSlash(m.File))
	if err := os.WriteFile(targetPath, []byte(m.PatchedSrc), 0o644); err != nil {
		return "", false
	}
	mutExec, err := rc.Lang.ExecSnippet(ctx, wt.Path, code)
	if err != nil || mutExec.ExitCode == 0 {
		return "", false
	}
	return "```ts\n" + code + "\n```", true
}

func stripCodeFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
	}
	return strings.TrimSpace(s)
}

func isCodeFile(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".ts" || ext == ".tsx" || ext == ".js" || ext == ".jsx" || ext == ".mts" || ext == ".mjs"
}

func isTestFile(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	return strings.HasSuffix(base, ".d.ts") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.")
}

func hasTests(dir string) bool {
	if raw, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		if strings.Contains(string(raw), `"test"`) {
			return true
		}
	}
	found := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == "node_modules" || n == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if isTestFile(path) {
			found = true
		}
		return nil
	})
	return found
}
