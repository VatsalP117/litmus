// Package eval is the offline eval harness behind `litmus eval` (SPEC 7,
// Phase 4): it materializes every case of a suite (synthetic traps and real
// historical PR replays, see internal/evalcase), runs the full review
// pipeline on it, scores the kept findings against ground truth, and writes a
// reproducible JSON + Markdown scorecard.
package eval

import (
	"sort"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/evalcase"
)

// DefaultTolerance is how many lines a finding may sit outside an expected
// line range and still match it.
const DefaultTolerance = 3

// ExpectResult is one expectation and whether a kept finding matched it.
type ExpectResult struct {
	evalcase.Expectation
	Matched   bool   `json:"matched"`
	FindingID string `json:"finding_id,omitempty"`
}

// FindingResult is one kept finding and its verdict against ground truth.
type FindingResult struct {
	ID         string  `json:"id"`
	Analyzer   string  `json:"analyzer"`
	Grade      string  `json:"grade"`
	Severity   string  `json:"severity"`
	File       string  `json:"file"`
	StartLine  int     `json:"start_line"`
	EndLine    int     `json:"end_line"`
	Title      string  `json:"title"`
	Confidence float64 `json:"confidence"`
	Unverified bool    `json:"unverified,omitempty"`
	// Correct is true when the finding matches some expectation.
	Correct bool `json:"correct"`
	// Reason explains a false positive.
	Reason string `json:"reason,omitempty"`
}

// Score is a case's confusion counts.
type Score struct {
	Expected int `json:"expected"`
	Caught   int `json:"caught"` // expectations matched (true positives)
	Missed   int `json:"missed"` // false negatives
	Findings int `json:"findings"`
	Correct  int `json:"correct"`         // findings matching an expectation
	FalsePos int `json:"false_positives"` // findings matching none
}

// Add accumulates o into s.
func (s *Score) Add(o Score) {
	s.Expected += o.Expected
	s.Caught += o.Caught
	s.Missed += o.Missed
	s.Findings += o.Findings
	s.Correct += o.Correct
	s.FalsePos += o.FalsePos
}

// Recall is caught/expected, nil when nothing was expected.
func (s Score) Recall() *float64 { return ratio(s.Caught, s.Expected) }

// Precision is correct/findings, nil when nothing was reported.
func (s Score) Precision() *float64 { return ratio(s.Correct, s.Findings) }

func ratio(a, b int) *float64 {
	if b == 0 {
		return nil
	}
	r := float64(a) / float64(b)
	return &r
}

// matches reports whether f satisfies e: same file, same analyzer and grade
// when the expectation names them, and line ranges within tol of each other.
// An expectation without a line matches anywhere in the file.
func matches(e evalcase.Expectation, f core.Finding, tol int) bool {
	if f.File != e.File {
		return false
	}
	if e.Analyzer != "" && f.Analyzer != e.Analyzer {
		return false
	}
	if e.Grade != "" && f.Grade.String() != e.Grade {
		return false
	}
	if e.Line == 0 {
		return true
	}
	eEnd := max(e.EndLine, e.Line)
	fStart, fEnd := f.StartLine, max(f.EndLine, f.StartLine)
	return fStart <= eEnd+tol && fEnd >= e.Line-tol
}

func distance(e evalcase.Expectation, f core.Finding) int {
	if e.Line == 0 {
		return 0
	}
	d := f.StartLine - e.Line
	if d < 0 {
		d = -d
	}
	return d
}

// ScoreCase matches kept findings to expectations. Each expectation is
// satisfied by at most one finding (the nearest unused one); a finding counts
// as correct if it matches any expectation, so two accurate comments on one
// bug are not penalized as false positives. dropped lists files whose
// findings the Skeptic should have dropped.
func ScoreCase(exp []evalcase.Expectation, dropped []string, findings []core.Finding, unverified []string, tol int) (Score, []ExpectResult, []FindingResult) {
	sorted := append([]core.Finding(nil), findings...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.StartLine != b.StartLine {
			return a.StartLine < b.StartLine
		}
		return a.ID < b.ID
	})
	used := make([]bool, len(sorted))
	ers := make([]ExpectResult, len(exp))
	for i, e := range exp {
		ers[i] = ExpectResult{Expectation: e}
		best := -1
		for j, f := range sorted {
			if used[j] || !matches(e, f, tol) {
				continue
			}
			if best < 0 || distance(e, f) < distance(e, sorted[best]) {
				best = j
			}
		}
		if best >= 0 {
			used[best] = true
			ers[i].Matched = true
			ers[i].FindingID = sorted[best].ID
		}
	}
	unv := map[string]bool{}
	for _, id := range unverified {
		unv[id] = true
	}
	drop := map[string]bool{}
	for _, f := range dropped {
		drop[f] = true
	}
	frs := make([]FindingResult, len(sorted))
	var s Score
	for j, f := range sorted {
		fr := FindingResult{
			ID: f.ID, Analyzer: f.Analyzer, Grade: f.Grade.String(), Severity: string(f.Severity),
			File: f.File, StartLine: f.StartLine, EndLine: f.EndLine, Title: f.Title,
			Confidence: f.Confidence, Unverified: unv[f.ID],
		}
		for _, e := range exp {
			if matches(e, f, tol) {
				fr.Correct = true
				break
			}
		}
		switch {
		case fr.Correct:
			s.Correct++
		case drop[f.File]:
			fr.Reason = "the Skeptic should have dropped this (intentional exception)"
			s.FalsePos++
		case len(exp) == 0:
			fr.Reason = "clean case: no finding expected"
			s.FalsePos++
		default:
			fr.Reason = "matches no expected finding"
			s.FalsePos++
		}
		frs[j] = fr
	}
	s.Findings = len(sorted)
	s.Expected = len(exp)
	for _, er := range ers {
		if er.Matched {
			s.Caught++
		}
	}
	s.Missed = s.Expected - s.Caught
	return s, ers, frs
}
