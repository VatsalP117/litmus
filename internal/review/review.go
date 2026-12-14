// Package review orchestrates one Litmus run: diff -> language adapter ->
// analyzers -> verifier (Skeptic) -> report + trace. It never publishes;
// callers hand the report to a Publisher.
package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/aislop"
	"github.com/vatsalpatel/litmus/internal/analyzer/difffuzz"
	"github.com/vatsalpatel/litmus/internal/analyzer/invariants"
	"github.com/vatsalpatel/litmus/internal/analyzer/llmreview"
	"github.com/vatsalpatel/litmus/internal/analyzer/mutation"
	"github.com/vatsalpatel/litmus/internal/analyzer/openpr"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/sandbox"
	"github.com/vatsalpatel/litmus/internal/trace"
	"github.com/vatsalpatel/litmus/internal/verifier"
)

// Options configures a run.
type Options struct {
	RepoDir    string
	Base, Head string
	// Files, when set, reviews these repo-relative files as if newly added
	// instead of computing a git diff.
	Files      []string
	ConfigPath string // optional; default <RepoDir>/.litmus.yaml
	TracePath  string // optional; overrides review.trace_path
	NoLLM      bool   // skip the Skeptic even if credentials exist
	// MergeBase diffs Head against merge-base(Base, Head), as GitHub does for
	// pull requests, instead of against Base directly.
	MergeBase bool

	// OpenPRs supplies other open PRs for the openpr analyzer (e.g. GitHub).
	OpenPRs analyzer.PRSource
	// OpenPRRefs treats these local refs as open PRs when OpenPRs is nil.
	OpenPRRefs []string
	// OnlyAnalyzers, when set, runs just these (enabled) analyzers, e.g. to
	// re-check one finding after a fix.
	OnlyAnalyzers []string

	// Provider overrides the configured LLM provider (tests, embedding).
	Provider llm.Provider
	// Getenv reads credentials; defaults to os.Getenv.
	Getenv func(string) string
	// PluginCommand overrides how the TS adapter is launched.
	PluginCommand []string
	// Log receives human-readable warnings and plugin stderr; nil discards.
	Log io.Writer
}

// Result carries everything a run produced.
type Result struct {
	Report *core.ReviewReport
	Diffs  []core.FileDiff // the reviewed diff (paths relative to the repo dir)
	// Raw is every analyzer finding before the Skeptic, dedupe and cap.
	Raw        []core.Finding
	Rejections []verifier.Rejection
	TracePath  string
	Trace      *trace.Recorder
}

// Run executes a review. Analyzer failures are recorded and reported but do
// not abort the run; setup failures (bad config, unreadable diff) do.
func Run(ctx context.Context, opt Options) (*Result, error) {
	start := time.Now()
	logw := opt.Log
	if logw == nil {
		logw = io.Discard
	}
	getenv := opt.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	repo, err := filepath.Abs(opt.RepoDir)
	if err != nil {
		return nil, fmt.Errorf("review: repo path: %w", err)
	}
	if st, err := os.Stat(repo); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("review: repo %s is not a directory", repo)
	}

	var (
		cfg     config.Config
		cfgPath string
	)
	if opt.ConfigPath != "" {
		cfg, err = config.Load(opt.ConfigPath)
		cfgPath = opt.ConfigPath
	} else {
		cfg, cfgPath, err = config.LoadForRepo(repo)
	}
	if err != nil {
		return nil, err
	}

	rec := trace.NewRecorder()
	rec.Record("setup", "cli", "initialized check", 0, map[string]any{
		"repo": repo, "base": opt.Base, "head": opt.Head, "files": opt.Files, "config": cfgPath,
	})

	tracePath := opt.TracePath
	if tracePath == "" {
		tracePath = cfg.Review.TracePath
	}
	if !filepath.IsAbs(tracePath) {
		tracePath = filepath.Join(repo, tracePath)
	}

	report := &core.ReviewReport{RepoRoot: repo, BaseRef: opt.Base, HeadRef: opt.Head}
	res := &Result{Report: report, TracePath: tracePath, Trace: rec}
	// Always try to leave a trace behind, even on failure.
	defer func() {
		report.Stats.Duration = time.Since(start)
		rec.SetSummary("report", report)
		rec.SetSummary("rejections", res.Rejections)
		rec.Finish()
		if werr := rec.WriteFile(tracePath); werr != nil {
			fmt.Fprintf(logw, "litmus: warning: %v\n", werr)
		}
	}()

	// 1. Diff.
	var diffs []core.FileDiff
	if len(opt.Files) > 0 {
		diffs, err = git.SyntheticAdd(repo, opt.Files)
		report.BaseRef, report.HeadRef = "(none)", "(working tree files)"
	} else if opt.MergeBase {
		diffs, err = git.DiffMergeBase(ctx, repo, opt.Base, opt.Head)
	} else {
		diffs, err = git.Diff(ctx, repo, opt.Base, opt.Head)
	}
	if err != nil {
		if strings.Contains(err.Error(), "bad revision") || strings.Contains(err.Error(), "unknown revision") {
			return res, fmt.Errorf("review: diff: %w (does --base %q exist locally? try --base origin/%s, or --files to review explicit files)", err, opt.Base, opt.Base)
		}
		return res, fmt.Errorf("review: diff: %w", err)
	}
	res.Diffs = diffs
	changed := make([]string, 0, len(diffs))
	for _, d := range diffs {
		changed = append(changed, d.Path)
	}
	rec.Record("setup", "git", "diff parsed", 0, map[string]any{"files": changed})
	if len(diffs) == 0 {
		report.SummaryLines = append(report.SummaryLines, "No changed files to review.")
		return res, nil
	}

	// 2. Language adapter.
	adapter, closeAdapter, err := StartAdapter(ctx, opt.PluginCommand, repo, rec)
	if err != nil {
		report.SummaryLines = append(report.SummaryLines, "Language adapter unavailable: "+err.Error())
		fmt.Fprintf(logw, "litmus: warning: %v\n", err)
	}
	if closeAdapter != nil {
		defer closeAdapter()
	}

	// 3. LLM (budget-metered). Analyzers may use it for inputs and test
	// drafts; the Skeptic uses it to cross-examine findings.
	var metered *llm.Metered
	pipe := &verifier.Pipeline{Workers: cfg.Review.MaxWorkers, Trace: rec}
	if !opt.NoLLM {
		provider := opt.Provider
		if provider == nil {
			provider, err = llm.FromConfig(cfg.LLM, getenv)
		}
		switch {
		case err == nil:
			metered = llm.NewMetered(provider, cfg.LLM.MaxCostUSD, rec)
			metered.SetMinOutputTokens(cfg.LLM.MaxOutputTokens)
			pipe.Skeptic = &verifier.Skeptic{
				LLM: metered, Repo: verifier.RepoFS{Root: repo}, MaxTurns: cfg.Review.SkepticMaxTurns,
				Tier: llm.TierStrong, Trace: rec, ChangedFiles: changed,
			}
		case errors.Is(err, llm.ErrNoCredentials):
			fmt.Fprintf(logw, "litmus: warning: LLM disabled (%v); OBSERVED findings are reported unverified\n", err)
			rec.Record("setup", "llm", "skeptic disabled", 0, map[string]any{"reason": err.Error()})
		default:
			return res, err
		}
	}

	// 4. Analyzers.
	rc := &analyzer.ReviewContext{
		RepoRoot: repo, BaseRef: opt.Base, HeadRef: opt.Head, Diffs: diffs,
		Config: cfg, Lang: adapter, Sandbox: sandbox.NewSafeRunner(), Trace: rec, Stats: &analyzer.Stats{},
	}
	if metered != nil {
		rc.LLM = metered
	}
	reg := analyzer.NewRegistry()
	an := cfg.Analyzers
	if len(opt.OnlyAnalyzers) > 0 {
		only := map[string]bool{}
		for _, n := range opt.OnlyAnalyzers {
			only[n] = true
		}
		an.Invariants.Enabled = an.Invariants.Enabled && only[invariants.Name]
		an.OpenPR.Enabled = an.OpenPR.Enabled && only[openpr.Name]
		an.Mutation.Enabled = an.Mutation.Enabled && only[mutation.Name]
		an.DiffFuzz.Enabled = an.DiffFuzz.Enabled && only[difffuzz.Name]
		an.AISlop.Enabled = an.AISlop.Enabled && only[aislop.Name]
		an.LLMReview.Enabled = an.LLMReview.Enabled && only[llmreview.Name]
	}
	rc.Config.Analyzers.LLMReview.Enabled = an.LLMReview.Enabled
	if an.Invariants.Enabled {
		reg.Register(invariants.New())
	}
	if an.AISlop.Enabled {
		reg.Register(aislop.New())
	}
	// The LLM review pass needs a provider; its findings are INFERRED and
	// must survive the Skeptic.
	if an.LLMReview.Enabled && rc.LLM != nil {
		reg.Register(llmreview.New())
	}
	// Execution-based analyzers need git history to check out worktrees.
	if len(opt.Files) == 0 && (an.OpenPR.Enabled || an.Mutation.Enabled || an.DiffFuzz.Enabled) {
		pool, perr := git.NewPool(ctx, repo, cfg.Review.MaxWorkers)
		if perr != nil {
			fmt.Fprintf(logw, "litmus: warning: execution-based analyzers disabled: %v\n", perr)
			report.SummaryLines = append(report.SummaryLines, "Execution-based analyzers disabled: "+perr.Error())
		} else {
			defer func() {
				if cerr := pool.Close(); cerr != nil {
					fmt.Fprintf(logw, "litmus: warning: %v\n", cerr)
				}
			}()
			rc.Worktrees = pool
			if an.OpenPR.Enabled {
				src := opt.OpenPRs
				if src == nil && len(opt.OpenPRRefs) > 0 {
					src = openpr.RefSource{RepoDir: repo, Base: opt.Base, Refs: opt.OpenPRRefs}
				}
				if src != nil {
					rc.OpenPRs = src
					reg.Register(openpr.New())
				}
			}
			if an.Mutation.Enabled {
				reg.Register(mutation.New())
			}
			if an.DiffFuzz.Enabled {
				reg.Register(difffuzz.New())
			}
		}
	}
	// Without an adapter only analyzers that need no capabilities run.
	eligible := reg.Eligible(adapter)
	raw := runAnalyzers(ctx, eligible, rc, report)
	res.Raw = raw
	report.Stats = rc.Stats.Snapshot()
	report.Stats.FindingsRaw = len(raw)
	for _, f := range raw {
		if f.Grade == core.GradeProven || f.Grade == core.GradeObserved {
			if !deterministicAnalyzers[f.Analyzer] {
				return res, fmt.Errorf("review: analyzer %q emitted grade %s; only deterministic analyzers may", f.Analyzer, f.Grade)
			}
		}
	}

	// 5. Skeptic, ranking, cap.
	kept, dropped, err := pipe.Verify(ctx, raw, cfg.Review.MaxComments)
	if err != nil {
		return res, fmt.Errorf("review: verify: %w", err)
	}
	report.Findings = kept
	report.Stats.FindingsDropped = dropped
	res.Rejections = pipe.Rejections()
	report.UnverifiedIDs = pipe.Unverified()
	if metered != nil {
		report.Stats.TotalCostUSD = metered.SpentUSD()
		report.Stats.LLMErrors, report.Stats.LLMFirstError = metered.Failures()
		if n := report.Stats.LLMErrors; n > 0 {
			report.SummaryLines = append(report.SummaryLines,
				fmt.Sprintf("%d LLM call(s) failed, so the review ran degraded; first error: %s", n, firstLine(report.Stats.LLMFirstError)))
		}
	}
	if n := len(pipe.Unverified()); n > 0 {
		report.SummaryLines = append(report.SummaryLines,
			fmt.Sprintf("%d OBSERVED finding(s) were not cross-examined by the Skeptic (no LLM, budget, or error); see trace.", n))
	}
	for _, r := range res.Rejections {
		report.SummaryLines = append(report.SummaryLines,
			fmt.Sprintf("Dropped by %s: %s:%d %s — %s", r.By, r.Finding.File, r.Finding.StartLine, r.Finding.Title, r.Reason))
	}
	return res, nil
}

// deterministicAnalyzers may stamp GradeObserved/GradeProven. Any other
// analyzer (e.g. an LLM-backed one) emitting those grades is a bug.
var deterministicAnalyzers = map[string]bool{
	invariants.Name: true, openpr.Name: true, mutation.Name: true, difffuzz.Name: true, aislop.Name: true,
}

func runAnalyzers(ctx context.Context, as []analyzer.Analyzer, rc *analyzer.ReviewContext, report *core.ReviewReport) []core.Finding {
	type out struct {
		name     string
		findings []core.Finding
		err      error
	}
	results := make([]out, len(as))
	var wg sync.WaitGroup
	for i, a := range as {
		wg.Add(1)
		go func(i int, a analyzer.Analyzer) {
			defer wg.Done()
			start := time.Now()
			fs, err := a.Run(ctx, rc)
			results[i] = out{a.Name(), fs, err}
			meta := map[string]any{"findings": len(fs)}
			if err != nil {
				meta["error"] = err.Error()
			}
			rc.Trace.Record("analyzer", a.Name(), "analyzer finished", time.Since(start), meta)
		}(i, a)
	}
	wg.Wait()
	var all []core.Finding
	for _, r := range results {
		if r.err != nil {
			report.SummaryLines = append(report.SummaryLines, fmt.Sprintf("Analyzer %s failed: %v", r.name, r.err))
		}
		all = append(all, r.findings...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all
}

// StartAdapter launches the TypeScript language adapter for repo (cmd
// overrides how it is launched) and performs the handshake. The returned
// func stops it.
func StartAdapter(ctx context.Context, cmd []string, repo string, rec *trace.Recorder) (lang.LanguageAdapter, func(), error) {
	if len(cmd) == 0 {
		script, err := lang.LocateTSPlugin()
		if err != nil {
			return nil, nil, err
		}
		node, err := exec.LookPath("node")
		if err != nil {
			return nil, nil, fmt.Errorf("lang-ts needs node on PATH: %w", err)
		}
		cmd = []string{node, script}
	}
	start := time.Now()
	plugin, err := lang.StartPlugin(lang.PluginSpec{Command: cmd, Dir: repo, Stderr: &traceWriter{rec: rec}})
	if err != nil {
		return nil, nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	adapter, err := lang.NewStdioAdapter(hctx, plugin)
	if err != nil {
		_ = plugin.Close()
		return nil, nil, err
	}
	info, err := adapter.Detect(hctx, repo)
	if err != nil {
		_ = plugin.Close()
		return nil, nil, err
	}
	rec.Record("setup", "lang", "language adapter ready", time.Since(start), map[string]any{
		"adapter": adapter.Name(), "capabilities": adapter.Capabilities(), "project": info,
	})
	return adapter, func() { _ = adapter.Close() }, nil
}

// traceWriter forwards plugin stderr into the trace (SPEC 3.3).
type traceWriter struct {
	mu  sync.Mutex
	rec *trace.Recorder
}

func (w *traceWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rec.Record("setup", "lang-stderr", string(p), 0, nil)
	return len(p), nil
}

// firstLine returns s up to its first newline, capped at 300 bytes.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
