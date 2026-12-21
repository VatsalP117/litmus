package mutation_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/mutation"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/engine"
	"github.com/vatsalpatel/litmus/internal/llm"
)

func createWeakTestTrapRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run("init", "-b", "main")
	run("config", "user.email", "test@litmus.dev")
	run("config", "user.name", "Litmus Test")

	write("package.json", `{
  "name": "weak-test-trap",
  "type": "module",
  "scripts": {
    "test": "node --test src/discount.test.ts"
  }
}`)
	write("src/discount.ts", `export function applyDiscount(amount: number): number {
  return amount;
}
`)
	write("src/discount.test.ts", `import test from "node:test";
import assert from "node:assert/strict";
import { applyDiscount } from "./discount.ts";

test("basic amount", () => {
  assert.equal(applyDiscount(50), 50);
});
`)
	run("add", ".")
	run("commit", "-m", "initial")

	// Feature branch adds a guard and boundary condition, but does NOT test the boundary (100) or negative guard!
	run("checkout", "-b", "feat-vip-discount")
	write("src/discount.ts", `export function applyDiscount(amount: number): number {
  if (amount <= 0) {
    return 0;
  }
  if (amount > 100) {
    return amount * 0.8;
  }
  return amount;
}
`)
	write("src/discount.test.ts", `import test from "node:test";
import assert from "node:assert/strict";
import { applyDiscount } from "./discount.ts";

test("basic non-discount amount", () => {
  assert.equal(applyDiscount(50), 50);
});
`)
	run("add", ".")
	run("commit", "-m", "add discount guard and threshold with weak tests")
	return repo
}

func TestPhase3MutationCatchesSurvivingMutantOffline(t *testing.T) {
	repo := createWeakTestTrapRepo(t)
	cfg := config.Default()
	cfg.Analyzers.Invariants.Enabled = false
	cfg.Analyzers.OpenPR.Enabled = false
	cfg.Analyzers.DiffFuzz.Enabled = false
	cfg.Analyzers.LLMReview.Enabled = false
	cfg.Analyzers.Mutation.Enabled = true
	cfg.Analyzers.Mutation.MaxMutants = 6

	report, _, err := engine.Run(context.Background(), engine.Options{
		RepoRoot:  repo,
		BaseRef:   "main",
		HeadRef:   "HEAD",
		Config:    &cfg,
		Analyzers: []analyzer.Analyzer{mutation.New()},
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}

	if report.Stats.MutantsTested == 0 || report.Stats.MutantsSurvived == 0 {
		t.Fatalf("expected surviving mutants, got stats=%+v", report.Stats)
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected >= 1 GradeProven surviving mutant finding, got 0")
	}
	for _, f := range report.Findings {
		if f.Grade != core.GradeProven {
			t.Fatalf("expected GradeProven, got %s", f.Grade.String())
		}
		if f.File != "src/discount.ts" {
			t.Fatalf("expected finding on src/discount.ts, got %q", f.File)
		}
	}
}

func TestPhase3MutationVerifiesGeneratedKillingTest(t *testing.T) {
	repo := createWeakTestTrapRepo(t)
	cfg := config.Default()
	cfg.Analyzers.Invariants.Enabled = false
	cfg.Analyzers.OpenPR.Enabled = false
	cfg.Analyzers.DiffFuzz.Enabled = false
	cfg.Analyzers.LLMReview.Enabled = false
	cfg.Analyzers.Mutation.Enabled = true
	cfg.Analyzers.Mutation.MaxMutants = 3

	// Mock LLM returning a real killing test that exercises both <=0 and >100 boundaries.
	mockLLM := &llm.MockProvider{
		Handler: func(_ context.Context, _ llm.CompletionRequest, _ int) (*llm.CompletionResponse, error) {
			return &llm.CompletionResponse{
				Content: `import assert from "node:assert/strict";
import { applyDiscount } from "./src/discount.ts";
assert.equal(applyDiscount(-5), 0);
assert.equal(applyDiscount(0), 0);
assert.equal(applyDiscount(100), 100);
assert.equal(applyDiscount(200), 160);
`,
				Model: "mock-sonnet",
				Usage: llm.Usage{InputTokens: 100, OutputTokens: 60, EstimatedCostUSD: 0.001},
			}, nil
		},
	}

	report, _, err := engine.Run(context.Background(), engine.Options{
		RepoRoot:  repo,
		BaseRef:   "main",
		HeadRef:   "HEAD",
		Config:    &cfg,
		LLM:       llm.NewBudgetProvider(mockLLM, 0.25, nil),
		Analyzers: []analyzer.Analyzer{mutation.New()},
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected surviving mutant findings")
	}
	hasVerifiedSuggestion := false
	for _, f := range report.Findings {
		if strings.Contains(f.Suggestion, "applyDiscount") {
			hasVerifiedSuggestion = true
		}
	}
	if !hasVerifiedSuggestion {
		t.Fatalf("expected verified killing test attached as Suggestion, got findings=%+v", report.Findings)
	}
}
