// Package mutation implements Diff-Scoped Mutation Testing (SPEC 4, Priority
// 3): it mutates only lines the change added, runs the related tests against
// each mutant in a bounded pool of ephemeral worktrees, and reports mutants
// the tests fail to kill. A surviving mutant is an execution result, so it is
// GradeProven. Optionally the strong model drafts a test that kills it; the
// test is attached only after it is verified to pass on HEAD and fail on the
// mutant.
//
// Language-agnostic: mutants and test runs come from the LanguageAdapter.
package mutation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
)

const Name = "mutation"

type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string { return Name }
func (*Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapMutate, lang.CapTest}
}

// Result is the outcome of running the related tests against one mutant.
type Result struct {
	Mutant   lang.Mutant
	Survived bool
	Tests    *lang.TestResult
	Duration time.Duration
	Err      error
	// Example is an input on which the mutant behaves differently from HEAD.
	Example *Divergence
}

// Run implements analyzer.Analyzer.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	cfg := rc.Config.Analyzers.Mutation
	if rc.Worktrees == nil || cfg.MaxMutants == 0 {
		record(rc, "skipped", 0, map[string]any{"reason": "no worktree pool (not reviewing git history) or max_mutants is 0"})
		return nil, nil
	}
	head, err := git.RevParse(ctx, rc.RepoRoot, rc.HeadRef)
	if err != nil {
		return nil, fmt.Errorf("mutation: %w", err)
	}
	added := map[string][]int{}
	var files []string
	for _, d := range rc.Diffs {
		if d.IsDeleted {
			continue
		}
		if lines := git.AddedLines(d); len(lines) > 0 {
			added[d.Path] = lines
			files = append(files, d.Path)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second

	// 1. Baseline: the related tests must pass on HEAD, or a surviving
	// mutant proves nothing.
	wt, err := rc.Worktrees.Acquire(ctx, head)
	if err != nil {
		return nil, fmt.Errorf("mutation: %w", err)
	}
	start := time.Now()
	base, err := runTests(ctx, rc.Lang, wt.Dir, files, 4*timeout)
	if err != nil {
		wt.Release()
		return nil, fmt.Errorf("mutation: baseline tests: %w", err)
	}
	record(rc, "baseline tests", time.Since(start), map[string]any{
		"passed": base.Passed, "test_files": base.TestFiles, "runner": base.Runner, "timed_out": base.TimedOut,
	})
	if len(base.TestFiles) == 0 {
		wt.Release()
		record(rc, "skipped", 0, map[string]any{"reason": "no tests related to the changed files"})
		return nil, nil
	}
	if !base.Passed {
		wt.Release()
		record(rc, "skipped", 0, map[string]any{"reason": "baseline tests fail on HEAD", "failed": base.FailedTests,
			"output": truncate(base.Output, 2000)})
		return nil, nil
	}

	// 2. Mutants on added lines only, round-robin across files.
	perFile := map[string][]lang.Mutant{}
	for _, f := range files {
		ms, err := rc.Lang.Mutate(ctx, lang.MutateRequest{RepoRoot: wt.Dir, File: f, ChangedLines: added[f], MaxMutants: cfg.MaxMutants})
		if err != nil {
			wt.Release()
			return nil, fmt.Errorf("mutation: mutate %s: %w", f, err)
		}
		perFile[f] = ms
	}
	wt.Release()
	mutants := roundRobin(files, perFile, cfg.MaxMutants)
	record(rc, "mutants generated", 0, map[string]any{"count": len(mutants)})
	if len(mutants) == 0 {
		return nil, nil
	}

	// 3. Run them in a bounded worker pool, one worktree per worker.
	results := RunMutants(ctx, rc, head, mutants, rc.Config.Review.MaxWorkers, timeout)
	var survivors []Result
	tested := 0
	for _, r := range results {
		meta := map[string]any{"id": r.Mutant.ID, "file": r.Mutant.File, "line": r.Mutant.Line, "kind": r.Mutant.Kind,
			"survived": r.Survived}
		if r.Err != nil {
			meta["error"] = r.Err.Error()
		} else {
			tested++
			if r.Tests != nil {
				meta["timed_out"] = r.Tests.TimedOut
				meta["failed_tests"] = r.Tests.FailedTests
			}
		}
		record(rc, "mutant", r.Duration, meta)
		if r.Survived {
			survivors = append(survivors, r)
		}
	}
	rc.Stats.Update(func(s *core.ReviewStats) {
		s.MutantsTested += tested
		s.MutantsSurvived += len(survivors)
	})
	if ctx.Err() != nil {
		return nil, fmt.Errorf("mutation: %w", ctx.Err())
	}

	// 4. Drop likely-equivalent mutants: if no input makes the mutated
	// function behave differently, no test could kill the mutant. Kept
	// survivors gain a concrete input as extra evidence.
	if cfg.EquivalenceCheck && len(survivors) > 0 {
		kept := survivors[:0]
		inputs := max(rc.Config.Analyzers.DiffFuzz.InputsPerFn, equivalenceInputs)
		for _, r := range survivors {
			start := time.Now()
			eq := CheckEquivalence(ctx, rc, head, r.Mutant, inputs, timeout)
			meta := map[string]any{"id": r.Mutant.ID, "checked": eq.Checked, "inputs": eq.Inputs, "reason": eq.Reason}
			switch {
			case eq.Checked && eq.Divergence == nil:
				meta["verdict"] = "likely equivalent: dropped"
				record(rc, "equivalence check", time.Since(start), meta)
				continue
			case eq.Divergence != nil:
				meta["verdict"] = "distinguished"
				meta["example"] = eq.Divergence.Call
				r.Example = eq.Divergence
			default:
				meta["verdict"] = "not checked: kept"
			}
			record(rc, "equivalence check", time.Since(start), meta)
			kept = append(kept, r)
		}
		rc.Stats.Update(func(s *core.ReviewStats) { s.MutantsSurvived -= len(survivors) - len(kept) })
		survivors = kept
	}

	// 5. Findings, with verified killing tests where possible.
	gen := &testGenerator{rc: rc, head: head, timeout: timeout, runner: base.Runner}
	var findings []core.Finding
	for i, r := range survivors {
		var kill *KillTest
		if cfg.GenerateTests && rc.LLM != nil && i < cfg.MaxTestSuggestions {
			kill = gen.generate(ctx, r)
		}
		findings = append(findings, toFinding(r, head, base, kill))
	}
	return findings, nil
}

// RunMutants tests each mutant in a pool of `workers` worktrees of head. A
// mutant survives when its related tests run and still pass.
func RunMutants(ctx context.Context, rc *analyzer.ReviewContext, head string, mutants []lang.Mutant, workers int, timeout time.Duration) []Result {
	if workers < 1 {
		workers = 1
	}
	workers = min(workers, len(mutants))
	results := make([]Result, len(mutants))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var wt *git.Worktree
			defer func() {
				if wt != nil {
					wt.Release()
				}
			}()
			for i := range jobs {
				m := mutants[i]
				results[i].Mutant = m
				if ctx.Err() != nil {
					results[i].Err = ctx.Err()
					continue
				}
				if wt == nil {
					var err error
					if wt, err = rc.Worktrees.Acquire(ctx, head); err != nil {
						results[i].Err = err
						continue
					}
				}
				start := time.Now()
				tr, err := withMutant(wt.Dir, m, func() (*lang.TestResult, error) {
					return runTests(ctx, rc.Lang, wt.Dir, []string{m.File}, timeout)
				})
				results[i].Duration = time.Since(start)
				results[i].Tests, results[i].Err = tr, err
				// No related tests is not survival: nothing was checked.
				results[i].Survived = err == nil && tr.Passed && !tr.TimedOut && len(tr.TestFiles) > 0
			}
		}()
	}
	for i := range mutants {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// withMutant writes the mutant's source into dir, runs fn, and restores the
// original file whatever happens.
func withMutant[T any](dir string, m lang.Mutant, fn func() (T, error)) (T, error) {
	var zero T
	path := filepath.Join(dir, filepath.FromSlash(m.File))
	if !filepath.IsLocal(filepath.FromSlash(m.File)) {
		return zero, fmt.Errorf("mutation: mutant path %q escapes the worktree", m.File)
	}
	orig, err := os.ReadFile(path)
	if err != nil {
		return zero, err
	}
	if err := os.WriteFile(path, []byte(m.PatchedSrc), 0o644); err != nil {
		return zero, err
	}
	defer os.WriteFile(path, orig, 0o644) //nolint:errcheck // best effort; the worktree is ephemeral
	return fn()
}

func runTests(ctx context.Context, l lang.LanguageAdapter, dir string, related []string, timeout time.Duration) (*lang.TestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return l.RunTests(ctx, dir, related)
}

func roundRobin(files []string, perFile map[string][]lang.Mutant, max int) []lang.Mutant {
	var out []lang.Mutant
	for i := 0; len(out) < max; i++ {
		progressed := false
		for _, f := range files {
			if i < len(perFile[f]) && len(out) < max {
				out = append(out, perFile[f][i])
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return out
}

var severityByKind = map[string]core.Severity{
	"delete_guard":     core.SeverityHigh,
	"negate_condition": core.SeverityHigh,
}

func toFinding(r Result, head string, base *lang.TestResult, kill *KillTest) core.Finding {
	m := r.Mutant
	sev := severityByKind[m.Kind]
	if sev == "" {
		sev = core.SeverityMedium
	}
	sum := sha256.Sum256([]byte(m.Original + "\x00" + m.Replacement))
	tests := strings.Join(r.Tests.TestFiles, ", ")
	body := fmt.Sprintf("Mutating a line this change added (%s: %s) leaves every related test passing (%s), "+
		"so no test pins this behavior: a bug here would ship green.", m.Kind, m.Description, tests)
	var proof strings.Builder
	fmt.Fprintf(&proof, "head %s: %d related test file(s) pass (%s)\n", short(head), len(base.TestFiles), base.Runner)
	fmt.Fprintf(&proof, "mutant %s (%s) at %s:%d: `%s` → `%s`\n", m.ID, m.Kind, m.File, m.Line, oneLine(m.Original), oneLine(m.Replacement))
	fmt.Fprintf(&proof, "tests with the mutant applied: pass (exit 0, %s): %s", r.Duration.Round(10*time.Millisecond), tests)
	if ex := r.Example; ex != nil {
		body += fmt.Sprintf(" For example, `%s` %s on HEAD but %s with the mutant.", ex.Call, ex.Head, ex.Mutant)
		fmt.Fprintf(&proof, "\ndistinguishing input: %s → head %s; mutant %s", ex.Call, ex.Head, ex.Mutant)
	}
	f := core.Finding{
		ID:         fmt.Sprintf("mutation:%s:%d:%s:%s", m.File, m.Line, m.Kind, hex.EncodeToString(sum[:4])),
		Analyzer:   Name,
		Grade:      core.GradeProven, // execution result: the mutant survived the test suite
		Severity:   sev,
		File:       m.File,
		StartLine:  m.Line,
		EndLine:    m.Line,
		Title:      fmt.Sprintf("Tests still pass when %s on line %d", m.Description, m.Line),
		Body:       body,
		Proof:      proof.String(),
		Confidence: 1,
	}
	if kill != nil {
		f.Suggestion, f.SuggestionFile = kill.Code, kill.Path
		f.Body += fmt.Sprintf(" The suggested test (`%s`) was verified: it passes on HEAD and fails on the mutant.", kill.Path)
		f.Proof += fmt.Sprintf("\nsuggested test %s: passes on head, fails on mutant %s", kill.Path, m.ID)
	}
	return f
}

func record(rc *analyzer.ReviewContext, msg string, d time.Duration, meta map[string]any) {
	if rc.Trace != nil {
		rc.Trace.Record("analyzer", Name, msg, d, meta)
	}
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return truncate(s, 80)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
