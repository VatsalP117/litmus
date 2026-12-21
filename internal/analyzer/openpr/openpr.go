package openpr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
)

// Analyzer implements Priority 2: Open-PR Semantic Collision Oracle.
// Speculatively merges active open PR branches into ephemeral worktrees of HEAD.
// When git merges CLEANLY (zero text conflicts) but typecheck or tests fail,
// deterministically stamps core.GradeProven.
type Analyzer struct {
	// Optional explicit candidate refs (useful for CI/tests); when empty, auto-discovers local/pull refs.
	Candidates []git.BranchInfo
}

func New() *Analyzer { return &Analyzer{} }

func (a *Analyzer) Name() string { return "openpr" }

func (a *Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapTypecheck}
}

var tscDiagRe = regexp.MustCompile(`(?m)^([^\s(]+\.[tj]sx?)\((\d+),(\d+)\):\s+error\s+(TS\d+):\s+(.+)$`)

func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if !rc.Config.Analyzers.OpenPR.Enabled || rc.Worktrees == nil {
		return nil, nil
	}
	start := time.Now()

	headRef := rc.HeadRef
	if headRef == "" {
		headRef = "HEAD"
	}
	baseRef := rc.BaseRef
	if baseRef == "" {
		baseRef = "main"
	}

	candidates := a.Candidates
	if len(candidates) == 0 {
		exclude := map[string]bool{
			baseRef: true,
			headRef: true,
			"main":  true,
			"master": true,
		}
		if cur := git.CurrentBranch(ctx, rc.RepoRoot); cur != "" {
			exclude[cur] = true
		}
		if sha, err := git.ResolveRef(ctx, rc.RepoRoot, baseRef); err == nil {
			exclude[sha] = true
		}
		if sha, err := git.ResolveRef(ctx, rc.RepoRoot, headRef); err == nil {
			exclude[sha] = true
		}
		var err error
		candidates, err = git.ListCandidateBranches(ctx, rc.RepoRoot, exclude)
		if err != nil {
			return nil, fmt.Errorf("openpr: list branches: %w", err)
		}
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	// Prioritize candidate branches touching overlapping directories with current PR.
	prDirs := make(map[string]bool)
	for _, fd := range rc.Diffs {
		prDirs[filepath.ToSlash(filepath.Dir(fd.Path))] = true
	}
	type scoredCand struct {
		branch git.BranchInfo
		score  int
	}
	scored := make([]scoredCand, 0, len(candidates))
	for _, c := range candidates {
		score := 0
		if files, err := git.ChangedFilesBetween(ctx, rc.RepoRoot, baseRef, c.SHA); err == nil {
			for _, f := range files {
				if prDirs[filepath.ToSlash(filepath.Dir(f))] {
					score++
				}
			}
		}
		scored = append(scored, scoredCand{branch: c, score: score})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].branch.Name < scored[j].branch.Name
	})

	maxPRs := rc.Config.Analyzers.OpenPR.MaxOpenPRs
	if maxPRs <= 0 {
		maxPRs = 8
	}
	if len(scored) > maxPRs {
		scored = scored[:maxPRs]
	}

	// Baseline sanity check on HEAD worktree: only report merge-induced breaks if HEAD itself passes.
	baseWT, err := rc.Worktrees.Acquire(ctx, "openpr-baseline", headRef)
	if err != nil {
		return nil, fmt.Errorf("openpr: acquire baseline worktree: %w", err)
	}
	hasTsconfig := fileExists(filepath.Join(baseWT.Path, "tsconfig.json"))
	baselineTypecheckOK := false
	if hasTsconfig {
		tc, tcErr := rc.Lang.Typecheck(ctx, baseWT.Path)
		if tcErr == nil && tc.Passed {
			baselineTypecheckOK = true
		}
	}
	hasTestCap := slices.Contains(rc.Lang.Capabilities(), lang.CapTest)
	hasTests := hasTestCap && hasProjectTests(baseWT.Path)
	baselineTestsOK := false
	if hasTests {
		tr, trErr := rc.Lang.RunTests(ctx, baseWT.Path, nil)
		if trErr == nil && tr.Passed {
			baselineTestsOK = true
		}
	}
	_ = baseWT.Release()

	if !baselineTypecheckOK && !baselineTestsOK {
		if rc.Trace != nil {
			rc.Trace.Record("analyzer", a.Name(), "skipped openpr: baseline HEAD has no passing typecheck/tests", time.Since(start), map[string]any{
				"has_tsconfig": hasTsconfig,
				"has_tests":    hasTests,
			})
		}
		return nil, nil
	}

	var findings []core.Finding
	seq := 0

	for _, sc := range scored {
		cand := sc.branch
		if rc.Stats != nil {
			rc.Stats.OpenPRsChecked.Add(1)
		}

		wt, err := rc.Worktrees.Acquire(ctx, "openpr-"+cand.Name, headRef)
		if err != nil {
			continue
		}

		clean, _, mergeErr := wt.MergeNoCommit(ctx, cand.SHA)
		if mergeErr != nil || !clean {
			if rc.Trace != nil {
				rc.Trace.Record("analyzer", a.Name(), "skipped textual merge conflict with open branch", 0, map[string]any{
					"branch": cand.Name,
					"sha":    cand.SHA,
				})
			}
			_ = wt.Release()
			continue
		}

		// Clean git merge succeeded! Now check for semantic breakage via Typecheck & Tests.
		if baselineTypecheckOK {
			tc, tcErr := rc.Lang.Typecheck(ctx, wt.Path)
			if tcErr == nil && !tc.Passed {
				seq++
				errFile, errLine, diagSummary := parseTypecheckError(tc.Output, rc.Diffs)
				findings = append(findings, core.Finding{
					ID:         fmt.Sprintf("openpr-%d", seq),
					Analyzer:   a.Name(),
					Grade:      core.GradeProven, // Execution-verified clean-merge compile break
					Severity:   core.SeverityHigh,
					File:       errFile,
					StartLine:  errLine,
					EndLine:    errLine,
					Title:      fmt.Sprintf("Clean-merge semantic collision with `%s` (typecheck fails)", cand.Name),
					Body:       fmt.Sprintf("`git merge --no-commit %s` succeeded with zero text conflicts, but `tsc --noEmit` fails on the merged tree. Merging both PRs will break main.", cand.Name),
					Proof:      diagSummary,
					Confidence: 1.0,
				})
				_ = wt.Release()
				continue
			}
		}

		if baselineTestsOK {
			tr, trErr := rc.Lang.RunTests(ctx, wt.Path, nil)
			if trErr == nil && !tr.Passed {
				seq++
				targetFile, targetLine := primaryDiffTarget(rc.Diffs)
				proof := trimOutput(tr.Output, 500)
				if len(tr.FailedTests) > 0 {
					proof = strings.Join(tr.FailedTests, "; ")
				}
				findings = append(findings, core.Finding{
					ID:         fmt.Sprintf("openpr-%d", seq),
					Analyzer:   a.Name(),
					Grade:      core.GradeProven, // Execution-verified clean-merge test failure
					Severity:   core.SeverityHigh,
					File:       targetFile,
					StartLine:  targetLine,
					EndLine:    targetLine,
					Title:      fmt.Sprintf("Clean-merge semantic collision with `%s` (tests fail)", cand.Name),
					Body:       fmt.Sprintf("`git merge --no-commit %s` succeeded cleanly, but tests that pass on HEAD fail after merging `%s`.", cand.Name, cand.Name),
					Proof:      proof,
					Confidence: 1.0,
				})
			}
		}

		_ = wt.Release()
	}

	if rc.Trace != nil {
		rc.Trace.Record("analyzer", a.Name(), "completed open-PR collision analysis", time.Since(start), map[string]any{
			"candidates_checked": len(scored),
			"collisions_proven":  len(findings),
		})
	}
	return findings, nil
}

func parseTypecheckError(output string, diffs []core.FileDiff) (string, int, string) {
	if m := tscDiagRe.FindStringSubmatch(output); m != nil {
		file := filepath.ToSlash(m[1])
		line, _ := strconv.Atoi(m[2])
		if line < 1 {
			line = 1
		}
		summary := fmt.Sprintf("%s(%s,%s): error %s: %s", file, m[2], m[3], m[4], strings.TrimSpace(m[5]))
		return file, line, summary
	}
	f, ln := primaryDiffTarget(diffs)
	return f, ln, trimOutput(output, 400)
}

func primaryDiffTarget(diffs []core.FileDiff) (string, int) {
	for _, fd := range diffs {
		if fd.IsDeleted {
			continue
		}
		lines := git.ChangedAddedLines(fd)
		if len(lines) > 0 {
			return fd.Path, lines[0]
		}
		return fd.Path, 1
	}
	return "tsconfig.json", 1
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func hasProjectTests(dir string) bool {
	if fileExists(filepath.Join(dir, "package.json")) {
		raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil && strings.Contains(string(raw), `"test"`) {
			return true
		}
	}
	return false
}

func trimOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
