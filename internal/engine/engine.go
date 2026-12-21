package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/sandbox"
	"github.com/vatsalpatel/litmus/internal/trace"
	"github.com/vatsalpatel/litmus/internal/verifier"
)

type Options struct {
	RepoRoot     string
	BaseRef      string
	HeadRef      string
	Config       *config.Config
	Lang         lang.LanguageAdapter
	LLM          llm.Provider
	Analyzers    []analyzer.Analyzer
	WriteTrace   bool
	TracePath    string // Optional override; defaults to <RepoRoot>/<cfg.Review.TracePath>
	SkipWorktree bool
}

// Run executes the complete Litmus review pipeline:
// Context compilation -> Parallel eligible analyzers -> Skeptic & Ranker -> Flight Recorder.
func Run(ctx context.Context, opts Options) (*core.ReviewReport, *trace.Recorder, error) {
	start := time.Now()
	absRepo, err := filepath.Abs(opts.RepoRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("engine: resolve repo root: %w", err)
	}

	var cfg config.Config
	if opts.Config != nil {
		cfg = *opts.Config
	} else {
		cfg, err = config.Load(absRepo)
		if err != nil {
			return nil, nil, err
		}
	}

	rec := trace.NewRecorder()
	rec.Record("setup", "engine", "initialized review run", 0, map[string]any{
		"repo_root": absRepo,
		"base_ref":  opts.BaseRef,
		"head_ref":  opts.HeadRef,
	})

	diffs, err := git.DiffRefs(ctx, absRepo, opts.BaseRef, opts.HeadRef)
	if err != nil {
		return nil, rec, fmt.Errorf("engine: compute diff: %w", err)
	}
	rec.Record("setup", "git", "computed diff", 0, map[string]any{
		"files_changed": len(diffs),
	})

	// Set up LanguageAdapter (auto-discover plugins/lang-ts if not injected).
	adapter := opts.Lang
	var closeAdapter func() error
	if adapter == nil {
		if pluginDir, dErr := lang.DiscoverLangTSDir(absRepo); dErr == nil {
			sa, saErr := lang.NewStdioAdapter(ctx, lang.StdioOptions{
				PluginDir: pluginDir,
				StderrHook: func(line string) {
					rec.Record("setup", "lang-ts", line, 0, nil)
				},
			})
			if saErr != nil {
				rec.Record("setup", "lang-ts", "failed to start lang-ts adapter", 0, map[string]any{"error": saErr.Error()})
			} else {
				adapter = sa
				closeAdapter = sa.Close
			}
		}
	}
	if closeAdapter != nil {
		defer closeAdapter()
	}

	// Set up ephemeral git worktree pool when operating on a git repository.
	var wtPool *git.WorktreePool
	if !opts.SkipWorktree && git.IsGitRepoRoot(absRepo) {
		wtPool, err = git.NewWorktreePool(absRepo)
		if err != nil {
			return nil, rec, fmt.Errorf("engine: worktree pool: %w", err)
		}
		defer wtPool.Close()
	}

	// Set up budget-enforced LLM provider (may be nil in deterministic offline mode).
	var budgetProvider *llm.BudgetProvider
	var llmProvider llm.Provider = opts.LLM
	if llmProvider == nil {
		budgetProvider = llm.NewFromConfig(cfg.LLM, rec)
		if budgetProvider != nil {
			llmProvider = budgetProvider
		}
	} else if bp, ok := llmProvider.(*llm.BudgetProvider); ok {
		budgetProvider = bp
	}

	stats := &analyzer.StatsCollector{}
	rc := &analyzer.ReviewContext{
		RepoRoot:  absRepo,
		BaseRef:   opts.BaseRef,
		HeadRef:   opts.HeadRef,
		Diffs:     diffs,
		Config:    cfg,
		Lang:      adapter,
		Sandbox:   sandbox.NewSafeRunner(),
		Worktrees: wtPool,
		LLM:       llmProvider,
		Trace:     rec,
		Stats:     stats,
	}

	reg := analyzer.NewRegistry()
	for _, a := range opts.Analyzers {
		reg.Register(a)
	}
	eligible := reg.Eligible(adapter)

	// Run eligible analyzers in parallel and collect all findings.
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		rawFound []core.Finding
	)
	for _, a := range eligible {
		wg.Add(1)
		go func(an analyzer.Analyzer) {
			defer wg.Done()
			aStart := time.Now()
			found, runErr := an.Run(ctx, rc)
			if runErr != nil {
				rec.Record("analyzer", an.Name(), "analyzer error", time.Since(aStart), map[string]any{
					"error": runErr.Error(),
				})
				return
			}
			mu.Lock()
			rawFound = append(rawFound, found...)
			mu.Unlock()
		}(a)
	}
	wg.Wait()

	// Cross-examine with Skeptic, deduplicate, rank (PROVEN > OBSERVED > INFERRED), and cap.
	v := verifier.NewSkepticVerifier(absRepo, llmProvider, rec)
	kept, dropped, err := v.Verify(ctx, rawFound, cfg.Review.MaxComments)
	if err != nil {
		return nil, rec, fmt.Errorf("engine: verify: %w", err)
	}

	costUSD := 0.0
	if budgetProvider != nil {
		costUSD = budgetProvider.SpentUSD()
	}

	report := &core.ReviewReport{
		RepoRoot: absRepo,
		BaseRef:  opts.BaseRef,
		HeadRef:  opts.HeadRef,
		Findings: kept,
		Stats: core.ReviewStats{
			Duration:        time.Since(start),
			TotalCostUSD:    costUSD,
			MutantsTested:   int(stats.MutantsTested.Load()),
			MutantsSurvived: int(stats.MutantsSurvived.Load()),
			OpenPRsChecked:  int(stats.OpenPRsChecked.Load()),
			FuzzInputsRun:   int(stats.FuzzInputsRun.Load()),
			FindingsRaw:     len(rawFound),
			FindingsDropped: dropped,
		},
	}
	report.SummaryLines = buildSummaryLines(report, len(diffs), len(eligible))

	rec.Record("publish", "engine", "review finalized", report.Stats.Duration, map[string]any{
		"findings_raw":     report.Stats.FindingsRaw,
		"findings_kept":    len(report.Findings),
		"findings_dropped": report.Stats.FindingsDropped,
		"total_cost_usd":   report.Stats.TotalCostUSD,
	})

	if opts.WriteTrace {
		tracePath := opts.TracePath
		if tracePath == "" {
			tp := cfg.Review.TracePath
			if tp == "" {
				tp = ".litmus/trace.json"
			}
			if filepath.IsAbs(tp) {
				tracePath = tp
			} else {
				tracePath = filepath.Join(absRepo, tp)
			}
		}
		if err := rec.WriteFile(tracePath); err != nil {
			return report, rec, fmt.Errorf("engine: write trace: %w", err)
		}
	}

	return report, rec, nil
}

func buildSummaryLines(r *core.ReviewReport, filesChanged, analyzersRun int) []string {
	var proven, observed, inferred int
	for _, f := range r.Findings {
		switch f.Grade {
		case core.GradeProven:
			proven++
		case core.GradeObserved:
			observed++
		case core.GradeInferred:
			inferred++
		}
	}
	lines := []string{
		fmt.Sprintf("Reviewed %d changed file(s) with %d analyzer(s) in %s", filesChanged, analyzersRun, r.Stats.Duration.Round(time.Millisecond)),
		fmt.Sprintf("Evidence breakdown: %d PROVEN · %d OBSERVED · %d INFERRED (%d filtered by Skeptic/cap)", proven, observed, inferred, r.Stats.FindingsDropped),
	}
	if r.Stats.MutantsTested > 0 {
		lines = append(lines, fmt.Sprintf("Mutation testing: %d mutants run, %d survived", r.Stats.MutantsTested, r.Stats.MutantsSurvived))
	}
	if r.Stats.OpenPRsChecked > 0 {
		lines = append(lines, fmt.Sprintf("Open-PR collision oracle: %d candidate PR branch(es) checked", r.Stats.OpenPRsChecked))
	}
	if r.Stats.FuzzInputsRun > 0 {
		lines = append(lines, fmt.Sprintf("Differential fuzzing: %d adversarial input(s) evaluated across base vs head", r.Stats.FuzzInputsRun))
	}
	return lines
}
