package config

type Config struct {
	LLM       LLMConfig       `json:"llm"`
	Review    ReviewConfig    `json:"review"`
	Analyzers AnalyzersConfig `json:"analyzers"`
}

type LLMConfig struct {
	DefaultProvider string  `json:"default_provider"` // "anthropic" | "openai_compat"
	BaseURL         string  `json:"base_url"`
	FastModel       string  `json:"fast_model"`
	StrongModel     string  `json:"strong_model"`
	MaxCostUSD      float64 `json:"max_cost_usd"`
}

type ReviewConfig struct {
	MaxComments int    `json:"max_comments"`
	MaxWorkers  int    `json:"max_workers"`
	TracePath   string `json:"trace_path"`
}

type AnalyzersConfig struct {
	Invariants InvariantsConfig `json:"invariants"`
	OpenPR     OpenPRConfig     `json:"openpr"`
	Mutation   MutationConfig   `json:"mutation"`
	DiffFuzz   DiffFuzzConfig   `json:"difffuzz"`
	LLMReview  LLMReviewConfig  `json:"llmreview"`
	AISlop     AISlopConfig     `json:"aislop"`
}

type InvariantsConfig struct {
	Enabled       bool    `json:"enabled"`
	MinSupport    int     `json:"min_support"`
	MinConfidence float64 `json:"min_confidence"`
}

type OpenPRConfig struct {
	Enabled    bool `json:"enabled"`
	MaxOpenPRs int  `json:"max_open_prs"`
}

type MutationConfig struct {
	Enabled    bool `json:"enabled"`
	MaxMutants int  `json:"max_mutants"`
	TimeoutSec int  `json:"timeout_sec"`
}

type DiffFuzzConfig struct {
	Enabled      bool `json:"enabled"`
	MaxFunctions int  `json:"max_functions"`
	InputsPerFn  int  `json:"inputs_per_fn"`
}

type LLMReviewConfig struct {
	Enabled      bool `json:"enabled"`
	MaxToolTurns int  `json:"max_tool_turns"`
}

type AISlopConfig struct {
	Enabled bool `json:"enabled"`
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
			MaxComments: 5,
			MaxWorkers:  2,
			TracePath:   ".litmus/trace.json",
		},
		Analyzers: AnalyzersConfig{
			Invariants: InvariantsConfig{Enabled: true, MinSupport: 4, MinConfidence: 0.85},
			OpenPR:     OpenPRConfig{Enabled: true, MaxOpenPRs: 8},
			Mutation:   MutationConfig{Enabled: true, MaxMutants: 15, TimeoutSec: 30},
			DiffFuzz:   DiffFuzzConfig{Enabled: true, MaxFunctions: 5, InputsPerFn: 30},
			LLMReview:  LLMReviewConfig{Enabled: true, MaxToolTurns: 6},
			AISlop:     AISlopConfig{Enabled: false},
		},
	}
}
