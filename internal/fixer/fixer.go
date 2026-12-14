// Package fixer turns one Litmus finding into a verified patch (the
// `@litmus fix` command, SPEC 7 Phase 5).
//
// Candidates come from the finding itself (an applicable suggestion or a
// verified test file) and, when an LLM is configured, from the strong model.
// No candidate is trusted: each is committed in an ephemeral worktree of the
// PR head and must pass three deterministic gates before it is offered:
//
//  1. typecheck: no type errors that head does not already have;
//  2. tests: the tests related to the touched files pass;
//  3. re-check: re-running the finding's analyzer on the patched commit no
//     longer reproduces the finding (INFERRED findings cannot be re-checked
//     by execution; their patches pass on gates 1-2 only, and say so).
package fixer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/openpr"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/review"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// Options configures one fix.
type Options struct {
	RepoDir    string // the reviewed directory (a git checkout with the PR's commits)
	Base, Head string // the PR's base and head commits
	Finding    core.Finding
	ConfigPath string // optional; default <RepoDir>/.litmus.yaml

	// Provider drafts patches when the finding carries none; nil disables.
	Provider llm.Provider
	// MaxLLMAttempts bounds LLM drafts (default 2); each sees why the last failed.
	MaxLLMAttempts int
	// OpenPRs is needed to re-check openpr findings.
	OpenPRs analyzer.PRSource
	// TestTimeout bounds each related-test run (default 3m).
	TestTimeout   time.Duration
	PluginCommand []string
	Trace         *trace.Recorder // optional
	Log           io.Writer       // optional
}

// Candidate is a proposed patch: full new contents of files, by path
// relative to the reviewed directory.
type Candidate struct {
	Source  string // suggestion | suggested-file | llm
	Summary string
	Files   map[string]string
}

// Check is one verification gate's outcome.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Attempt is one verified (or rejected) candidate.
type Attempt struct {
	Source  string  `json:"source"`
	Summary string  `json:"summary"`
	OK      bool    `json:"ok"`
	Reason  string  `json:"reason,omitempty"` // why it was rejected
	Checks  []Check `json:"checks"`
	Commit  string  `json:"commit,omitempty"` // the patched commit (parent: Head)
	Diff    string  `json:"diff,omitempty"`   // repo-root relative, for `git apply`
	Files   []string
}

// Result reports every attempt; Fixed is set when one passed all gates.
type Result struct {
	Fixed    bool
	Winner   *Attempt
	Attempts []Attempt
	CostUSD  float64
}

// ErrNoCandidate means there was nothing to try (no suggestion, no LLM).
var ErrNoCandidate = errors.New("fixer: the finding has no applicable patch and no LLM is configured")

// Fix proposes and verifies patches for opt.Finding.
func Fix(ctx context.Context, opt Options) (*Result, error) {
	logw := opt.Log
	if logw == nil {
		logw = io.Discard
	}
	rec := opt.Trace
	if rec == nil {
		rec = trace.NewRecorder()
	}
	if opt.MaxLLMAttempts <= 0 {
		opt.MaxLLMAttempts = 2
	}
	if opt.TestTimeout <= 0 {
		opt.TestTimeout = 3 * time.Minute
	}
	repo, err := filepath.Abs(opt.RepoDir)
	if err != nil {
		return nil, fmt.Errorf("fixer: %w", err)
	}
	opt.RepoDir = repo
	var cfg config.Config
	if opt.ConfigPath != "" {
		cfg, err = config.Load(opt.ConfigPath)
	} else {
		cfg, _, err = config.LoadForRepo(repo)
	}
	if err != nil {
		return nil, err
	}

	candidates, err := Deterministic(ctx, repo, opt.Head, opt.Finding)
	if err != nil {
		return nil, err
	}
	var metered *llm.Metered
	if opt.Provider != nil {
		metered = llm.NewMetered(opt.Provider, cfg.LLM.MaxCostUSD, rec)
		metered.SetMinOutputTokens(cfg.LLM.MaxOutputTokens)
	}
	if len(candidates) == 0 && metered == nil {
		return nil, ErrNoCandidate
	}

	pool, err := git.NewPool(ctx, repo, 2)
	if err != nil {
		return nil, fmt.Errorf("fixer: %w", err)
	}
	defer pool.Close()
	adapter, stop, err := review.StartAdapter(ctx, opt.PluginCommand, repo, rec)
	if err != nil {
		return nil, fmt.Errorf("fixer: language adapter: %w", err)
	}
	defer stop()

	v := &verifier{opt: opt, cfg: cfg, pool: pool, lang: adapter, rec: rec, log: logw}
	if err := v.baseline(ctx); err != nil {
		return nil, err
	}
	res := &Result{}
	try := func(c Candidate) bool {
		a := v.verify(ctx, c)
		res.Attempts = append(res.Attempts, a)
		rec.Record("fix", "fixer", "attempt", 0, map[string]any{
			"source": a.Source, "ok": a.OK, "reason": a.Reason, "checks": a.Checks, "files": a.Files,
		})
		if a.OK {
			res.Fixed, res.Winner = true, &res.Attempts[len(res.Attempts)-1]
		}
		return a.OK
	}
	for _, c := range candidates {
		if try(c) || ctx.Err() != nil {
			break
		}
	}
	for i := 0; !res.Fixed && metered != nil && i < opt.MaxLLMAttempts && ctx.Err() == nil; i++ {
		c, err := Draft(ctx, metered, repo, opt.Head, opt.Finding, res.Attempts)
		if err != nil {
			res.Attempts = append(res.Attempts, Attempt{Source: "llm", Reason: err.Error()})
			rec.Record("fix", "fixer", "llm draft failed", 0, map[string]any{"error": err.Error()})
			if errors.Is(err, llm.ErrBudgetExceeded) {
				break
			}
			continue
		}
		try(c)
	}
	if metered != nil {
		res.CostUSD = metered.SpentUSD()
	}
	return res, ctx.Err()
}

// Deterministic returns the patches a finding already carries.
func Deterministic(ctx context.Context, repo, head string, f core.Finding) ([]Candidate, error) {
	var out []Candidate
	if f.Suggestion == "" {
		return nil, nil
	}
	switch {
	case f.SuggestionFile != "":
		if err := checkPath(f.SuggestionFile); err != nil {
			return nil, err
		}
		out = append(out, Candidate{Source: "suggested-file", Summary: "add the verified test " + f.SuggestionFile,
			Files: map[string]string{f.SuggestionFile: ensureNewline(f.Suggestion)}})
	case f.ReplacesLines:
		src, ok, err := git.ShowFile(ctx, repo, head, f.File)
		if err != nil {
			return nil, fmt.Errorf("fixer: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("fixer: %s does not exist at %s", f.File, head)
		}
		patched, err := ReplaceLines(src, f.StartLine, f.EndLine, f.Suggestion)
		if err != nil {
			return nil, err
		}
		out = append(out, Candidate{Source: "suggestion",
			Summary: fmt.Sprintf("apply the suggested replacement of %s:%d-%d", f.File, f.StartLine, f.EndLine),
			Files:   map[string]string{f.File: patched}})
	}
	return out, nil
}

// ReplaceLines replaces 1-based lines start..end of src with repl.
func ReplaceLines(src string, start, end int, repl string) (string, error) {
	lines := strings.SplitAfter(src, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if start < 1 || end < start || end > len(lines) {
		return "", fmt.Errorf("fixer: lines %d-%d outside the file (%d lines)", start, end, len(lines))
	}
	nl := "\n"
	if !strings.HasSuffix(lines[end-1], "\n") {
		nl = ""
	}
	out := strings.Join(lines[:start-1], "") + strings.TrimSuffix(repl, "\n") + nl + strings.Join(lines[end:], "")
	return out, nil
}

var testPath = regexp.MustCompile(`(^|/)(__tests__|tests?)/|\.(test|spec)\.[cm]?[jt]sx?$`)

// checkPath refuses paths a patch may never write.
func checkPath(p string) error {
	clean := path.Clean(p)
	if p == "" || clean != p || !filepath.IsLocal(filepath.FromSlash(p)) {
		return fmt.Errorf("fixer: path %q is not a clean relative path", p)
	}
	for _, seg := range strings.Split(clean, "/") {
		switch seg {
		case "node_modules", ".git", ".github", ".litmus":
			return fmt.Errorf("fixer: path %q is not editable", p)
		}
	}
	if path.Base(clean) == ".litmus.yaml" {
		return fmt.Errorf("fixer: path %q is not editable", p)
	}
	return nil
}

func ensureNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// ---------------------------------------------------------------- verify

type verifier struct {
	opt  Options
	cfg  config.Config
	pool *git.Pool
	lang lang.LanguageAdapter
	rec  *trace.Recorder
	log  io.Writer

	headCheck *lang.CheckResult // nil: typecheck unavailable
}

func (v *verifier) hasCap(c lang.Capability) bool {
	for _, x := range v.lang.Capabilities() {
		if x == c {
			return true
		}
	}
	return false
}

func (v *verifier) baseline(ctx context.Context) error {
	if !v.hasCap(lang.CapTypecheck) {
		return nil
	}
	wt, err := v.pool.Acquire(ctx, v.opt.Head)
	if err != nil {
		return fmt.Errorf("fixer: %w", err)
	}
	defer wt.Release()
	if _, err := os.Stat(filepath.Join(wt.Dir, "tsconfig.json")); err != nil {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, time.Duration(v.cfg.Analyzers.OpenPR.TimeoutSec)*time.Second)
	defer cancel()
	res, err := v.lang.Typecheck(tctx, wt.Dir)
	if err != nil {
		v.rec.Record("fix", "fixer", "head typecheck unavailable", 0, map[string]any{"error": err.Error()})
		return nil
	}
	v.headCheck = res
	return nil
}

func (v *verifier) verify(ctx context.Context, c Candidate) Attempt {
	a := Attempt{Source: c.Source, Summary: c.Summary}
	for p := range c.Files {
		a.Files = append(a.Files, p)
	}
	sort.Strings(a.Files)
	reject := func(reason string) Attempt {
		a.OK, a.Reason = false, reason
		return a
	}
	if len(c.Files) == 0 {
		return reject("the patch changes no files")
	}
	for _, p := range a.Files {
		if err := checkPath(p); err != nil {
			return reject(err.Error())
		}
	}
	wt, err := v.pool.Acquire(ctx, v.opt.Head)
	if err != nil {
		return reject(err.Error())
	}
	defer wt.Release()
	changed := false
	for _, p := range a.Files {
		dst := filepath.Join(wt.Dir, filepath.FromSlash(p))
		old, rerr := os.ReadFile(dst)
		if rerr == nil && string(old) == c.Files[p] {
			continue
		}
		if st, err := os.Lstat(dst); err == nil && !st.Mode().IsRegular() {
			return reject(fmt.Sprintf("%s is not a regular file", p))
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return reject(err.Error())
		}
		if err := os.WriteFile(dst, []byte(c.Files[p]), 0o644); err != nil {
			return reject(err.Error())
		}
		changed = true
	}
	if !changed {
		return reject("the patch is identical to head")
	}
	f := v.opt.Finding
	sha, err := wt.Commit(ctx, fmt.Sprintf("litmus fix: %s\n\nFinding %s (%s %s) at %s:%d.", oneLine(f.Title, 60), f.ID, f.Grade, f.Analyzer, f.File, f.StartLine), a.Files)
	if err != nil {
		return reject(err.Error())
	}
	a.Commit = sha
	if a.Diff, err = wt.DiffFrom(ctx, v.opt.Head); err != nil {
		return reject(err.Error())
	}

	// Gate 1: no new type errors.
	if v.headCheck != nil {
		tctx, cancel := context.WithTimeout(ctx, time.Duration(v.cfg.Analyzers.OpenPR.TimeoutSec)*time.Second)
		res, err := v.lang.Typecheck(tctx, wt.Dir)
		cancel()
		switch {
		case err != nil:
			a.Checks = append(a.Checks, Check{"typecheck", false, "typecheck failed to run: " + err.Error()})
			return reject("typecheck failed to run")
		default:
			fresh, _ := openpr.NewErrors(res, v.headCheck, v.headCheck)
			if len(fresh) > 0 || (!res.Passed && v.headCheck.Passed && len(res.Diagnostics) == 0) {
				detail := fmt.Sprintf("%d new type error(s)", max(len(fresh), 1))
				if len(fresh) > 0 {
					d := fresh[0]
					detail += fmt.Sprintf(", e.g. %s:%d TS%d %s", d.File, d.Line, d.Code, d.Message)
				}
				a.Checks = append(a.Checks, Check{"typecheck", false, detail})
				return reject(detail)
			}
			a.Checks = append(a.Checks, Check{"typecheck", true, fmt.Sprintf("no new type errors (%d before, %d after)",
				len(v.headCheck.Diagnostics), len(res.Diagnostics))})
		}
	} else {
		a.Checks = append(a.Checks, Check{"typecheck", true, "skipped: no tsconfig.json or no type checker"})
	}

	// Gate 2: related tests pass.
	if v.hasCap(lang.CapTest) {
		tctx, cancel := context.WithTimeout(ctx, v.opt.TestTimeout)
		tr, err := v.lang.RunTests(tctx, wt.Dir, a.Files)
		cancel()
		switch {
		case err != nil:
			a.Checks = append(a.Checks, Check{"tests", false, "tests failed to run: " + err.Error()})
			return reject("tests failed to run")
		case len(tr.TestFiles) == 0:
			a.Checks = append(a.Checks, Check{"tests", true, "no tests relate to the patched files"})
		case !tr.Passed || tr.TimedOut:
			detail := fmt.Sprintf("related tests fail with the patch (%s)", strings.Join(tr.TestFiles, ", "))
			if tr.TimedOut {
				detail = "related tests timed out with the patch"
			} else if len(tr.FailedTests) > 0 {
				detail += ": " + strings.Join(tr.FailedTests, "; ")
			}
			a.Checks = append(a.Checks, Check{"tests", false, detail})
			return reject(detail)
		default:
			a.Checks = append(a.Checks, Check{"tests", true, fmt.Sprintf("%d related test file(s) pass (%s)", len(tr.TestFiles), strings.Join(tr.TestFiles, ", "))})
		}
	}

	// Gate 3: the finding no longer reproduces.
	if f.Grade == core.GradeInferred {
		a.Checks = append(a.Checks, Check{"re-check", true, "not re-checkable: INFERRED findings come from the LLM; only gates 1-2 apply"})
		a.OK = true
		return a
	}
	if f.Analyzer == openpr.Name && v.opt.OpenPRs == nil {
		a.Checks = append(a.Checks, Check{"re-check", false, "cannot re-check an openpr finding without the other pull request"})
		return reject("cannot re-check openpr finding")
	}
	ok, detail := v.recheck(ctx, wt.Dir, sha)
	a.Checks = append(a.Checks, Check{"re-check", ok, detail})
	if !ok {
		return reject(detail)
	}
	a.OK = true
	return a
}

// recheck re-runs only the finding's analyzer on the patched commit.
func (v *verifier) recheck(ctx context.Context, dir, sha string) (bool, string) {
	f := v.opt.Finding
	tmp, err := os.MkdirTemp("", "litmus-fix-trace-")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(tmp)
	res, err := review.Run(ctx, review.Options{
		RepoDir: dir, Base: v.opt.Base, Head: sha, MergeBase: true, NoLLM: true,
		OnlyAnalyzers: []string{f.Analyzer}, OpenPRs: v.opt.OpenPRs,
		ConfigPath: v.opt.ConfigPath, TracePath: filepath.Join(tmp, "trace.json"),
		PluginCommand: v.opt.PluginCommand, Log: v.log,
	})
	if err != nil {
		return false, "re-check failed to run: " + err.Error()
	}
	for _, l := range res.Report.SummaryLines {
		if strings.HasPrefix(l, "Analyzer "+f.Analyzer+" failed") || strings.HasPrefix(l, "Language adapter unavailable") {
			return false, "re-check inconclusive: " + l
		}
	}
	for _, r := range res.Raw {
		if Reproduces(r, f) {
			return false, fmt.Sprintf("`%s` still reports it on the patched commit: %s:%d %s", f.Analyzer, r.File, r.StartLine, r.Title)
		}
	}
	return true, fmt.Sprintf("`%s` re-run on the patched commit no longer reports it (%d other finding(s))", f.Analyzer, len(res.Raw))
}

// Reproduces reports whether r (from a re-run) is the same finding as f.
func Reproduces(r, f core.Finding) bool {
	return r.Analyzer == f.Analyzer && (r.ID == f.ID || r.File == f.File && r.Title == f.Title)
}

// ------------------------------------------------------------------- LLM

const draftSystem = `You fix exactly one finding from an automated code review, with the smallest correct change.
The finding is backed by objective evidence (a surviving mutant, a fuzz counterexample, a type error, a statistical
deviation, or a disabled/weakened test). Your patch will be verified automatically: it must type-check, the related tests
must pass, and re-running the analyzer must no longer report the finding. Do not delete or weaken tests, do not add
@ts-ignore or eslint-disable comments, and do not change unrelated code.
Reply with only a JSON object in a single fenced code block:
{"summary": "<one sentence>", "files": [{"path": "<path relative to the project root>", "content": "<complete new file content>"}]}
You may edit the file the finding is in and add or edit test files. At most 3 files.`

var jsonBlock = regexp.MustCompile("(?s)```(?:json)?\\s*\\n(.*?)\\n```")

// Draft asks the strong model for a patch. Earlier failed attempts are shown
// so it can correct course. The output is data: it is only ever verified.
func Draft(ctx context.Context, p llm.Provider, repo, head string, f core.Finding, prior []Attempt) (Candidate, error) {
	src, ok, err := git.ShowFile(ctx, repo, head, f.File)
	if err != nil {
		return Candidate{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Finding (%s, %s, %s) at %s:%d-%d\nTitle: %s\n\n%s\n", f.Grade, f.Severity, f.Analyzer, f.File, f.StartLine, f.EndLine, f.Title, f.Body)
	if f.Proof != "" {
		fmt.Fprintf(&b, "\nEvidence:\n%s\n", f.Proof)
	}
	if ok {
		fmt.Fprintf(&b, "\nCurrent content of %s:\n```\n%s\n```\n", f.File, src)
	}
	for _, t := range relatedTests(ctx, repo, head, f.File) {
		if ts, ok, _ := git.ShowFile(ctx, repo, head, t); ok {
			fmt.Fprintf(&b, "\nExisting test %s:\n```\n%s\n```\n", t, ts)
		}
	}
	for _, a := range prior {
		if a.Source == "llm" && !a.OK && a.Reason != "" {
			fmt.Fprintf(&b, "\nA previous patch (%s) was rejected: %s\n", a.Summary, a.Reason)
		}
	}
	resp, err := p.Complete(ctx, llm.CompletionRequest{
		Tier: llm.TierStrong, System: draftSystem, CacheSystem: true, MaxTokens: 8000, Purpose: "fix",
		Messages: []llm.Message{{Role: "user", Content: b.String()}},
	})
	if err != nil {
		return Candidate{}, fmt.Errorf("fixer: llm: %w", err)
	}
	return ParseDraft(resp.Content, f.File)
}

// ParseDraft decodes and validates an LLM patch.
func ParseDraft(content, findingFile string) (Candidate, error) {
	raw := strings.TrimSpace(content)
	if m := jsonBlock.FindStringSubmatch(raw); m != nil {
		raw = m[1]
	}
	var d struct {
		Summary string `json:"summary"`
		Files   []struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return Candidate{}, fmt.Errorf("fixer: llm reply is not the requested JSON: %w", err)
	}
	if len(d.Files) == 0 || len(d.Files) > 3 {
		return Candidate{}, fmt.Errorf("fixer: llm patch touches %d files (want 1-3)", len(d.Files))
	}
	c := Candidate{Source: "llm", Summary: oneLine(d.Summary, 200), Files: map[string]string{}}
	for _, fl := range d.Files {
		if err := checkPath(fl.Path); err != nil {
			return Candidate{}, err
		}
		if fl.Path != findingFile && !testPath.MatchString(fl.Path) {
			return Candidate{}, fmt.Errorf("fixer: llm patch edits %s, which is neither %s nor a test file", fl.Path, findingFile)
		}
		if suppress.MatchString(fl.Content) {
			return Candidate{}, fmt.Errorf("fixer: llm patch to %s adds a type/lint suppression", fl.Path)
		}
		c.Files[fl.Path] = ensureNewline(fl.Content)
	}
	if c.Summary == "" {
		c.Summary = "LLM-drafted patch"
	}
	return c, nil
}

var suppress = regexp.MustCompile(`@ts-(ignore|nocheck)|eslint-disable`)

// relatedTests lists test files next to file or importing its basename (at most 2).
func relatedTests(ctx context.Context, repo, head, file string) []string {
	all, err := git.ListFiles(ctx, repo, head)
	if err != nil {
		return nil
	}
	stem := strings.TrimSuffix(path.Base(file), path.Ext(file))
	var out []string
	for _, p := range all {
		if testPath.MatchString(p) && strings.Contains(path.Base(p), stem) {
			out = append(out, p)
			if len(out) == 2 {
				break
			}
		}
	}
	return out
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n-1] + "…"
	}
	return s
}
