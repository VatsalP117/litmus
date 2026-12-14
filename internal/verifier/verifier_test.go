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

func TestOverlapping(t *testing.T) {
	obs := core.Finding{ID: "obs", File: "t.ts", StartLine: 5, EndLine: 8, Grade: core.GradeObserved}
	prv := core.Finding{ID: "prv", File: "t.ts", StartLine: 20, Grade: core.GradeProven}
	other := core.Finding{ID: "o", File: "u.ts", StartLine: 6, Grade: core.GradeProven}
	all := []core.Finding{obs, prv, other}
	tests := []struct {
		name string
		f    core.Finding
		want string
	}{
		{"inside", core.Finding{File: "t.ts", StartLine: 6, EndLine: 7, Grade: core.GradeInferred}, "obs"},
		{"single line at end", core.Finding{File: "t.ts", StartLine: 8, Grade: core.GradeInferred}, "obs"},
		{"adjacent", core.Finding{File: "t.ts", StartLine: 9, EndLine: 12, Grade: core.GradeInferred}, ""},
		{"spans both", core.Finding{File: "t.ts", StartLine: 1, EndLine: 30, Grade: core.GradeInferred}, "obs,prv"},
		{"same grade ignored", core.Finding{File: "t.ts", StartLine: 6, Grade: core.GradeObserved}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ids []string
			for _, c := range overlapping(tt.f, all) {
				ids = append(ids, c.ID)
			}
			if strings.Join(ids, ",") != tt.want {
				t.Fatalf("got %v, want %q", ids, tt.want)
			}
		})
	}
}

func TestDropDuplicates(t *testing.T) {
	obs := core.Finding{ID: "obs", File: "t.ts", StartLine: 5, EndLine: 8, Grade: core.GradeObserved}
	inf := core.Finding{ID: "inf", File: "t.ts", StartLine: 6, Grade: core.GradeInferred}
	tests := []struct {
		name      string
		survivors []core.Finding
		dupOf     map[string]string
		wantKept  string
	}{
		{"duplicate of survivor dropped", []core.Finding{obs, inf}, map[string]string{"inf": "obs"}, "obs"},
		{"not a duplicate kept", []core.Finding{obs, inf}, nil, "obs,inf"},
		{"duplicate of refuted finding kept", []core.Finding{inf}, map[string]string{"inf": "obs"}, "inf"},
		{"never drops the stronger one", []core.Finding{obs, inf}, map[string]string{"obs": "inf"}, "obs,inf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kept, dropped := DropDuplicates(tt.survivors, tt.dupOf)
			var ids []string
			for _, f := range kept {
				ids = append(ids, f.ID)
			}
			if strings.Join(ids, ",") != tt.wantKept {
				t.Fatalf("kept %v, want %q", ids, tt.wantKept)
			}
			for _, d := range dropped {
				if d.By != "policy" || !strings.Contains(d.Reason, "duplicates") {
					t.Fatalf("bad rejection %+v", d)
				}
			}
		})
	}
}
