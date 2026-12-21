package verifier

import (
	"context"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func TestSkepticNeverDropsProvenFindings(t *testing.T) {
	// Even a hostile LLM that always says "drop" must NEVER be able to drop a GradeProven finding!
	hostileLLM := &llm.MockProvider{
		Handler: func(_ context.Context, _ llm.CompletionRequest, _ int) (*llm.CompletionResponse, error) {
			return &llm.CompletionResponse{
				Content: `{"verdict":"drop","reason":"trying to drop everything"}`,
			}, nil
		},
	}
	rec := trace.NewRecorder()
	v := NewSkepticVerifier(t.TempDir(), hostileLLM, rec)

	raw := []core.Finding{
		{ID: "p1", Analyzer: "mutation", Grade: core.GradeProven, Severity: core.SeverityHigh, File: "a.ts", StartLine: 10, Title: "Surviving mutant"},
		{ID: "i1", Analyzer: "llmreview", Grade: core.GradeInferred, Severity: core.SeverityHigh, File: "b.ts", StartLine: 20, Title: "Speculative bug"},
	}

	kept, dropped, err := v.Verify(context.Background(), raw, 5)
	if err != nil {
		t.Fatalf("Verify error: %v", err)
	}
	if len(kept) != 1 || kept[0].ID != "p1" || kept[0].Grade != core.GradeProven {
		t.Fatalf("expected only PROVEN finding p1 kept, got %+v", kept)
	}
	if dropped != 1 {
		t.Fatalf("expected 1 dropped finding (inferred), got %d", dropped)
	}
	if len(hostileLLM.Calls) != 1 {
		t.Fatalf("expected LLM to be called only for inferred finding (1), got %d calls", len(hostileLLM.Calls))
	}
}
