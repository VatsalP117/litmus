package verifier

import (
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
)

func TestRankAndCapPrioritizesProvenAndCapsComments(t *testing.T) {
	input := []core.Finding{
		{ID: "1", File: "a.ts", StartLine: 10, Grade: core.GradeInferred, Severity: core.SeverityCritical, Confidence: 0.99},
		{ID: "2", File: "a.ts", StartLine: 10, Grade: core.GradeProven, Severity: core.SeverityMedium, Confidence: 1.0}, // same line: PROVEN must beat INFERRED
		{ID: "3", File: "b.ts", StartLine: 20, Grade: core.GradeObserved, Severity: core.SeverityHigh, Confidence: 0.90},
		{ID: "4", File: "c.ts", StartLine: 30, Grade: core.GradeInferred, Severity: core.SeverityLow, Confidence: 0.50},
	}

	kept, dropped := RankAndCap(input, 2)
	if len(kept) != 2 {
		t.Fatalf("expected 2 kept findings, got %d", len(kept))
	}
	if dropped != 2 {
		t.Fatalf("expected 2 dropped findings (1 dup + 1 over cap), got %d", dropped)
	}
	if kept[0].ID != "2" || kept[0].Grade != core.GradeProven {
		t.Fatalf("expected PROVEN finding #2 first, got %+v", kept[0])
	}
	if kept[1].ID != "3" || kept[1].Grade != core.GradeObserved {
		t.Fatalf("expected OBSERVED finding #3 second, got %+v", kept[1])
	}
}
