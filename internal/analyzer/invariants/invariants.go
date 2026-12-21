package invariants

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/lang"
)

// Analyzer implements Priority 1: Statistical Deviant-Behavior Mining (zero-config AST invariants).
// INVARIANT: Stamps core.GradeObserved deterministically based on sibling frequency math.
type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (a *Analyzer) Name() string { return "invariants" }

func (a *Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapSymbols}
}

func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if !rc.Config.Analyzers.Invariants.Enabled {
		return nil, nil
	}
	start := time.Now()

	minSupport := rc.Config.Analyzers.Invariants.MinSupport
	if minSupport <= 0 {
		minSupport = 4
	}
	minConfidence := rc.Config.Analyzers.Invariants.MinConfidence
	if minConfidence <= 0 {
		minConfidence = 0.85
	}

	changedSet := make(map[string]bool)
	var changedFiles []string
	siblingSet := make(map[string]bool)

	for _, fd := range rc.Diffs {
		if fd.IsDeleted || !isCodeFile(fd.Path) || isTestFile(fd.Path) {
			continue
		}
		norm := filepath.ToSlash(fd.Path)
		if !changedSet[norm] {
			changedSet[norm] = true
			changedFiles = append(changedFiles, norm)
		}

		// Discover sibling files in the same directory.
		dir := filepath.Dir(filepath.Join(rc.RepoRoot, filepath.FromSlash(norm)))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			sibAbs := filepath.Join(dir, e.Name())
			sibRel, err := filepath.Rel(rc.RepoRoot, sibAbs)
			if err != nil {
				continue
			}
			sibRel = filepath.ToSlash(sibRel)
			if !isCodeFile(sibRel) || isTestFile(sibRel) {
				continue
			}
			siblingSet[sibRel] = true
		}
	}

	if len(changedFiles) == 0 {
		return nil, nil
	}

	var siblingFiles []string
	for s := range siblingSet {
		if !changedSet[s] {
			siblingFiles = append(siblingFiles, s)
		}
	}
	sort.Strings(changedFiles)
	sort.Strings(siblingFiles)

	symResp, err := rc.Lang.Symbols(ctx, lang.SymbolsRequest{
		RepoRoot:     rc.RepoRoot,
		ChangedFiles: changedFiles,
		SiblingFiles: siblingFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("invariants: extract symbols: %w", err)
	}

	// Group exported/handler symbols by directory.
	byDir := make(map[string][]lang.SymbolInfo)
	for _, sym := range symResp.Symbols {
		if !sym.Exported && sym.Kind != "route" && sym.Kind != "handler" {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(sym.File))
		byDir[dir] = append(byDir[dir], sym)
	}

	var findings []core.Finding
	seq := 0

	for _, file := range changedFiles {
		dir := filepath.ToSlash(filepath.Dir(file))
		dirSyms := byDir[dir]
		if len(dirSyms) == 0 {
			continue
		}

		// Partition into target symbols (in this file) vs sibling baseline symbols.
		var targetSyms []lang.SymbolInfo
		var unchangedSiblings []lang.SymbolInfo
		var allOtherSiblings []lang.SymbolInfo
		for _, sym := range dirSyms {
			if sym.File == file {
				targetSyms = append(targetSyms, sym)
			} else {
				allOtherSiblings = append(allOtherSiblings, sym)
				if !changedSet[sym.File] {
					unchangedSiblings = append(unchangedSiblings, sym)
				}
			}
		}

		// Prefer unchanged codebase siblings as the convention baseline when enough exist;
		// fall back to all other sibling files in the directory (e.g. standalone directory checks).
		baseline := unchangedSiblings
		if len(baseline) < minSupport {
			baseline = allOtherSiblings
		}
		if len(baseline) < minSupport {
			continue
		}

		// Count frequency of each guard across distinct baseline symbols.
		guardSupport := make(map[string]int)
		guardExamples := make(map[string][]string)
		for _, sib := range baseline {
			seenGuard := make(map[string]bool)
			for _, g := range sib.Guards {
				if !seenGuard[g] {
					seenGuard[g] = true
					guardSupport[g]++
					guardExamples[g] = append(guardExamples[g], filepath.Base(sib.File))
				}
			}
		}

		// Deterministic guard ordering.
		guards := make([]string, 0, len(guardSupport))
		for g := range guardSupport {
			guards = append(guards, g)
		}
		sort.Strings(guards)

		for _, target := range targetSyms {
			for _, guard := range guards {
				support := guardSupport[guard]
				total := len(baseline)
				conf := float64(support) / float64(total)
				if support < minSupport || conf < minConfidence {
					continue
				}
				if slices.Contains(target.Guards, guard) || slices.Contains(target.Calls, guard) {
					continue
				}

				seq++
				sev := core.SeverityMedium
				if isSecurityGuard(guard) {
					sev = core.SeverityHigh
				}
				examples := guardExamples[guard]
				sort.Strings(examples)
				if len(examples) > 4 {
					examples = examples[:4]
				}

				proof := fmt.Sprintf("%d/%d (%.0f%%) sibling %ss in %s/ call %s() (e.g. %s)",
					support, total, conf*100, target.Kind, dir, guard, strings.Join(examples, ", "))

				findings = append(findings, core.Finding{
					ID:         fmt.Sprintf("inv-%d", seq),
					Analyzer:   a.Name(),
					Grade:      core.GradeObserved, // Deterministic Go statistical observation
					Severity:   sev,
					File:       target.File,
					StartLine:  target.StartLine,
					EndLine:    target.EndLine,
					Title:      fmt.Sprintf("Missing sibling invariant `%s()` in `%s`", guard, target.Name),
					Body:       fmt.Sprintf("`%s` in `%s` omits `%s()`, unlike almost all sibling handlers in `%s/`. Verify whether this omission is intentional or a missing guard.", target.Name, target.File, guard, dir),
					Proof:      proof,
					Confidence: conf,
				})
			}
		}
	}

	if rc.Trace != nil {
		rc.Trace.Record("analyzer", a.Name(), "completed sibling invariant mining", time.Since(start), map[string]any{
			"changed_files": len(changedFiles),
			"sibling_files": len(siblingFiles),
			"findings":      len(findings),
		})
	}
	return findings, nil
}

func isCodeFile(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".ts" || ext == ".tsx" || ext == ".js" || ext == ".jsx" || ext == ".mts" || ext == ".mjs"
}

func isTestFile(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	return strings.HasSuffix(base, ".d.ts") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.")
}

func isSecurityGuard(name string) bool {
	low := strings.ToLower(name)
	for _, kw := range []string{"auth", "perm", "role", "verify", "token", "csrf", "session", "admin", "guard", "acl"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
