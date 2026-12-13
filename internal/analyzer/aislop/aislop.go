// Package aislop implements the AI-slop & test-gaming detector (SPEC 4,
// Phase 5): disabled tests, weakened assertions, swallowed errors, utilities
// re-implemented next to an existing export, and options or members the
// installed type declarations do not have.
//
// The language adapter reports raw facts about the lines a change added
// (lang.SlopScanner); this package alone decides which facts become findings
// and stamps their grades. No LLM is involved.
package aislop

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
)

const Name = "aislop"

type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string                { return Name }
func (*Analyzer) Requires() []lang.Capability { return []lang.Capability{lang.CapSlop} }

// rule is how one signal kind becomes a finding.
type rule struct {
	grade    core.EvidenceGrade
	severity core.Severity
	title    func(s lang.SlopSignal) string
}

// rules: unknown_api is a type-checker verdict against the installed
// declarations (the same kind of objective check openpr relies on), so it is
// PROVEN. The others are deterministic AST facts whose intent the Skeptic may
// still question, so they are OBSERVED.
var rules = map[string]rule{
	lang.SlopUnknownAPI: {core.GradeProven, core.SeverityHigh, func(s lang.SlopSignal) string {
		return fmt.Sprintf("`%s` is not declared by the installed library types", s.Symbol)
	}},
	lang.SlopSkipAdded: {core.GradeObserved, core.SeverityHigh, func(s lang.SlopSignal) string {
		if s.Symbol != "" {
			return fmt.Sprintf("Test %q is disabled by this change", s.Symbol)
		}
		return "A test is disabled by this change"
	}},
	lang.SlopSwallowedAssertion: {core.GradeObserved, core.SeverityHigh, func(lang.SlopSignal) string {
		return "A catch block swallows this test's assertion failures"
	}},
	lang.SlopAssertionWeakened: {core.GradeObserved, core.SeverityMedium, func(s lang.SlopSignal) string {
		return fmt.Sprintf("Test %q asserts less than it did before", s.Symbol)
	}},
	lang.SlopSwallowedError: {core.GradeObserved, core.SeverityMedium, func(lang.SlopSignal) string {
		return "New catch handler silently discards the error"
	}},
	lang.SlopReinventedUtility: {core.GradeObserved, core.SeverityLow, func(s lang.SlopSignal) string {
		return fmt.Sprintf("`%s` duplicates an existing exported utility", s.Symbol)
	}},
}

// Run implements analyzer.Analyzer.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	scanner, ok := rc.Lang.(lang.SlopScanner)
	if !ok {
		record(rc, "skipped", 0, map[string]any{"reason": "adapter is not a SlopScanner"})
		return nil, nil
	}
	start := time.Now()
	baseRev := baseRevision(ctx, rc)
	req := lang.SlopRequest{RepoRoot: rc.RepoRoot}
	for _, d := range rc.Diffs {
		if d.IsDeleted {
			continue
		}
		added := git.AddedLines(d)
		if len(added) == 0 {
			continue
		}
		f := lang.SlopFile{Path: d.Path, ChangedLines: added}
		if baseRev != "" && !d.IsNew {
			old := d.Path
			if d.OldPath != "" {
				old = d.OldPath
			}
			src, found, err := git.ShowFile(ctx, rc.RepoRoot, baseRev, old)
			if err != nil {
				return nil, fmt.Errorf("aislop: base of %s: %w", d.Path, err)
			}
			if found {
				f.BaseSrc = &src
			}
		}
		req.Files = append(req.Files, f)
	}
	if len(req.Files) == 0 {
		return nil, nil
	}
	res, err := scanner.SlopScan(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("aislop: scan: %w", err)
	}
	var (
		findings []core.Finding
		kinds    = map[string]int{}
	)
	for _, s := range res.Signals {
		kinds[s.Kind]++
		f, ok := toFinding(s)
		if !ok {
			record(rc, "unknown signal ignored", 0, map[string]any{"kind": s.Kind, "file": s.File})
			continue
		}
		findings = append(findings, f)
	}
	record(rc, "scanned", time.Since(start), map[string]any{
		"files": res.Stats.Files, "indexed_files": res.Stats.IndexedFiles, "base": baseRev, "signals": kinds,
	})
	return findings, nil
}

// baseRevision is the merge base the diff was computed against, or "" when
// the review has no git base (e.g. `check --files`).
func baseRevision(ctx context.Context, rc *analyzer.ReviewContext) string {
	if rc.BaseRef == "" || rc.HeadRef == "" || strings.HasPrefix(rc.BaseRef, "(") {
		return ""
	}
	head, err := git.RevParse(ctx, rc.RepoRoot, rc.HeadRef)
	if err != nil {
		return ""
	}
	mb, err := git.MergeBase(ctx, rc.RepoRoot, rc.BaseRef, head)
	if err != nil {
		return ""
	}
	return mb
}

// toFinding grades a signal; unknown kinds are dropped (ok=false), so a
// plugin can never introduce a finding class or grade on its own.
func toFinding(s lang.SlopSignal) (core.Finding, bool) {
	r, ok := rules[s.Kind]
	if !ok || s.File == "" || s.Line < 1 {
		return core.Finding{}, false
	}
	end := max(s.EndLine, s.Line)
	anchor := s.Symbol
	if anchor == "" || s.Kind == lang.SlopSwallowedError || s.Kind == lang.SlopUnknownAPI {
		anchor = fmt.Sprintf("%s@%d", anchor, s.Line)
	}
	f := core.Finding{
		ID:         fmt.Sprintf("%s:%s:%s:%s", Name, s.Kind, s.File, anchor),
		Analyzer:   Name,
		Grade:      r.grade,
		Severity:   r.severity,
		File:       s.File,
		StartLine:  s.Line,
		EndLine:    end,
		Title:      r.title(s),
		Body:       s.Message,
		Proof:      s.Evidence,
		Confidence: 1,
	}
	if s.Related != nil {
		f.Proof += fmt.Sprintf("\nsee %s:%d", s.Related.File, s.Related.Line)
	}
	if fx := s.Fix; fx != nil && fx.StartLine == s.Line && fx.EndLine == end {
		f.Suggestion, f.ReplacesLines = fx.Replacement, true
	} else if s.Kind == lang.SlopReinventedUtility {
		if i := strings.Index(s.Evidence, "\nimport "); i >= 0 {
			f.Suggestion = strings.TrimSpace(s.Evidence[i+1:])
		}
	}
	return f, true
}

func record(rc *analyzer.ReviewContext, msg string, d time.Duration, meta map[string]any) {
	if rc.Trace != nil {
		rc.Trace.Record("analyzer", Name, msg, d, meta)
	}
}
