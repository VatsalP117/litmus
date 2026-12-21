package llm

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// BudgetProvider wraps any Provider with a strict USD spend cap and flight-recorder telemetry.
type BudgetProvider struct {
	inner      Provider
	maxCostUSD float64
	trace      *trace.Recorder
	mu         sync.Mutex
	spentUSD   float64
	calls      int
}

func NewBudgetProvider(inner Provider, maxCostUSD float64, rec *trace.Recorder) *BudgetProvider {
	return &BudgetProvider{
		inner:      inner,
		maxCostUSD: maxCostUSD,
		trace:      rec,
	}
}

func (b *BudgetProvider) Name() string {
	if b.inner == nil {
		return "none"
	}
	return b.inner.Name()
}

func (b *BudgetProvider) SpentUSD() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spentUSD
}

func (b *BudgetProvider) Calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *BudgetProvider) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	if b.inner == nil {
		return nil, ErrBudgetExceeded
	}
	b.mu.Lock()
	if b.maxCostUSD > 0 && b.spentUSD >= b.maxCostUSD {
		spent := b.spentUSD
		capUSD := b.maxCostUSD
		b.mu.Unlock()
		if b.trace != nil {
			b.trace.Record("llm", b.Name(), "budget cap reached; skipping completion", 0, map[string]any{
				"spent_usd": spent,
				"cap_usd":   capUSD,
				"tier":      req.Tier,
			})
		}
		return nil, ErrBudgetExceeded
	}
	b.mu.Unlock()

	start := time.Now()
	resp, err := b.inner.Complete(ctx, req)
	dur := time.Since(start)
	if err != nil {
		if b.trace != nil {
			b.trace.Record("llm", b.Name(), "completion failed", dur, map[string]any{
				"tier":  req.Tier,
				"error": err.Error(),
			})
		}
		return nil, err
	}

	b.mu.Lock()
	b.spentUSD += resp.Usage.EstimatedCostUSD
	b.calls++
	totalSpent := b.spentUSD
	b.mu.Unlock()

	if b.trace != nil {
		b.trace.Record("llm", b.Name(), "completion succeeded", dur, map[string]any{
			"tier":              req.Tier,
			"model":             resp.Model,
			"input_tokens":      resp.Usage.InputTokens,
			"output_tokens":     resp.Usage.OutputTokens,
			"cache_read_tokens": resp.Usage.CacheReadTokens,
			"cost_usd":          resp.Usage.EstimatedCostUSD,
			"total_spent_usd":   totalSpent,
			"tool_calls":        len(resp.ToolCalls),
		})
	}
	return resp, nil
}

// EstimateCostUSD provides conservative per-million-token pricing estimates for budget enforcement.
func EstimateCostUSD(model string, u Usage) float64 {
	m := strings.ToLower(model)
	inPerM, outPerM := 3.0, 15.0 // conservative strong-model default
	switch {
	case strings.Contains(m, "haiku"), strings.Contains(m, "mini"), strings.Contains(m, "flash"):
		inPerM, outPerM = 0.80, 4.00
	case strings.Contains(m, "sonnet"):
		inPerM, outPerM = 3.00, 15.00
	case strings.Contains(m, "opus"):
		inPerM, outPerM = 15.00, 75.00
	case strings.Contains(m, "gpt-4o"):
		inPerM, outPerM = 2.50, 10.00
	case strings.Contains(m, "ollama"), strings.Contains(m, "llama"), strings.Contains(m, "qwen"):
		inPerM, outPerM = 0.0, 0.0
	}
	cacheReadPerM := inPerM * 0.1
	cost := (float64(u.InputTokens)*inPerM +
		float64(u.OutputTokens)*outPerM +
		float64(u.CacheReadTokens)*cacheReadPerM) / 1_000_000.0
	return cost
}

// NewFromConfig builds a budget-enforced LLM provider from config and environment variables.
// Returns nil when no credentials/local endpoint are configured so deterministic engines still run offline.
func NewFromConfig(cfg config.LLMConfig, rec *trace.Recorder) *BudgetProvider {
	switch cfg.DefaultProvider {
	case "openai_compat":
		key := os.Getenv("OPENAI_API_KEY")
		if key == "" && cfg.BaseURL == "" {
			return nil
		}
		p := NewOpenAICompatProvider(key, cfg.BaseURL, cfg.FastModel, cfg.StrongModel)
		return NewBudgetProvider(p, cfg.MaxCostUSD, rec)
	default:
		if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
			p := NewAnthropicProvider(key, cfg.BaseURL, cfg.FastModel, cfg.StrongModel)
			return NewBudgetProvider(p, cfg.MaxCostUSD, rec)
		}
		if key := os.Getenv("OPENAI_API_KEY"); key != "" {
			p := NewOpenAICompatProvider(key, cfg.BaseURL, cfg.FastModel, cfg.StrongModel)
			return NewBudgetProvider(p, cfg.MaxCostUSD, rec)
		}
		return nil
	}
}
