package verifier

import (
	"strings"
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

func TestDropCovered(t *testing.T) {
	inf := func(id, file string, s, e int) core.Finding {
		return core.Finding{ID: id, File: file, StartLine: s, EndLine: e, Grade: core.GradeInferred}
	}
	obs := core.Finding{ID: "obs", File: "t.ts", StartLine: 5, EndLine: 8, Grade: core.GradeObserved}
	tests := []struct {
		name     string
		in       []core.Finding
		wantKept []string
	}{
		{"inferred inside observed range dropped", []core.Finding{obs, inf("a", "t.ts", 6, 7)}, []string{"obs"}},
		{"partial overlap dropped", []core.Finding{inf("a", "t.ts", 2, 5), obs}, []string{"obs"}},
		{"single-line inferred touching end dropped", []core.Finding{obs, inf("a", "t.ts", 8, 0)}, []string{"obs"}},
		{"adjacent lines kept", []core.Finding{obs, inf("a", "t.ts", 9, 12)}, []string{"obs", "a"}},
		{"other file kept", []core.Finding{obs, inf("a", "u.ts", 6, 7)}, []string{"obs", "a"}},
		{"two inferred do not cover each other", []core.Finding{inf("a", "t.ts", 1, 9), inf("b", "t.ts", 3, 4)}, []string{"a", "b"}},
		{"observed never dropped", []core.Finding{obs, {ID: "p", File: "t.ts", StartLine: 5, Grade: core.GradeProven}}, []string{"obs", "p"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kept, dropped := DropCovered(tt.in)
			var ids []string
			for _, f := range kept {
				ids = append(ids, f.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tt.wantKept, ",") {
				t.Fatalf("kept %v, want %v", ids, tt.wantKept)
			}
			if len(kept)+len(dropped) != len(tt.in) {
				t.Fatalf("lost findings: kept %d dropped %d of %d", len(kept), len(dropped), len(tt.in))
			}
			for _, d := range dropped {
				if d.By != "policy" || !strings.Contains(d.Reason, "covered by") {
					t.Fatalf("bad rejection %+v", d)
				}
			}
		})
	}
}
