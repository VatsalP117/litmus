// Package openpr implements the Open-PR Semantic Collision Oracle (SPEC 4,
// Priority 2): it speculatively merges the change under review with each
// other open PR in an ephemeral worktree and typechecks the result. A merge
// that git calls clean but that fails to typecheck, with errors neither side
// has on its own, is a proven collision: whichever PR lands second breaks the
// base branch.
//
// Language-agnostic: type checking goes through LanguageAdapter.Typecheck.
package openpr

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
)

const Name = "openpr"

// maxListedDiagnostics bounds the errors quoted in a finding's proof.
const maxListedDiagnostics = 5

type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string                { return Name }
func (*Analyzer) Requires() []lang.Capability { return []lang.Capability{lang.CapTypecheck} }

// Run implements analyzer.Analyzer.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	cfg := rc.Config.Analyzers.OpenPR
	if rc.OpenPRs == nil || rc.Worktrees == nil || cfg.MaxOpenPRs == 0 {
		record(rc, "skipped", 0, map[string]any{"reason": "no open-PR source or worktree pool"})
		return nil, nil
	}
	head, err := git.RevParse(ctx, rc.RepoRoot, rc.HeadRef)
	if err != nil {
		return nil, fmt.Errorf("openpr: %w", err)
	}
	prs, err := rc.OpenPRs.OpenPRs(ctx)
	if err != nil {
		return nil, fmt.Errorf("openpr: list open PRs: %w", err)
	}
	candidates := Rank(prs, changedPaths(rc.Diffs), head)
	if len(candidates) > cfg.MaxOpenPRs {
		candidates = candidates[:cfg.MaxOpenPRs]
	}
	labels := make([]string, len(candidates))
	for i, pr := range candidates {
		labels[i] = pr.Label()
	}
	record(rc, "selected open PRs", 0, map[string]any{"listed": len(prs), "selected": labels, "head": head})
	if len(candidates) == 0 {
		return nil, nil
	}

	c := &checker{rc: rc, timeout: time.Duration(cfg.TimeoutSec) * time.Second, cache: map[string]*lang.CheckResult{},
		lines: git.NewLineMap(rc.Diffs), changed: map[string]bool{}}
	for _, p := range changedPaths(rc.Diffs) {
		c.changed[p] = true
	}
	headRes, err := c.typecheckRev(ctx, head)
	if err != nil {
		return nil, fmt.Errorf("openpr: typecheck head: %w", err)
	}

	var (
		findings []core.Finding
		errs     []error
	)
	for _, pr := range candidates {
		f, err := c.check(ctx, pr, head, headRes)
		if err != nil {
			if ctx.Err() != nil {
				return findings, fmt.Errorf("openpr: %w", ctx.Err())
			}
			record(rc, "open PR check failed", 0, map[string]any{"pr": pr.Label(), "error": err.Error()})
			errs = append(errs, fmt.Errorf("%s: %w", pr.Label(), err))
			continue
		}
		if f != nil {
			findings = append(findings, *f)
		}
	}
	if len(errs) > 0 {
		return findings, fmt.Errorf("openpr: %w", errors.Join(errs...))
	}
	return findings, nil
}

type checker struct {
	rc      *analyzer.ReviewContext
	timeout time.Duration
	cache   map[string]*lang.CheckResult // by commit SHA
	lines   *git.LineMap
	changed map[string]bool
}

func (c *checker) check(ctx context.Context, pr core.PullRequest, head string, headRes *lang.CheckResult) (*core.Finding, error) {
	start := time.Now()
	if err := c.rc.OpenPRs.Fetch(ctx, pr); err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if contained, err := git.IsAncestor(ctx, c.rc.RepoRoot, pr.HeadSHA, head); err != nil {
		return nil, err
	} else if contained {
		record(c.rc, "open PR already contained in head", 0, map[string]any{"pr": pr.Label()})
		return nil, nil
	}

	merged, mr, err := c.mergeAndCheck(ctx, head, pr.HeadSHA)
	if err != nil {
		return nil, err
	}
	c.rc.Stats.Update(func(s *core.ReviewStats) { s.OpenPRsChecked++ })
	meta := map[string]any{"pr": pr.Label(), "sha": pr.HeadSHA}
	if !mr.Clean {
		// A text conflict is git's to report; it is not a semantic collision.
		meta["conflicts"] = mr.Conflicts
		record(c.rc, "text merge conflict", time.Since(start), meta)
		return nil, nil
	}
	if merged.Passed {
		record(c.rc, "clean merge typechecks", time.Since(start), meta)
		return nil, nil
	}

	other, err := c.typecheckRev(ctx, pr.HeadSHA)
	if err != nil {
		return nil, fmt.Errorf("typecheck %s: %w", pr.Label(), err)
	}
	fresh, proven := NewErrors(merged, headRes, other)
	meta["head_passed"], meta["pr_passed"], meta["merged_errors"], meta["new_errors"] =
		headRes.Passed, other.Passed, len(merged.Diagnostics), len(fresh)
	if !proven {
		record(c.rc, "merge fails typecheck, but not because of the merge", time.Since(start), meta)
		return nil, nil
	}
	record(c.rc, "semantic collision", time.Since(start), meta)
	f := c.finding(pr, head, headRes, other, merged, fresh)
	return &f, nil
}

// mergeAndCheck merges rev into a fresh worktree of head and typechecks it
// when the merge is clean. The worktree is released before returning.
func (c *checker) mergeAndCheck(ctx context.Context, head, rev string) (*lang.CheckResult, *git.MergeResult, error) {
	wt, err := c.rc.Worktrees.Acquire(ctx, head)
	if err != nil {
		return nil, nil, err
	}
	defer wt.Release()
	mr, err := wt.Merge(ctx, rev)
	if err != nil || !mr.Clean {
		return nil, mr, err
	}
	res, err := c.typecheck(ctx, wt.Dir)
	return res, mr, err
}

func (c *checker) typecheckRev(ctx context.Context, sha string) (*lang.CheckResult, error) {
	if r, ok := c.cache[sha]; ok {
		return r, nil
	}
	wt, err := c.rc.Worktrees.Acquire(ctx, sha)
	if err != nil {
		return nil, err
	}
	defer wt.Release()
	r, err := c.typecheck(ctx, wt.Dir)
	if err != nil {
		return nil, err
	}
	c.cache[sha] = r
	return r, nil
}

func (c *checker) typecheck(ctx context.Context, dir string) (*lang.CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	start := time.Now()
	r, err := c.rc.Lang.Typecheck(ctx, dir)
	if err != nil {
		return nil, err
	}
	record(c.rc, "typecheck", time.Since(start), map[string]any{"passed": r.Passed, "errors": len(r.Diagnostics)})
	return r, nil
}

// NewErrors returns the merged tree's errors that neither side has alone,
// comparing (file, code, message) multisets so shifted line numbers do not
// matter. proven is true when the merge itself introduced a failure: there are
// new errors or, for adapters without structured diagnostics, both sides pass
// alone while the merge fails.
func NewErrors(merged, head, other *lang.CheckResult) (fresh []lang.Diagnostic, proven bool) {
	if merged.Passed {
		return nil, false
	}
	if len(merged.Diagnostics) == 0 {
		return nil, head.Passed && other.Passed
	}
	key := func(d lang.Diagnostic) string { return fmt.Sprintf("%s\x00%d\x00%s", d.File, d.Code, d.Message) }
	count := func(r *lang.CheckResult) map[string]int {
		m := map[string]int{}
		for _, d := range r.Diagnostics {
			m[key(d)]++
		}
		return m
	}
	hc, oc := count(head), count(other)
	if !head.Passed && len(head.Diagnostics) == 0 || !other.Passed && len(other.Diagnostics) == 0 {
		return nil, false // a side failed without details: cannot attribute
	}
	seen := map[string]int{}
	for _, d := range merged.Diagnostics {
		k := key(d)
		seen[k]++
		if seen[k] > max(hc[k], oc[k]) {
			fresh = append(fresh, d)
		}
	}
	return fresh, len(fresh) > 0
}

// Rank orders candidate PRs by how much they overlap with the change under
// review (shared files first, then shared directories), newest first on ties.
// The change itself (head) and PRs without a head SHA are excluded.
func Rank(prs []core.PullRequest, changed []string, head string) []core.PullRequest {
	files, dirs := map[string]bool{}, map[string]bool{}
	for _, f := range changed {
		files[f] = true
		dirs[path.Dir(f)] = true
	}
	type scored struct {
		pr    core.PullRequest
		score int
	}
	var out []scored
	for _, pr := range prs {
		if pr.HeadSHA == "" || pr.HeadSHA == head {
			continue
		}
		s := 0
		for _, f := range pr.Files {
			if files[f] {
				s += 100
			}
			if dirs[path.Dir(f)] {
				s++
			}
		}
		out = append(out, scored{pr, s})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		if out[i].pr.Number != out[j].pr.Number {
			return out[i].pr.Number > out[j].pr.Number
		}
		return out[i].pr.Ref < out[j].pr.Ref
	})
	res := make([]core.PullRequest, len(out))
	for i, s := range out {
		res[i] = s.pr
	}
	return res
}

func changedPaths(diffs []core.FileDiff) []string {
	var out []string
	for _, d := range diffs {
		out = append(out, d.Path)
		if d.OldPath != "" {
			out = append(out, d.OldPath)
		}
	}
	return out
}

// anchor picks where to attach the finding: a location (error site or a
// related one, such as the declaration a broken call refers to) on a line this
// change added, else in a file it changed, else the first error site.
func (c *checker) anchor(fresh []lang.Diagnostic) lang.Location {
	var inChanged, first *lang.Location
	for _, d := range fresh {
		locs := []lang.Location{{File: d.File, Line: d.Line, Column: d.Column}}
		locs = append(locs, d.Related...)
		for i := range locs {
			l := locs[i]
			if l.File == "" || l.Line < 1 {
				continue
			}
			if c.lines.Added(l.File, l.Line) {
				return l
			}
			if inChanged == nil && c.changed[l.File] {
				inChanged = &l
			}
			if first == nil {
				first = &l
			}
		}
	}
	switch {
	case inChanged != nil:
		return *inChanged
	case first != nil:
		return *first
	}
	return lang.Location{}
}

func (c *checker) finding(pr core.PullRequest, head string, headRes, other, merged *lang.CheckResult, fresh []lang.Diagnostic) core.Finding {
	at := c.anchor(fresh)
	who := pr.Label()
	if pr.Title != "" {
		who += fmt.Sprintf(" (%q)", pr.Title)
	}
	n := len(fresh)
	if n == 0 {
		n = len(merged.Diagnostics)
	}
	var body string
	if headRes.Passed && other.Passed {
		body = fmt.Sprintf("This change and open PR %s merge without a text conflict and each typechecks on its own, "+
			"but the merged tree does not (%s). Whichever lands second will break the base branch.", who, plural(n, "type error"))
	} else {
		body = fmt.Sprintf("This change and open PR %s merge without a text conflict, but the merged tree has %s "+
			"that neither branch has on its own. Whichever lands second will break the base branch.", who, plural(n, "new type error"))
	}
	if len(fresh) > 0 {
		d := fresh[0]
		body += fmt.Sprintf(" First error: `%s` at %s:%d.", d.Message, d.File, d.Line)
	}
	body += fmt.Sprintf(" Coordinate with %s: rebase one onto the other and fix the conflicting usage.", pr.Label())

	var proof strings.Builder
	fmt.Fprintf(&proof, "git merge --no-commit --no-ff %s into %s: clean (no text conflicts)\n", short(pr.HeadSHA), short(head))
	fmt.Fprintf(&proof, "typecheck head %s: %s\n", short(head), status(headRes))
	fmt.Fprintf(&proof, "typecheck %s %s: %s\n", pr.Label(), short(pr.HeadSHA), status(other))
	fmt.Fprintf(&proof, "typecheck merge: %s introduced by the merge", plural(n, "error"))
	for i, d := range fresh {
		if i == maxListedDiagnostics {
			fmt.Fprintf(&proof, "\n  ... and %d more", len(fresh)-i)
			break
		}
		fmt.Fprintf(&proof, "\n  %s:%d:%d TS%d %s", d.File, d.Line, d.Column, d.Code, d.Message)
		for _, r := range d.Related {
			fmt.Fprintf(&proof, "\n    related %s:%d:%d %s", r.File, r.Line, r.Column, r.Message)
		}
	}
	if len(fresh) == 0 && merged.Output != "" {
		fmt.Fprintf(&proof, "\n%s", truncate(merged.Output, 1500))
	}

	idKey := "typecheck"
	if len(fresh) > 0 {
		idKey = fmt.Sprintf("%s:%d", fresh[0].File, fresh[0].Code)
	}
	return core.Finding{
		ID:         fmt.Sprintf("openpr:%s:%s", pr.Label(), idKey),
		Analyzer:   Name,
		Grade:      core.GradeProven, // objective execution result: the merged tree fails to typecheck
		Severity:   core.SeverityHigh,
		File:       at.File,
		StartLine:  at.Line,
		EndLine:    at.Line,
		Title:      fmt.Sprintf("Clean merge with open PR %s fails typecheck", pr.Label()),
		Body:       body,
		Proof:      proof.String(),
		Confidence: 1,
	}
}

func status(r *lang.CheckResult) string {
	if r.Passed {
		return "pass"
	}
	return fmt.Sprintf("fail (%s, pre-existing)", plural(len(r.Diagnostics), "error"))
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func record(rc *analyzer.ReviewContext, msg string, d time.Duration, meta map[string]any) {
	if rc.Trace != nil {
		rc.Trace.Record("analyzer", Name, msg, d, meta)
	}
}
