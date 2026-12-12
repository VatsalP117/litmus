package analyzer

import (
	"context"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/sandbox"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// ReviewContext bundles the shared, general primitives every Analyzer plugin receives.
type ReviewContext struct {
	RepoRoot string
	BaseRef  string
	HeadRef  string
	Diffs    []core.FileDiff
	Config   config.Config
	Lang     lang.LanguageAdapter
	Sandbox  sandbox.Runner
	LLM      llm.Provider
	Trace    *trace.Recorder
}

// Analyzer is Axis 2 of Litmus's orthogonal plugin architecture.
// Every review method (invariants, openpr, mutation, difffuzz, llmreview, etc.)
// implements this contract and returns Findings without publishing directly.
type Analyzer interface {
	Name() string
	Requires() []lang.Capability
	Run(ctx context.Context, rc *ReviewContext) ([]core.Finding, error)
}

type Registry struct {
	analyzers []Analyzer
}

func NewRegistry() *Registry {
	return &Registry{}
}

func (r *Registry) Register(a Analyzer) {
	r.analyzers = append(r.analyzers, a)
}

// Eligible returns analyzers whose required capabilities are satisfied by adapter.
func (r *Registry) Eligible(adapter lang.LanguageAdapter) []Analyzer {
	caps := make(map[lang.Capability]bool)
	if adapter != nil {
		for _, c := range adapter.Capabilities() {
			caps[c] = true
		}
	}

	out := make([]Analyzer, 0, len(r.analyzers))
	for _, a := range r.analyzers {
		ok := true
		for _, req := range a.Requires() {
			if !caps[req] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, a)
		}
	}
	return out
}
