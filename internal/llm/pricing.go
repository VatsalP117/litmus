package llm

import "strings"

// Price is USD per million tokens.
type Price struct {
	Input      float64
	Output     float64
	CacheRead  float64 // defaults to 0.1x input when zero
	CacheWrite float64 // defaults to 1.25x input (5-minute TTL) when zero
}

// knownPrices holds first-party list prices (USD / MTok). Matching is by
// longest prefix so dated or suffixed IDs resolve to their family.
var knownPrices = map[string]Price{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheRead: 0.20},
	"claude-fable-5-1":  {Input: 10, Output: 50, CacheRead: 0.25},
	"claude-fable-5":    {Input: 10, Output: 50},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.20},
	"claude-opus-5":     {Input: 5, Output: 25},
	"claude-opus-4-8":   {Input: 5, Output: 25},
	"claude-opus-4-7":   {Input: 5, Output: 25},
	"claude-opus-4-6":   {Input: 5, Output: 25},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: 0.10},
	"claude-sonnet-5":   {Input: 2, Output: 10},
	"claude-sonnet-4-6": {Input: 3, Output: 15},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50},
	"claude-haiku-4-5":  {Input: 1, Output: 5},

	// DeepSeek's own API. Peak-hour prices, so the budget cap always holds;
	// off-peak calls (evenings UTC and weekends) cost half.
	"deepseek-flash": {Input: 0.30, Output: 1.20, CacheRead: 0.006},

	// OpenCode Go list prices (openai_compat via opencode.ai/inference/go).
	"deepseek-v4.1-flash": {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-v4-pro":     {Input: 0.66, Output: 1.98},
	"glm-5.4":             {Input: 1.4, Output: 4.4},
	"glm-5.3-flash":       {Input: 0.15, Output: 0.50},
	"kimi-k3.1-pro":       {Input: 2, Output: 10},
}

// UnknownModelPrice is deliberately pessimistic so the hard budget still binds
// for models Litmus has no price for (e.g. OpenRouter or custom endpoints).
// Local endpoints that are free can set llm.max_cost_usd high instead.
var UnknownModelPrice = Price{Input: 15, Output: 75}

// PriceFor returns the price for a model and whether it was known.
func PriceFor(model string) (Price, bool) {
	best, bestLen := Price{}, 0
	for prefix, p := range knownPrices {
		if strings.HasPrefix(model, prefix) && len(prefix) > bestLen {
			best, bestLen = p, len(prefix)
		}
	}
	if bestLen == 0 {
		return UnknownModelPrice, false
	}
	return best, true
}

func (p Price) cacheRead() float64 {
	if p.CacheRead > 0 {
		return p.CacheRead
	}
	return p.Input * 0.1
}

func (p Price) cacheWrite() float64 {
	if p.CacheWrite > 0 {
		return p.CacheWrite
	}
	return p.Input * 1.25
}

// Cost computes the USD cost of a usage record. InputTokens counts only
// uncached input; cache reads/writes are billed separately.
func (p Price) Cost(u Usage) float64 {
	return (float64(u.InputTokens)*p.Input +
		float64(u.OutputTokens)*p.Output +
		float64(u.CacheReadTokens)*p.cacheRead() +
		float64(u.CacheWriteTokens)*p.cacheWrite()) / 1e6
}

// WorstCase bounds the cost of a request before sending it: every input token
// billed at the cache-write rate and the full max_tokens of output.
func (p Price) WorstCase(inputTokens, maxOutput int) float64 {
	in := p.Input
	if w := p.cacheWrite(); w > in {
		in = w
	}
	return (float64(inputTokens)*in + float64(maxOutput)*p.Output) / 1e6
}
