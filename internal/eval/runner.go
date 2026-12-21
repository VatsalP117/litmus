package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/difffuzz"
	"github.com/vatsalpatel/litmus/internal/analyzer/invariants"
	"github.com/vatsalpatel/litmus/internal/analyzer/mutation"
	"github.com/vatsalpatel/litmus/internal/analyzer/openpr"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/engine"
)

type Suite struct {
	Name    string     `json:"name"`
	Version string     `json:"version"`
	Traps   []TrapSpec `json:"traps"`
}

type TrapSpec struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Mode        string     `json:"mode"` // "directory" | "git_fixture"
	Path        string     `json:"path"`
	Expect      ExpectSpec `json:"expect"`
}

type ExpectedHit struct {
	File     string `json:"file,omitempty"`
	Analyzer string `json:"analyzer,omitempty"`
	MinGrade string `json:"min_grade,omitempty"` // PROVEN | OBSERVED | INFERRED
}

type ExpectSpec struct {
	MinFindings    int           `json:"min_findings"`
	MaxFindings    int           `json:"max_findings"`
	ExpectedHits   []ExpectedHit `json:"expected_hits,omitempty"`
	ForbiddenFiles []string      `json:"forbidden_files,omitempty"`
}

type TrapResult struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Passed        bool           `json:"passed"`
	FailureReason string         `json:"failure_reason,omitempty"`
	FindingsCount int            `json:"findings_count"`
	ProvenCount   int            `json:"proven_count"`
	ObservedCount int            `json:"observed_count"`
	InferredCount int            `json:"inferred_count"`
	DroppedCount  int            `json:"dropped_count"`
	TP            int            `json:"tp"`
	FP            int            `json:"fp"`
	FN            int            `json:"fn"`
	DurationMS    int64          `json:"duration_ms"`
	CostUSD       float64        `json:"cost_usd"`
	Findings      []core.Finding `json:"findings,omitempty"`
}

type Scorecard struct {
	SuiteName    string       `json:"suite_name"`
	SuiteVersion string       `json:"suite_version"`
	GeneratedAt  time.Time    `json:"generated_at"`
	TrapsTotal   int          `json:"traps_total"`
	TrapsPassed  int          `json:"traps_passed"`
	TP           int          `json:"tp"`
	FP           int          `json:"fp"`
	FN           int          `json:"fn"`
	Recall       float64      `json:"recall"`
	Precision    float64      `json:"precision"`
	F1           float64      `json:"f1"`
	AvgLatencyMS float64      `json:"avg_latency_ms"`
	TotalCostUSD float64      `json:"total_cost_usd"`
	Results      []TrapResult `json:"results"`
}

func LoadSuite(path string) (*Suite, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("eval: read suite %s: %w", path, err)
	}
	var s Suite
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("eval: parse suite %s: %w", path, err)
	}
	return &s, nil
}

// RunSuite executes every trap in suitePath deterministically and returns a reproducible Scorecard.
func RunSuite(ctx context.Context, suitePath string) (*Scorecard, error) {
	absSuite, err := filepath.Abs(suitePath)
	if err != nil {
		return nil, err
	}
	suite, err := LoadSuite(absSuite)
	if err != nil {
		return nil, err
	}
	suiteDir := filepath.Dir(absSuite)

	sc := &Scorecard{
		SuiteName:    suite.Name,
		SuiteVersion: suite.Version,
		GeneratedAt:  time.Now().UTC(),
		TrapsTotal:   len(suite.Traps),
		Results:      make([]TrapResult, 0, len(suite.Traps)),
	}

	var totalLatencyMS int64
	for _, trap := range suite.Traps {
		res := runSingleTrap(ctx, suiteDir, trap)
		sc.Results = append(sc.Results, res)
		if res.Passed {
			sc.TrapsPassed++
		}
		sc.TP += res.TP
		sc.FP += res.FP
		sc.FN += res.FN
		sc.TotalCostUSD += res.CostUSD
		totalLatencyMS += res.DurationMS
	}

	if sc.TP+sc.FN > 0 {
		sc.Recall = float64(sc.TP) / float64(sc.TP+sc.FN)
	} else {
		sc.Recall = 1.0
	}
	if sc.TP+sc.FP > 0 {
		sc.Precision = float64(sc.TP) / float64(sc.TP+sc.FP)
	} else {
		sc.Precision = 1.0
	}
	if sc.Precision+sc.Recall > 0 {
		sc.F1 = 2 * sc.Precision * sc.Recall / (sc.Precision + sc.Recall)
	}
	if sc.TrapsTotal > 0 {
		sc.AvgLatencyMS = float64(totalLatencyMS) / float64(sc.TrapsTotal)
	}
	return sc, nil
}

func runSingleTrap(ctx context.Context, suiteDir string, trap TrapSpec) TrapResult {
	trapAbs := filepath.Join(suiteDir, filepath.FromSlash(trap.Path))
	repoDir := trapAbs
	var cleanup func()

	if trap.Mode == "git_fixture" {
		tmpRepo, err := materializeGitFixture(trapAbs)
		if err != nil {
			return TrapResult{
				ID:            trap.ID,
				Name:          trap.Name,
				Passed:        false,
				FailureReason: fmt.Sprintf("materialize git fixture: %v", err),
				FN:            len(trap.Expect.ExpectedHits),
			}
		}
		repoDir = tmpRepo
		cleanup = func() { _ = os.RemoveAll(tmpRepo) }
	}
	if cleanup != nil {
		defer cleanup()
	}

	start := time.Now()
	report, _, err := engine.Run(ctx, engine.Options{
		RepoRoot: repoDir,
		BaseRef:  "main",
		HeadRef:  "HEAD",
		Analyzers: []analyzer.Analyzer{
			invariants.New(),
			openpr.New(),
			mutation.New(),
			difffuzz.New(),
		},
		WriteTrace: false,
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		return TrapResult{
			ID:            trap.ID,
			Name:          trap.Name,
			Passed:        false,
			FailureReason: err.Error(),
			FN:            len(trap.Expect.ExpectedHits),
			DurationMS:    durMS,
		}
	}

	res := TrapResult{
		ID:            trap.ID,
		Name:          trap.Name,
		FindingsCount: len(report.Findings),
		DroppedCount:  report.Stats.FindingsDropped,
		DurationMS:    durMS,
		CostUSD:       report.Stats.TotalCostUSD,
		Findings:      report.Findings,
	}

	for _, f := range report.Findings {
		switch f.Grade {
		case core.GradeProven:
			res.ProvenCount++
		case core.GradeObserved:
			res.ObservedCount++
		case core.GradeInferred:
			res.InferredCount++
		}
	}

	var reasons []string

	// Check expected hits (TP / FN)
	matchedFindings := make(map[int]bool)
	for _, hit := range trap.Expect.ExpectedHits {
		found := false
		for idx, f := range report.Findings {
			if matchesExpectedHit(f, hit) {
				found = true
				matchedFindings[idx] = true
			}
		}
		if found {
			res.TP++
		} else {
			res.FN++
			reasons = append(reasons, fmt.Sprintf("missed expected hit (file=%q analyzer=%q min_grade=%q)", hit.File, hit.Analyzer, hit.MinGrade))
		}
	}

	// Check forbidden files and excess findings (FP)
	forbidden := make(map[string]bool, len(trap.Expect.ForbiddenFiles))
	for _, ff := range trap.Expect.ForbiddenFiles {
		forbidden[filepath.ToSlash(ff)] = true
	}
	for idx, f := range report.Findings {
		if forbidden[filepath.ToSlash(f.File)] {
			res.FP++
			reasons = append(reasons, fmt.Sprintf("flagged forbidden file %q", f.File))
			continue
		}
		if len(trap.Expect.ExpectedHits) == 0 && trap.Expect.MaxFindings == 0 {
			res.FP++
		} else if !matchedFindings[idx] && len(report.Findings) > trap.Expect.MaxFindings {
			res.FP++
		}
	}

	if len(report.Findings) < trap.Expect.MinFindings {
		reasons = append(reasons, fmt.Sprintf("findings=%d < min=%d", len(report.Findings), trap.Expect.MinFindings))
	}
	if trap.Expect.MaxFindings >= 0 && len(report.Findings) > trap.Expect.MaxFindings {
		reasons = append(reasons, fmt.Sprintf("findings=%d > max=%d", len(report.Findings), trap.Expect.MaxFindings))
	}

	res.Passed = len(reasons) == 0
	if len(reasons) > 0 {
		res.FailureReason = strings.Join(reasons, "; ")
	}
	return res
}

func matchesExpectedHit(f core.Finding, hit ExpectedHit) bool {
	if hit.File != "" && filepath.ToSlash(f.File) != filepath.ToSlash(hit.File) {
		return false
	}
	if hit.Analyzer != "" && f.Analyzer != hit.Analyzer {
		return false
	}
	if hit.MinGrade != "" && f.Grade < parseGrade(hit.MinGrade) {
		return false
	}
	return true
}

func parseGrade(s string) core.EvidenceGrade {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "PROVEN":
		return core.GradeProven
	case "OBSERVED":
		return core.GradeObserved
	default:
		return core.GradeInferred
	}
}

// materializeGitFixture builds an ephemeral git repo from <fixtureDir>/{base,head,branches/*}.
func materializeGitFixture(fixtureDir string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "litmus-eval-*")
	if err != nil {
		return "", err
	}
	gitExec := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	if err := gitExec("init", "-b", "main"); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	_ = gitExec("config", "user.email", "eval@litmus.dev")
	_ = gitExec("config", "user.name", "Litmus Eval")

	// Commit base files onto main.
	if err := copyTree(filepath.Join(fixtureDir, "base"), tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", fmt.Errorf("copy base: %w", err)
	}
	if err := gitExec("add", "."); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	if err := gitExec("commit", "-m", "eval: base"); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}

	// Commit optional concurrent open-PR branches from branches/<branch-name>/.
	branchesDir := filepath.Join(fixtureDir, "branches")
	if entries, err := os.ReadDir(branchesDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			bName := e.Name()
			if err := gitExec("checkout", "-b", bName, "main"); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", err
			}
			if err := copyTree(filepath.Join(branchesDir, bName), tmpDir); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", err
			}
			if err := gitExec("add", "."); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", err
			}
			if err := gitExec("commit", "-m", "eval: branch "+bName); err != nil {
				_ = os.RemoveAll(tmpDir)
				return "", err
			}
		}
	}

	// Create PR head branch from main and overlay head/ files.
	if err := gitExec("checkout", "-b", "pr-head", "main"); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	if err := copyTree(filepath.Join(fixtureDir, "head"), tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", fmt.Errorf("copy head: %w", err)
	}
	if err := gitExec("add", "."); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	if err := gitExec("commit", "-m", "eval: pr head"); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}

	return tmpDir, nil
}

func copyTree(src, dst string) error {
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// RenderMarkdown formats a Scorecard into a concise, reproducible Markdown benchmark report.
func RenderMarkdown(sc *Scorecard) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Litmus Eval Scorecard — %s (v%s)\n\n", sc.SuiteName, sc.SuiteVersion)
	fmt.Fprintf(&b, "- **Traps Passed:** %d / %d\n", sc.TrapsPassed, sc.TrapsTotal)
	fmt.Fprintf(&b, "- **Recall:** %.1f%% (`TP=%d, FN=%d`)\n", sc.Recall*100, sc.TP, sc.FN)
	fmt.Fprintf(&b, "- **Precision:** %.1f%% (`TP=%d, FP=%d`)\n", sc.Precision*100, sc.TP, sc.FP)
	fmt.Fprintf(&b, "- **F1 Score:** %.1f%%\n", sc.F1*100)
	fmt.Fprintf(&b, "- **Avg Latency:** %.0f ms · **Total Cost:** $%.4f\n\n", sc.AvgLatencyMS, sc.TotalCostUSD)

	b.WriteString("| Trap | Status | Findings | PROVEN | OBSERVED | Filtered | Latency |\n")
	b.WriteString("| :--- | :---: | :---: | :---: | :---: | :---: | ---: |\n")
	for _, r := range sc.Results {
		status := "PASS"
		if !r.Passed {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %d | %d | %d | %d | %dms |\n",
			r.ID, status, r.FindingsCount, r.ProvenCount, r.ObservedCount, r.DroppedCount, r.DurationMS)
	}
	return b.String()
}
