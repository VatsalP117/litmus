package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFromYAML(t *testing.T) {
	dir := t.TempDir()
	yaml := `
# Custom litmus config
llm:
  default_provider: openai_compat # test inline comment
  base_url: "https://openrouter.ai/api/v1"
  fast_model: gpt-4o-mini
  strong_model: gpt-4o
  max_cost_usd: 0.42

review:
  max_comments: 3
  max_workers: 4
  trace_path: ".litmus/custom-trace.json"

analyzers:
  invariants:
    enabled: true
    min_support: 5
    min_confidence: 0.80
  mutation:
    enabled: false
    max_mutants: 10
    timeout_sec: 15
`
	if err := os.WriteFile(filepath.Join(dir, ".litmus.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.LLM.DefaultProvider != "openai_compat" {
		t.Fatalf("expected openai_compat, got %q", cfg.LLM.DefaultProvider)
	}
	if cfg.LLM.BaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("unexpected base_url: %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.MaxCostUSD != 0.42 {
		t.Fatalf("expected 0.42, got %v", cfg.LLM.MaxCostUSD)
	}
	if cfg.Review.MaxComments != 3 || cfg.Review.MaxWorkers != 4 {
		t.Fatalf("unexpected review config: %+v", cfg.Review)
	}
	if cfg.Analyzers.Invariants.MinSupport != 5 || cfg.Analyzers.Invariants.MinConfidence != 0.80 {
		t.Fatalf("unexpected invariants config: %+v", cfg.Analyzers.Invariants)
	}
	if cfg.Analyzers.Mutation.Enabled || cfg.Analyzers.Mutation.MaxMutants != 10 || cfg.Analyzers.Mutation.TimeoutSec != 15 {
		t.Fatalf("unexpected mutation config: %+v", cfg.Analyzers.Mutation)
	}
	// Unspecified fields retain defaults.
	if !cfg.Analyzers.OpenPR.Enabled || cfg.Analyzers.OpenPR.MaxOpenPRs != 8 {
		t.Fatalf("expected openpr defaults preserved, got %+v", cfg.Analyzers.OpenPR)
	}
}

func TestLoadMissingReturnsDefault(t *testing.T) {
	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	def := Default()
	if cfg != def {
		t.Fatalf("expected default config, got %+v", cfg)
	}
}
