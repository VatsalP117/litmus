package core

import "testing"

func TestGradeAndSeverityOrdering(t *testing.T) {
	if !(GradeProven > GradeObserved && GradeObserved > GradeInferred) {
		t.Fatal("grade ordering broken")
	}
	for g, want := range map[EvidenceGrade]string{GradeProven: "PROVEN", GradeObserved: "OBSERVED", GradeInferred: "INFERRED", 0: "UNKNOWN"} {
		if g.String() != want {
			t.Errorf("%d.String() = %s, want %s", g, g.String(), want)
		}
	}
	order := []Severity{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, "bogus"}
	for i := 1; i < len(order); i++ {
		if order[i-1].Weight() <= order[i].Weight() {
			t.Errorf("%s should outweigh %s", order[i-1], order[i])
		}
	}
}
