// Package config loads and validates .litmus.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// FileName is the per-repository config file Litmus looks for.
const FileName = ".litmus.yaml"

type Config struct {
	LLM       LLMConfig       `json:"llm" yaml:"llm"`
	Review    ReviewConfig    `json:"review" yaml:"review"`
	Analyzers AnalyzersConfig `json:"analyzers" yaml:"analyzers"`
}

type LLMConfig struct {
	DefaultProvider string  `json:"default_provider" yaml:"default_provider"` // "anthropic" | "openai_compat"
	BaseURL         string  `json:"base_url" yaml:"base_url"`                 // optional; overrides the provider's default endpoint
	APIKeyEnv       string  `json:"api_key_env,omitempty" yaml:"api_key_env"` // optional; env var holding the key (default per provider)
	FastModel       string  `json:"fast_model" yaml:"fast_model"`
	StrongModel     string  `json:"strong_model" yaml:"strong_model"`
	MaxCostUSD      float64 `json:"max_cost_usd" yaml:"max_cost_usd"`
	// MaxOutputTokens raises every call's output-token limit to at least this
	// (0 keeps each call's own default, 4096 for agents). Reasoning models
	// spend part of it on hidden reasoning; 16000 is a safe value for them.
	MaxOutputTokens int `json:"max_output_tokens,omitempty" yaml:"max_output_tokens"`
	// Headers are extra non-secret HTTP headers sent with every provider call
	// (e.g. gateway routing headers). Never put API keys here.
	Headers map[string]string `json:"headers,omitempty" yaml:"headers"`
}

type ReviewConfig struct {
	MaxComments int    `json:"max_comments" yaml:"max_comments"`
	MaxWorkers  int    `json:"max_workers" yaml:"max_workers"`
	TracePath   string `json:"trace_path" yaml:"trace_path"`
	// SkepticMaxTurns caps the Skeptic's tool-calling loop per finding.
	SkepticMaxTurns int `json:"skeptic_max_turns" yaml:"skeptic_max_turns"`
}

type AnalyzersConfig struct {
	Invariants InvariantsConfig `json:"invariants" yaml:"invariants"`
	OpenPR     OpenPRConfig     `json:"openpr" yaml:"openpr"`
	Mutation   MutationConfig   `json:"mutation" yaml:"mutation"`
	DiffFuzz   DiffFuzzConfig   `json:"difffuzz" yaml:"difffuzz"`
	LLMReview  LLMReviewConfig  `json:"llmreview" yaml:"llmreview"`
	AISlop     AISlopConfig     `json:"aislop" yaml:"aislop"`
}

type InvariantsConfig struct {
	Enabled       bool    `json:"enabled" yaml:"enabled"`
	MinSupport    int     `json:"min_support" yaml:"min_support"`
	MinConfidence float64 `json:"min_confidence" yaml:"min_confidence"`
}

type OpenPRConfig struct {
	Enabled    bool `json:"enabled" yaml:"enabled"`
	MaxOpenPRs int  `json:"max_open_prs" yaml:"max_open_prs"`
	// TimeoutSec bounds each typecheck of a worktree.
	TimeoutSec int `json:"timeout_sec" yaml:"timeout_sec"`
}

type MutationConfig struct {
	Enabled    bool `json:"enabled" yaml:"enabled"`
	MaxMutants int  `json:"max_mutants" yaml:"max_mutants"`
	TimeoutSec int  `json:"timeout_sec" yaml:"timeout_sec"` // per mutant test run
	// GenerateTests asks the strong model for a test that kills each
	// surviving mutant; only tests verified by execution are attached.
	GenerateTests bool `json:"generate_tests" yaml:"generate_tests"`
	// MaxTestSuggestions bounds killing-test generation per run.
	MaxTestSuggestions int `json:"max_test_suggestions" yaml:"max_test_suggestions"`
	// EquivalenceCheck fuzzes a surviving mutant's (pure, exported) function
	// on HEAD and on the mutant; mutants no input distinguishes are dropped
	// as likely equivalent.
	EquivalenceCheck bool `json:"equivalence_check" yaml:"equivalence_check"`
}

type DiffFuzzConfig struct {
	Enabled      bool `json:"enabled" yaml:"enabled"`
	MaxFunctions int  `json:"max_functions" yaml:"max_functions"`
	InputsPerFn  int  `json:"inputs_per_fn" yaml:"inputs_per_fn"`
	TimeoutSec   int  `json:"timeout_sec" yaml:"timeout_sec"` // per harness batch
}

type LLMReviewConfig struct {
	Enabled      bool `json:"enabled" yaml:"enabled"`
	MaxToolTurns int  `json:"max_tool_turns" yaml:"max_tool_turns"`
}

type AISlopConfig struct {
	Enabled bool `json:"enabled" yaml:"enabled"`
}

func Default() Config {
	return Config{
		LLM: LLMConfig{
			DefaultProvider: "anthropic",
			FastModel:       "claude-haiku-4-5",
			StrongModel:     "claude-sonnet-4-6",
			MaxCostUSD:      0.25,
		},
		Review: ReviewConfig{
			MaxComments:     5,
			MaxWorkers:      2,
			TracePath:       ".litmus/trace.json",
			SkepticMaxTurns: 6,
		},
		Analyzers: AnalyzersConfig{
			Invariants: InvariantsConfig{Enabled: true, MinSupport: 4, MinConfidence: 0.85},
			OpenPR:     OpenPRConfig{Enabled: true, MaxOpenPRs: 8, TimeoutSec: 120},
			Mutation:   MutationConfig{Enabled: true, MaxMutants: 15, TimeoutSec: 30, GenerateTests: true, MaxTestSuggestions: 3, EquivalenceCheck: true},
			DiffFuzz:   DiffFuzzConfig{Enabled: true, MaxFunctions: 5, InputsPerFn: 30, TimeoutSec: 30},
			LLMReview:  LLMReviewConfig{Enabled: true, MaxToolTurns: 6},
			AISlop:     AISlopConfig{Enabled: true},
		},
	}
}

// Parse decodes YAML on top of Default(), so omitted keys keep their defaults.
// Unknown keys are rejected to catch typos such as "min_suport".
func Parse(r io.Reader) (Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config: decode: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Load reads and validates a config file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := Parse(bytes.NewReader(data))
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// LoadForRepo loads <repoRoot>/.litmus.yaml when present, otherwise returns
// Default(). The returned path is empty when defaults were used.
func LoadForRepo(repoRoot string) (Config, string, error) {
	path := filepath.Join(repoRoot, FileName)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Default(), "", nil
		}
		return Config{}, "", fmt.Errorf("config: stat %s: %w", path, err)
	}
	cfg, err := Load(path)
	return cfg, path, err
}

// Validate rejects values that would make the harness misbehave silently.
func (c Config) Validate() error {
	var errs []error
	switch c.LLM.DefaultProvider {
	case "anthropic", "openai_compat":
	default:
		errs = append(errs, fmt.Errorf("llm.default_provider must be anthropic or openai_compat, got %q", c.LLM.DefaultProvider))
	}
	if c.LLM.MaxOutputTokens < 0 {
		errs = append(errs, fmt.Errorf("llm.max_output_tokens must be >= 0, got %d", c.LLM.MaxOutputTokens))
	}
	if c.LLM.MaxCostUSD < 0 {
		errs = append(errs, fmt.Errorf("llm.max_cost_usd must be >= 0, got %v", c.LLM.MaxCostUSD))
	}
	if c.Review.MaxComments < 0 {
		errs = append(errs, fmt.Errorf("review.max_comments must be >= 0, got %d", c.Review.MaxComments))
	}
	if c.Review.MaxWorkers < 1 {
		errs = append(errs, fmt.Errorf("review.max_workers must be >= 1, got %d", c.Review.MaxWorkers))
	}
	if c.Review.SkepticMaxTurns < 1 {
		errs = append(errs, fmt.Errorf("review.skeptic_max_turns must be >= 1, got %d", c.Review.SkepticMaxTurns))
	}
	if c.Review.TracePath == "" {
		errs = append(errs, errors.New("review.trace_path must not be empty"))
	}
	inv := c.Analyzers.Invariants
	if inv.MinSupport < 1 {
		errs = append(errs, fmt.Errorf("analyzers.invariants.min_support must be >= 1, got %d", inv.MinSupport))
	}
	if inv.MinConfidence <= 0 || inv.MinConfidence > 1 {
		errs = append(errs, fmt.Errorf("analyzers.invariants.min_confidence must be in (0, 1], got %v", inv.MinConfidence))
	}
	if op := c.Analyzers.OpenPR; op.MaxOpenPRs < 0 || op.TimeoutSec < 1 {
		errs = append(errs, fmt.Errorf("analyzers.openpr: max_open_prs must be >= 0 and timeout_sec >= 1, got %d and %d", op.MaxOpenPRs, op.TimeoutSec))
	}
	if m := c.Analyzers.Mutation; m.MaxMutants < 0 || m.TimeoutSec < 1 || m.MaxTestSuggestions < 0 {
		errs = append(errs, fmt.Errorf("analyzers.mutation: max_mutants and max_test_suggestions must be >= 0 and timeout_sec >= 1"))
	}
	if f := c.Analyzers.DiffFuzz; f.MaxFunctions < 0 || f.InputsPerFn < 1 || f.TimeoutSec < 1 {
		errs = append(errs, fmt.Errorf("analyzers.difffuzz: max_functions must be >= 0, inputs_per_fn and timeout_sec >= 1"))
	}
	if len(errs) > 0 {
		return fmt.Errorf("config: invalid: %w", errors.Join(errs...))
	}
	return nil
}
