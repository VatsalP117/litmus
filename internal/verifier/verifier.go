package verifier

import (
	"context"
	"fmt"
	"sort"

	"github.com/vatsalpatel/litmus/internal/core"
)

// Verifier deduplicates, cross-examines (Skeptic), ranks, and caps findings.
type Verifier interface {
	Verify(ctx context.Context, raw []core.Finding, maxComments int) (kept []core.Finding, dropped int, err error)
}

// RankAndCap deterministically deduplicates findings on the same file+line,
// prioritizes GradeProven > GradeObserved > GradeInferred, then Severity and Confidence,
// and enforces the hard comment budget.
func RankAndCap(findings []core.Finding, maxComments int) (kept []core.Finding, dropped int) {
	if len(findings) == 0 {
		return nil, 0
	}

	// Copy and sort deterministically before deduplicating so highest-evidence finding wins.
	sorted := make([]core.Finding, len(findings))
	copy(sorted, findings)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Grade != sorted[j].Grade {
			return sorted[i].Grade > sorted[j].Grade
		}
		if sorted[i].Severity.Weight() != sorted[j].Severity.Weight() {
			return sorted[i].Severity.Weight() > sorted[j].Severity.Weight()
		}
		if sorted[i].Confidence != sorted[j].Confidence {
			return sorted[i].Confidence > sorted[j].Confidence
		}
		if sorted[i].File != sorted[j].File {
			return sorted[i].File < sorted[j].File
		}
		return sorted[i].StartLine < sorted[j].StartLine
	})

	seen := make(map[string]bool, len(sorted))
	deduped := make([]core.Finding, 0, len(sorted))
	for _, f := range sorted {
		key := fmt.Sprintf("%s:%d", f.File, f.StartLine)
		if seen[key] {
			dropped++
			continue
		}
		seen[key] = true
		deduped = append(deduped, f)
	}

	if maxComments > 0 && len(deduped) > maxComments {
		dropped += len(deduped) - maxComments
		deduped = deduped[:maxComments]
	}

	return deduped, dropped
}

// DropCovered removes GradeInferred findings whose line range overlaps a
// higher-grade finding in the same file: the deterministic finding already
// says it with stronger evidence, and a second comment on the same lines is
// noise. It runs after the Skeptic, so a covering finding the Skeptic refuted
// does not suppress anything. Order of the survivors is preserved.
func DropCovered(findings []core.Finding) (kept []core.Finding, dropped []Rejection) {
	for _, f := range findings {
		if f.Grade != core.GradeInferred {
			kept = append(kept, f)
			continue
		}
		if c, ok := coveredBy(f, findings); ok {
			dropped = append(dropped, Rejection{
				Finding: f,
				Reason: fmt.Sprintf("covered by %s finding %s on %s:%d-%d",
					c.Grade, c.ID, c.File, c.StartLine, max(c.EndLine, c.StartLine)),
				By: "policy",
			})
			continue
		}
		kept = append(kept, f)
	}
	return kept, dropped
}

func coveredBy(f core.Finding, all []core.Finding) (core.Finding, bool) {
	fStart, fEnd := f.StartLine, max(f.EndLine, f.StartLine)
	for _, c := range all {
		if c.Grade <= f.Grade || c.File != f.File {
			continue
		}
		cStart, cEnd := c.StartLine, max(c.EndLine, c.StartLine)
		if fStart <= cEnd && cStart <= fEnd {
			return c, true
		}
	}
	return core.Finding{}, false
}
