package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer/llmreview"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/evalcase"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/review"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// BaselineAnalyzer labels findings from the plain-LLM baseline.
const BaselineAnalyzer = "baseline"

// baselineSystemPrompt is a generic "review this PR" prompt: no Litmus
// analyzers, tools, Skeptic or evidence grades, just the model and the diff.
const baselineSystemPrompt = `You are an expert code reviewer. You are given the diff of a pull request. Report real defects introduced by the change: logic errors, wrong conditions, unhandled edge cases, incorrect API use, security problems, and test changes that hide bugs.

Do not report style, naming, formatting, docs, or speculative advice. Report at most 5 findings, and none if the change looks correct. Cite the exact new-file line numbers shown in the diff (the number before "+").

Reply with only a JSON object, no other text:
{"findings": [{"file": "<path as shown in the diff>", "start_line": <int>, "end_line": <int>, "severity": "critical" | "high" | "medium" | "low", "title": "<one line>", "body": "<what is wrong and when it happens>"}]}`

const baselineMaxTokens = 16000

type baselineFinding struct {
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Severity  string `json:"severity"`
	Title     string `json:"title"`
	Body      string `json:"body"`
}

// BaselineReview implements the RunReview hook as a plain-LLM reviewer for
// comparison with the full harness: one call to the configured strong model
// with the same rendered diff llmreview sees, and no tools, analyzers,
// Skeptic or deterministic evidence. Findings are capped at
// review.max_comments like Litmus's, and only those naming a changed file are
// kept (anything else could not be posted as an inline comment).
func BaselineReview(ctx context.Context, opt review.Options) (*review.Result, error) {
	start := time.Now()
	getenv := opt.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	repo, err := filepath.Abs(opt.RepoDir)
	if err != nil {
		return nil, fmt.Errorf("eval: baseline: repo path: %w", err)
	}
	var cfg config.Config
	if opt.ConfigPath != "" {
		cfg, err = config.Load(opt.ConfigPath)
	} else {
		cfg, _, err = config.LoadForRepo(repo)
	}
	if err != nil {
		return nil, err
	}

	rec := trace.NewRecorder()
	report := &core.ReviewReport{RepoRoot: repo, BaseRef: opt.Base, HeadRef: opt.Head}
	res := &review.Result{Report: report, TracePath: opt.TracePath, Trace: rec}
	defer func() {
		report.Stats.Duration = time.Since(start)
		rec.SetSummary("report", report)
		rec.Finish()
		if opt.TracePath != "" {
			_ = rec.WriteFile(opt.TracePath)
		}
	}()

	var diffs []core.FileDiff
	if opt.MergeBase {
		diffs, err = git.DiffMergeBase(ctx, repo, opt.Base, opt.Head)
	} else {
		diffs, err = git.Diff(ctx, repo, opt.Base, opt.Head)
	}
	if err != nil {
		return res, fmt.Errorf("eval: baseline: diff: %w", err)
	}
	res.Diffs = diffs
	prompt, files := llmreview.RenderDiff(diffs)
	if len(files) == 0 {
		return res, nil
	}

	provider := opt.Provider
	if provider == nil {
		if provider, err = llm.FromConfig(cfg.LLM, getenv); err != nil {
			return res, fmt.Errorf("eval: baseline needs an LLM: %w", err)
		}
	}
	metered := llm.NewMetered(provider, cfg.LLM.MaxCostUSD, rec)
	resp, err := metered.Complete(ctx, llm.CompletionRequest{
		Tier: llm.TierStrong, System: baselineSystemPrompt, Purpose: "baseline",
		// Reasoning models can spend the default 4096 tokens thinking and
		// return no answer; one call has room to spare.
		MaxTokens: baselineMaxTokens,
		Messages:  []llm.Message{{Role: "user", Content: prompt}},
	})
	report.Stats.TotalCostUSD = metered.SpentUSD()
	if err != nil {
		return res, fmt.Errorf("eval: baseline: %w", err)
	}
	var out struct {
		Findings []baselineFinding `json:"findings"`
	}
	if err := llm.ExtractJSON(resp.Content, &out); err != nil {
		return res, fmt.Errorf("eval: baseline: %w", err)
	}

	changed := map[string]bool{}
	for _, f := range files {
		changed[f] = true
	}
	for i, bf := range out.Findings {
		if !changed[bf.File] || bf.StartLine <= 0 {
			rec.Record("analyzer", BaselineAnalyzer, "finding discarded", 0, map[string]any{
				"file": bf.File, "start_line": bf.StartLine, "reason": "not on a changed file or no line",
			})
			continue
		}
		f := core.Finding{
			ID:       fmt.Sprintf("%s:%s:%d:%d", BaselineAnalyzer, bf.File, bf.StartLine, i),
			Analyzer: BaselineAnalyzer, Grade: core.GradeInferred,
			Severity: core.Severity(strings.ToLower(bf.Severity)),
			File:     bf.File, StartLine: bf.StartLine, EndLine: max(bf.EndLine, bf.StartLine),
			Title: bf.Title, Body: bf.Body,
		}
		report.Findings = append(report.Findings, f)
	}
	if n := cfg.Review.MaxComments; n > 0 && len(report.Findings) > n {
		report.Findings = report.Findings[:n]
	}
	rec.Record("analyzer", BaselineAnalyzer, "review complete", time.Since(start), map[string]any{
		"proposed": len(out.Findings), "kept": len(report.Findings),
	})
	return res, nil
}

// locationOnly strips analyzer and grade from expectations: a baseline has
// neither, so it is scored on whether it pointed at the right lines.
func locationOnly(exp []evalcase.Expectation) []evalcase.Expectation {
	out := make([]evalcase.Expectation, len(exp))
	for i, e := range exp {
		e.Analyzer, e.Grade = "", ""
		out[i] = e
	}
	return out
}
