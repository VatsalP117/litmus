package analyzer

import (
	"context"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/lang"
)

type stubAnalyzer struct {
	name string
	reqs []lang.Capability
}

func (s stubAnalyzer) Name() string                { return s.name }
func (s stubAnalyzer) Requires() []lang.Capability { return s.reqs }
func (s stubAnalyzer) Run(context.Context, *ReviewContext) ([]core.Finding, error) {
	return nil, nil
}

type capsOnly []lang.Capability

func (c capsOnly) Name() string                    { return "caps" }
func (c capsOnly) Capabilities() []lang.Capability { return c }
func (capsOnly) Detect(context.Context, string) (*lang.ProjectInfo, error) {
	return nil, nil
}
func (capsOnly) Symbols(context.Context, lang.SymbolsRequest) (*lang.SymbolsResponse, error) {
	return nil, nil
}
func (capsOnly) Typecheck(context.Context, string) (*lang.CheckResult, error) { return nil, nil }
func (capsOnly) RunTests(context.Context, string, []string) (*lang.TestResult, error) {
	return nil, nil
}
func (capsOnly) Mutate(context.Context, lang.MutateRequest) ([]lang.Mutant, error) { return nil, nil }
func (capsOnly) ExecSnippet(context.Context, string, string) (*lang.ExecResult, error) {
	return nil, nil
}

func TestRegistryEligible(t *testing.T) {
	r := NewRegistry()
	r.Register(stubAnalyzer{"invariants", []lang.Capability{lang.CapSymbols}})
	r.Register(stubAnalyzer{"mutation", []lang.Capability{lang.CapMutate, lang.CapTest}})
	r.Register(stubAnalyzer{"nothing", nil})
	tests := []struct {
		name    string
		adapter lang.LanguageAdapter
		want    []string
	}{
		{"phase 1 ts adapter", capsOnly{lang.CapDetect, lang.CapSymbols}, []string{"invariants", "nothing"}},
		{"full adapter", capsOnly{lang.CapSymbols, lang.CapMutate, lang.CapTest}, []string{"invariants", "mutation", "nothing"}},
		{"nil adapter", nil, []string{"nothing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, a := range r.Eligible(tt.adapter) {
				got = append(got, a.Name())
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}
