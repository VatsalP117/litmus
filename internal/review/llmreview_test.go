package review

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer/llmreview"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// purposeModel answers by request purpose: llmreview proposes findings, the
// Skeptic returns a fixed verdict.
type purposeModel struct {
	mu      sync.Mutex
	review  string
	verdict string
	calls   map[string]int
}

func (m *purposeModel) Name() string                  { return "scripted" }
func (m *purposeModel) ModelFor(llm.ModelTier) string { return "claude-sonnet-4-6" }
func (m *purposeModel) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls = map[string]int{}
	}
	m.calls[req.Purpose]++
	text := m.verdict
	if req.Purpose == llmreview.Name {
		text = m.review
	}
	return &llm.CompletionResponse{Content: text, Model: "claude-sonnet-4-6", Usage: llm.Usage{InputTokens: 900, OutputTokens: 90}}, nil
}

// The model claims PROVEN and cites an unchanged file; only the grade
// Litmus assigns (INFERRED) and only the finding on added lines survive.
const reviewAnswer = `{"findings": [
 {"file": "src/routes/refund.ts", "start_line": 6, "end_line": 6, "severity": "high", "grade": "PROVEN",
  "title": "Refund amount is not validated", "body": "A negative or NaN amount from the request body is passed straight to billingService.refund.",
  "evidence": ["src/routes/refund.ts:6"], "confidence": 0.8},
 {"file": "src/lib/auth.ts", "start_line": 1, "severity": "critical", "title": "unchanged file", "body": "b", "confidence": 0.9}
]}`

func TestLLMReviewFindingsAreInferredAndCrossExamined(t *testing.T) {
	requireTSPlugin(t)
	for _, tc := range []struct {
		verdict string
		kept    bool
	}{
		{`{"verdict":"keep","reason":"amount flows unchecked into refund"}`, true},
		{`{"verdict":"drop","reason":"billingService.refund validates amounts"}`, false},
	} {
		repo, _ := materializeTrap(t, "missing-auth")
		model := &purposeModel{review: reviewAnswer, verdict: tc.verdict}
		res, err := Run(context.Background(), Options{
			RepoDir: repo, Base: "HEAD~1", Head: "HEAD", Provider: model,
			Getenv: func(string) string { return "" }, Log: testWriter{t},
		})
		if err != nil {
			t.Fatal(err)
		}
		var raw *core.Finding
		for i, f := range res.Raw {
			if f.Analyzer == llmreview.Name {
				if raw != nil {
					t.Fatalf("more than one llmreview finding survived validation: %+v", res.Raw)
				}
				raw = &res.Raw[i]
			}
		}
		if raw == nil || raw.Grade != core.GradeInferred || raw.File != "src/routes/refund.ts" || raw.StartLine != 6 {
			t.Fatalf("llmreview raw finding = %+v", raw)
		}
		if model.calls[llmreview.Name] != 1 || model.calls["skeptic"] == 0 {
			t.Errorf("calls = %v", model.calls)
		}
		var kept bool
		for _, f := range res.Report.Findings {
			kept = kept || f.Analyzer == llmreview.Name
		}
		if kept != tc.kept {
			t.Errorf("verdict %s: kept=%v, want %v (rejections %+v)", tc.verdict, kept, tc.kept, res.Rejections)
		}
		if !kept {
			var dropped bool
			for _, r := range res.Rejections {
				dropped = dropped || (r.Finding.Analyzer == llmreview.Name && r.By == "skeptic" && strings.Contains(r.Reason, "validates"))
			}
			if !dropped {
				t.Errorf("no Skeptic rejection recorded: %+v", res.Rejections)
			}
		}
	}
}

func TestLLMReviewSkippedWithoutLLMOrWhenFiltered(t *testing.T) {
	requireTSPlugin(t)
	repo, _ := materializeTrap(t, "missing-auth")
	model := &purposeModel{review: reviewAnswer, verdict: `{"verdict":"keep","reason":"ok"}`}
	if _, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "HEAD~1", Head: "HEAD", Provider: model, OnlyAnalyzers: []string{"invariants"},
		Getenv: func(string) string { return "" }, Log: testWriter{t},
	}); err != nil {
		t.Fatal(err)
	}
	if model.calls[llmreview.Name] != 0 {
		t.Errorf("llmreview ran despite OnlyAnalyzers: %v", model.calls)
	}
	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "HEAD~1", Head: "HEAD", NoLLM: true,
		Getenv: func(string) string { return "" }, Log: testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Raw {
		if f.Analyzer == llmreview.Name {
			t.Errorf("llmreview ran without an LLM: %+v", f)
		}
	}
}
