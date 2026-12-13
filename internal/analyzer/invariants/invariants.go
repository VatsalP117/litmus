// Package invariants implements the Statistical Deviant-Behavior Miner
// (SPEC 4, Priority 1): it mines call/guard patterns shared by sibling
// functions and flags changed functions that deviate from them.
//
// It is language-agnostic: all AST knowledge comes from LanguageAdapter.Symbols.
package invariants

import (
	"context"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
)

const Name = "invariants"

type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string                { return Name }
func (*Analyzer) Requires() []lang.Capability { return []lang.Capability{lang.CapSymbols} }

// PatternKind distinguishes guards (calls before the function's first return)
// from calls anywhere in the body.
type PatternKind string

const (
	KindGuard PatternKind = "guard"
	KindCall  PatternKind = "call"
)

// Pattern is one mined invariant.
type Pattern struct {
	Kind PatternKind
	Name string
}

// Baseline is the population of sibling functions a changed function is compared to.
type Baseline struct {
	Dir     string
	Members []lang.SymbolInfo
}

// Deviation is a changed function missing a pattern most of its siblings share.
type Deviation struct {
	Symbol     lang.SymbolInfo
	Pattern    Pattern
	Support    int // siblings exhibiting the pattern
	Population int // siblings considered
	Confidence float64
	Holders    []string // sibling files/functions holding the pattern
	Lacking    []string // siblings without it (the PR is not alone)
}

// Mine compares each changed symbol to its baseline and returns deviations.
// Pure, deterministic Go: this is what earns GradeObserved.
//
// A pattern P is an invariant of a baseline when support(P) >= minSupport and
// support(P)/|baseline| >= minConfidence. A changed symbol lacking an
// invariant is a deviation. When P is both a guard and a call invariant, only
// the guard deviation is reported (a guard is the stronger, more specific claim).
func Mine(changed []lang.SymbolInfo, base Baseline, minSupport int, minConfidence float64) []Deviation {
	n := len(base.Members)
	if n == 0 || n < minSupport {
		return nil
	}
	type stat struct {
		holders []string
	}
	counts := map[Pattern]*stat{}
	for _, m := range base.Members {
		label := path.Base(m.File) + ":" + m.Name
		seen := map[Pattern]bool{}
		for _, g := range m.Guards {
			seen[Pattern{KindGuard, g}] = true
		}
		for _, c := range m.Calls {
			seen[Pattern{KindCall, c}] = true
		}
		for p := range seen {
			if counts[p] == nil {
				counts[p] = &stat{}
			}
			counts[p].holders = append(counts[p].holders, label)
		}
	}

	var invariants []Pattern
	for p, s := range counts {
		if len(s.holders) >= minSupport && float64(len(s.holders))/float64(n) >= minConfidence {
			invariants = append(invariants, p)
		}
	}
	sort.Slice(invariants, func(i, j int) bool {
		if invariants[i].Kind != invariants[j].Kind {
			return invariants[i].Kind == KindGuard
		}
		return invariants[i].Name < invariants[j].Name
	})

	var out []Deviation
	for _, sym := range changed {
		has := map[Pattern]bool{}
		for _, g := range sym.Guards {
			has[Pattern{KindGuard, g}] = true
		}
		for _, c := range sym.Calls {
			has[Pattern{KindCall, c}] = true
		}
		reportedGuard := map[string]bool{}
		for _, p := range invariants {
			if has[p] {
				continue
			}
			// A guard deviation subsumes the call deviation for the same name.
			// Note a guard invariant still fires when the symbol calls the
			// name only after its first return (too late to guard anything).
			if p.Kind == KindCall && reportedGuard[p.Name] {
				continue
			}
			holders := counts[p].holders
			sort.Strings(holders)
			out = append(out, Deviation{
				Symbol:     sym,
				Pattern:    p,
				Support:    len(holders),
				Population: n,
				Confidence: float64(len(holders)) / float64(n),
				Holders:    holders,
				Lacking:    lacking(base.Members, p),
			})
			if p.Kind == KindGuard {
				reportedGuard[p.Name] = true
			}
		}
	}
	return out
}

func lacking(members []lang.SymbolInfo, p Pattern) []string {
	var out []string
	for _, m := range members {
		list := m.Calls
		if p.Kind == KindGuard {
			list = m.Guards
		}
		found := false
		for _, x := range list {
			if x == p.Name {
				found = true
				break
			}
		}
		if !found {
			out = append(out, path.Base(m.File)+":"+m.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Run implements analyzer.Analyzer.
//
// Baseline construction: siblings are the other source files in the same
// directory as a changed file. Files changed by the PR are excluded from every
// baseline, so the norm is mined from pre-existing code only and a PR cannot
// dilute (or establish) the invariant it is being checked against.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	cfg := rc.Config.Analyzers.Invariants
	changedSet := map[string]bool{}
	diffByPath := map[string]core.FileDiff{}
	byDir := map[string][]string{}
	for _, d := range rc.Diffs {
		if d.IsDeleted {
			continue
		}
		changedSet[d.Path] = true
		diffByPath[d.Path] = d
		dir := path.Dir(d.Path)
		byDir[dir] = append(byDir[dir], d.Path)
	}

	var findings []core.Finding
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	for _, dir := range dirs {
		changedFiles := byDir[dir]
		siblings, err := siblingFiles(rc.RepoRoot, dir, changedFiles, changedSet)
		if err != nil {
			return findings, fmt.Errorf("invariants: list %s: %w", dir, err)
		}
		start := time.Now()
		resp, err := rc.Lang.Symbols(ctx, lang.SymbolsRequest{
			RepoRoot:     rc.RepoRoot,
			ChangedFiles: changedFiles,
			SiblingFiles: siblings,
		})
		if err != nil {
			return findings, fmt.Errorf("invariants: symbols for %s: %w", dir, err)
		}

		var changed []lang.SymbolInfo
		base := Baseline{Dir: dir}
		for _, s := range resp.Symbols {
			if !s.Exported {
				continue
			}
			if changedSet[s.File] {
				if git.TouchesRange(diffByPath[s.File], s.StartLine, s.EndLine) {
					changed = append(changed, s)
				}
				continue
			}
			base.Members = append(base.Members, s)
		}
		devs := Mine(changed, base, cfg.MinSupport, cfg.MinConfidence)
		if rc.Trace != nil {
			rc.Trace.Record("analyzer", Name, "mined directory", time.Since(start), map[string]any{
				"dir":             dir,
				"changed_files":   changedFiles,
				"sibling_files":   siblings,
				"baseline_size":   len(base.Members),
				"changed_symbols": len(changed),
				"deviations":      len(devs),
				"min_support":     cfg.MinSupport,
				"min_confidence":  cfg.MinConfidence,
			})
		}
		for _, d := range devs {
			findings = append(findings, toFinding(d, dir))
		}
	}
	return findings, nil
}

func siblingFiles(repoRoot, dir string, changed []string, changedSet map[string]bool) ([]string, error) {
	entries, err := os.ReadDir(path.Join(repoRoot, dir))
	if err != nil {
		return nil, err
	}
	exts := map[string]bool{}
	for _, c := range changed {
		exts[path.Ext(c)] = true
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		rel := path.Join(dir, e.Name())
		if changedSet[rel] || !exts[path.Ext(e.Name())] || isTestOrDecl(e.Name()) {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

func isTestOrDecl(name string) bool {
	return strings.HasSuffix(name, ".d.ts") || strings.Contains(name, ".test.") || strings.Contains(name, ".spec.")
}

func toFinding(d Deviation, dir string) core.Finding {
	where, sev := "somewhere in their body", core.SeverityMedium
	if d.Pattern.Kind == KindGuard {
		where, sev = "before their first return", core.SeverityHigh
	}
	ratio := fmt.Sprintf("%d/%d", d.Support, d.Population)
	title := fmt.Sprintf("%s does not call %s() unlike %s sibling functions", d.Symbol.Name, d.Pattern.Name, ratio)
	body := fmt.Sprintf("%s of the pre-existing exported functions in %s/ call `%s()` %s; `%s` does not.",
		ratio, dir, d.Pattern.Name, where, d.Symbol.Name)
	if len(d.Lacking) > 0 {
		body += fmt.Sprintf(" Other exceptions: %s.", strings.Join(d.Lacking, ", "))
	}
	proof := fmt.Sprintf("%s pattern `%s` held by %s sibling functions in %s/ (support=%d, confidence=%.2f): %s",
		d.Pattern.Kind, d.Pattern.Name, ratio, dir, d.Support, d.Confidence, strings.Join(d.Holders, ", "))
	return core.Finding{
		ID:         fmt.Sprintf("invariants:%s:%s:%s:%s", d.Symbol.File, d.Symbol.Name, d.Pattern.Kind, d.Pattern.Name),
		Analyzer:   Name,
		Grade:      core.GradeObserved, // deterministic statistical anomaly
		Severity:   sev,
		File:       d.Symbol.File,
		StartLine:  d.Symbol.StartLine,
		EndLine:    d.Symbol.EndLine,
		Title:      title,
		Body:       body,
		Proof:      proof,
		Confidence: d.Confidence,
	}
}
