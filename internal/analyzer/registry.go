package analyzer

import (
	"context"
	"sync"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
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

	// Worktrees hands out ephemeral checkouts for experiments; nil when the
	// review is not of git history (e.g. `check --files`).
	Worktrees *git.Pool
	// OpenPRs lists other open changes for collision checks; nil disables openpr.
	OpenPRs PRSource
	// Stats collects run counters reported by analyzers; may be nil.
	Stats *Stats
}

// PRSource lists other open pull requests (or local branches standing in for
// them) targeting the same base as the change under review.
type PRSource interface {
	// OpenPRs returns candidates, excluding the change under review.
	OpenPRs(ctx context.Context) ([]core.PullRequest, error)
	// Fetch makes pr.HeadSHA available in the local object store.
	Fetch(ctx context.Context, pr core.PullRequest) error
}

// Stats accumulates ReviewStats counters from concurrent analyzers.
type Stats struct {
	mu sync.Mutex
	s  core.ReviewStats
}

// Update applies fn under the lock. Nil-safe.
func (s *Stats) Update(fn func(*core.ReviewStats)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.s)
}

// Snapshot returns a copy of the counters. Nil-safe.
func (s *Stats) Snapshot() core.ReviewStats {
	if s == nil {
		return core.ReviewStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.s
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
