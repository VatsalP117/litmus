package invariants_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/invariants"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/engine"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// TestPhase1MissingAuthAcceptanceOracle verifies the Phase 1 Done Oracle:
// - Flags missing requireAuth() on src/routes/refund.ts as GradeObserved
// - Drops src/routes/health.ts via Skeptic (both offline and LLM-mocked)
// - Writes a valid .litmus/trace.json containing the Skeptic drop reason
func TestPhase1MissingAuthAcceptanceOracle(t *testing.T) {
	trapDir, err := filepath.Abs(filepath.Join("..", "..", "..", "evals", "traps", "missing-auth"))
	if err != nil {
		t.Fatal(err)
	}
	traceFile := filepath.Join(t.TempDir(), "trace.json")

	report, _, err := engine.Run(context.Background(), engine.Options{
		RepoRoot:   trapDir,
		BaseRef:    "main",
		HeadRef:    "HEAD",
		Analyzers:  []analyzer.Analyzer{invariants.New()},
		WriteTrace: true,
		TracePath:  traceFile,
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}

	if len(report.Findings) != 1 {
		t.Fatalf("expected exactly 1 kept finding (refund.ts), got %d: %+v", len(report.Findings), report.Findings)
	}
	f := report.Findings[0]
	if f.File != "src/routes/refund.ts" {
		t.Fatalf("expected finding on src/routes/refund.ts, got %q", f.File)
	}
	if f.Grade != core.GradeObserved {
		t.Fatalf("expected GradeObserved, got %s", f.Grade.String())
	}
	if !strings.Contains(f.Title, "requireAuth") || !strings.Contains(f.Proof, "requireAuth") {
		t.Fatalf("expected requireAuth in title/proof, got title=%q proof=%q", f.Title, f.Proof)
	}
	if report.Stats.FindingsRaw != 2 || report.Stats.FindingsDropped != 1 {
		t.Fatalf("expected 2 raw findings (refund + health) and 1 dropped (health), got stats=%+v", report.Stats)
	}

	// Verify .litmus/trace.json is valid JSON and logs the Skeptic rejection of health.ts.
	rawTrace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var parsed trace.Recorder
	if err := json.Unmarshal(rawTrace, &parsed); err != nil {
		t.Fatalf("invalid trace.json: %v", err)
	}
	sawHealthDrop := false
	for _, ev := range parsed.Events {
		if ev.Stage == "skeptic" && ev.Meta["verdict"] == "drop" && ev.Meta["file"] == "src/routes/health.ts" {
			sawHealthDrop = true
			if reason, _ := ev.Meta["reason"].(string); reason == "" {
				t.Fatalf("expected non-empty Skeptic drop reason in trace event: %+v", ev)
			}
		}
	}
	if !sawHealthDrop {
		t.Fatalf("expected trace.json to record Skeptic dropping src/routes/health.ts; events=%+v", parsed.Events)
	}
}

func TestPhase1MissingAuthWithMockLLMSkeptic(t *testing.T) {
	trapDir, err := filepath.Abs(filepath.Join("..", "..", "..", "evals", "traps", "missing-auth"))
	if err != nil {
		t.Fatal(err)
	}
	mockLLM := &llm.MockProvider{
		Handler: func(_ context.Context, req llm.CompletionRequest, _ int) (*llm.CompletionResponse, error) {
			prompt := req.Messages[0].Content
			if strings.Contains(prompt, "src/routes/health.ts") {
				return &llm.CompletionResponse{
					Content: `{"verdict":"drop","reason":"Public liveness probe intentionally omits auth."}`,
					Model:   "mock-sonnet",
					Usage:   llm.Usage{InputTokens: 200, OutputTokens: 30, EstimatedCostUSD: 0.001},
				}, nil
			}
			return &llm.CompletionResponse{
				Content: `{"verdict":"keep","reason":"Refund route mutates billingService without requireAuth."}`,
				Model:   "mock-sonnet",
				Usage:   llm.Usage{InputTokens: 200, OutputTokens: 30, EstimatedCostUSD: 0.001},
			}, nil
		},
	}

	report, _, err := engine.Run(context.Background(), engine.Options{
		RepoRoot:  trapDir,
		BaseRef:   "main",
		HeadRef:   "HEAD",
		LLM:       llm.NewBudgetProvider(mockLLM, 0.25, nil),
		Analyzers: []analyzer.Analyzer{invariants.New()},
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}
	if len(report.Findings) != 1 || report.Findings[0].File != "src/routes/refund.ts" {
		t.Fatalf("expected only refund.ts kept via mocked LLM Skeptic, got %+v", report.Findings)
	}
	if report.Stats.TotalCostUSD <= 0 {
		t.Fatalf("expected tracked LLM cost > 0, got %v", report.Stats.TotalCostUSD)
	}
}
