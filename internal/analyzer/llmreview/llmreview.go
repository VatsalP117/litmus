package llmreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// Analyzer runs a bounded, read-only tool-calling LLM review pass over the diff.
// INVARIANT: Every finding returned by llmreview is forcibly stamped core.GradeInferred.
type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (a *Analyzer) Name() string { return "llmreview" }

func (a *Analyzer) Requires() []lang.Capability { return nil }

const systemPrompt = `You are a senior code reviewer performing a targeted diff review.
Use the read-only repository tools (read_file, find_references, git_blame, read_pkg_types) to verify hypotheses before reporting anything.
Report ONLY concrete bugs, security flaws, or logic errors in the changed lines. Do NOT report style nits.
Respond with strict JSON:
{"findings":[{"file":"path","start_line":1,"end_line":1,"severity":"high|medium|low","title":"...","body":"...","confidence":0.75}]}
If no clear issues exist, return {"findings":[]}.`

func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if !rc.Config.Analyzers.LLMReview.Enabled || rc.LLM == nil || len(rc.Diffs) == 0 {
		return nil, nil
	}
	start := time.Now()

	var diffSummary strings.Builder
	for _, fd := range rc.Diffs {
		fmt.Fprintf(&diffSummary, "File: %s (new=%v deleted=%v)\n", fd.Path, fd.IsNew, fd.IsDeleted)
		for _, h := range fd.Hunks {
			fmt.Fprintf(&diffSummary, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			for _, l := range h.Lines {
				diffSummary.WriteString(l + "\n")
			}
		}
		if diffSummary.Len() > 12000 {
			diffSummary.WriteString("\n...[diff truncated]\n")
			break
		}
	}

	raw, turns, err := llm.RunAgentLoop(ctx, llm.AgentConfig{
		Provider:    rc.LLM,
		Toolbox:     &llm.RepoToolbox{RepoRoot: rc.RepoRoot, Trace: rc.Trace},
		Tier:        llm.TierStrong,
		System:      systemPrompt,
		UserPrompt:  "Review the following diff and output JSON findings:\n\n" + diffSummary.String(),
		MaxTurns:    rc.Config.Analyzers.LLMReview.MaxToolTurns,
		MaxTokens:   1400,
		CacheSystem: true,
	})
	if err != nil {
		if errors.Is(err, llm.ErrBudgetExceeded) {
			return nil, nil
		}
		return nil, fmt.Errorf("llmreview: agent loop: %w", err)
	}

	parsed := parseFindingsJSON(raw)
	out := make([]core.Finding, 0, len(parsed))
	for i, p := range parsed {
		if p.File == "" || p.Title == "" {
			continue
		}
		sev := core.Severity(strings.ToLower(p.Severity))
		if sev.Weight() == 0 {
			sev = core.SeverityMedium
		}
		endLine := p.EndLine
		if endLine < p.StartLine {
			endLine = p.StartLine
		}
		conf := p.Confidence
		if conf <= 0 || conf > 1 {
			conf = 0.65
		}
		// NON-NEGOTIABLE INVARIANT: Force GradeInferred on all LLM-originated findings.
		out = append(out, core.Finding{
			ID:         fmt.Sprintf("llm-%d", i+1),
			Analyzer:   a.Name(),
			Grade:      core.GradeInferred,
			Severity:   sev,
			File:       p.File,
			StartLine:  p.StartLine,
			EndLine:    endLine,
			Title:      p.Title,
			Body:       p.Body,
			Confidence: conf,
		})
	}

	if rc.Trace != nil {
		rc.Trace.Record("analyzer", a.Name(), "completed tool-calling LLM review", time.Since(start), map[string]any{
			"turns":    turns,
			"findings": len(out),
		})
	}
	return out, nil
}

type rawFinding struct {
	File       string  `json:"file"`
	StartLine  int     `json:"start_line"`
	EndLine    int     `json:"end_line"`
	Severity   string  `json:"severity"`
	Title      string  `json:"title"`
	Body       string  `json:"body"`
	Confidence float64 `json:"confidence"`
}

func parseFindingsJSON(s string) []rawFinding {
	s = strings.TrimSpace(s)
	if start := strings.IndexByte(s, '{'); start >= 0 {
		if end := strings.LastIndexByte(s, '}'); end > start {
			s = s[start : end+1]
		}
	}
	var env struct {
		Findings []rawFinding `json:"findings"`
	}
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return nil
	}
	return env.Findings
}
