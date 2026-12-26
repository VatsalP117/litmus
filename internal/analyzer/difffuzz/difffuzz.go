// Package difffuzz implements base-vs-head Differential Fuzzing (SPEC 4,
// Priority 4): modified exported pure functions are called with the same
// batch of edge-case inputs in a base worktree and a head worktree. An input
// that base handles but head now throws on (or turns into NaN / undefined /
// an invalid Date) is a regression demonstrated by execution: GradeProven,
// shrunk to a minimal counterexample.
//
// Language-agnostic: seeds, harnesses and execution come from the adapter
// (lang.Fuzzer + ExecSnippet); values use the tagged-JSON wire encoding.
package difffuzz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
)

const Name = "difffuzz"

const (
	shrinkRounds     = 24
	shrinkCandidates = 48
	maxLLMInputs     = 10
)

type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string { return Name }
func (*Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapSymbols, lang.CapExecSnippet, lang.CapFuzz}
}

// Regression kinds.
const (
	KindCrash   = "crash"
	KindInvalid = "invalid"
)

// Classify compares one input's outcome on base and head.
func Classify(base, head lang.FuzzOutcome) string {
	if !base.OK {
		return "" // base rejects this input too: not a regression
	}
	if !head.OK {
		return KindCrash
	}
	if IsInvalid(head.Value) && !IsInvalid(base.Value) {
		return KindInvalid
	}
	return ""
}

type target struct {
	sym   lang.SymbolInfo
	diff  core.FileDiff
	added []int
}

type session struct {
	rc       *analyzer.ReviewContext
	fz       lang.Fuzzer
	base     *git.Worktree
	head     *git.Worktree
	timeout  time.Duration
	baseSHA  string
	headSHA  string
	executed atomic.Int64
}

// Run implements analyzer.Analyzer.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	cfg := rc.Config.Analyzers.DiffFuzz
	fz, ok := rc.Lang.(lang.Fuzzer)
	if !ok || rc.Worktrees == nil || cfg.MaxFunctions == 0 {
		record(rc, "skipped", 0, map[string]any{"reason": "adapter is not a Fuzzer, no worktree pool, or max_functions is 0"})
		return nil, nil
	}
	headSHA, err := git.RevParse(ctx, rc.RepoRoot, rc.HeadRef)
	if err != nil {
		return nil, fmt.Errorf("difffuzz: %w", err)
	}
	baseSHA, err := git.MergeBase(ctx, rc.RepoRoot, rc.BaseRef, headSHA)
	if err != nil {
		return nil, fmt.Errorf("difffuzz: merge base: %w", err)
	}
	diffs := map[string]core.FileDiff{}
	var files []string
	for _, d := range rc.Diffs {
		// Only files that exist on both sides can be compared.
		if !d.IsNew && !d.IsDeleted && d.OldPath == "" {
			diffs[d.Path] = d
			files = append(files, d.Path)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}

	s := &session{rc: rc, fz: fz, timeout: time.Duration(cfg.TimeoutSec) * time.Second, baseSHA: baseSHA, headSHA: headSHA}
	if s.head, err = rc.Worktrees.Acquire(ctx, headSHA); err != nil {
		return nil, fmt.Errorf("difffuzz: %w", err)
	}
	defer s.head.Release()
	if s.base, err = rc.Worktrees.Acquire(ctx, baseSHA); err != nil {
		return nil, fmt.Errorf("difffuzz: %w", err)
	}
	defer s.base.Release()

	targets, err := s.targets(ctx, files, diffs, cfg.MaxFunctions)
	if err != nil {
		return nil, err
	}
	var (
		findings []core.Finding
		errs     []error
	)
	for _, t := range targets {
		f, err := s.fuzz(ctx, t, cfg.InputsPerFn)
		if err != nil {
			if ctx.Err() != nil {
				return findings, fmt.Errorf("difffuzz: %w", ctx.Err())
			}
			record(rc, "function skipped", 0, map[string]any{"function": t.sym.Name, "file": t.sym.File, "error": err.Error()})
			errs = append(errs, err)
			continue
		}
		if f != nil {
			findings = append(findings, *f)
		}
	}
	rc.Stats.Update(func(st *core.ReviewStats) { st.FuzzInputsRun += int(s.executed.Load()) })
	if len(findings) == 0 && len(errs) > 0 && len(errs) == len(targets) {
		return nil, fmt.Errorf("difffuzz: %w", errors.Join(errs...))
	}
	return findings, nil
}

// targets picks modified exported pure functions present on both sides.
func (s *session) targets(ctx context.Context, files []string, diffs map[string]core.FileDiff, max int) ([]target, error) {
	headSyms, err := s.rc.Lang.Symbols(ctx, lang.SymbolsRequest{RepoRoot: s.head.Dir, ChangedFiles: files})
	if err != nil {
		return nil, fmt.Errorf("difffuzz: symbols (head): %w", err)
	}
	baseSyms, err := s.rc.Lang.Symbols(ctx, lang.SymbolsRequest{RepoRoot: s.base.Dir, ChangedFiles: files})
	if err != nil {
		return nil, fmt.Errorf("difffuzz: symbols (base): %w", err)
	}
	onBase := map[string]bool{}
	for _, sym := range baseSyms.Symbols {
		if sym.Exported && sym.Kind == "function" {
			onBase[sym.File+"\x00"+sym.Name] = true
		}
	}
	var out []target
	var skipped []string
	for _, sym := range headSyms.Symbols {
		d := diffs[sym.File]
		if !sym.Exported || sym.Kind != "function" || !git.TouchesRange(d, sym.StartLine, sym.EndLine) {
			continue
		}
		switch {
		case !sym.PureHint:
			skipped = append(skipped, sym.Name+" (I/O imports)")
		case !onBase[sym.File+"\x00"+sym.Name]:
			skipped = append(skipped, sym.Name+" (new on head)")
		default:
			var added []int
			for _, l := range git.AddedLines(d) {
				if l >= sym.StartLine && l <= sym.EndLine {
					added = append(added, l)
				}
			}
			out = append(out, target{sym: sym, diff: d, added: added})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].sym.File != out[j].sym.File {
			return out[i].sym.File < out[j].sym.File
		}
		return out[i].sym.StartLine < out[j].sym.StartLine
	})
	if len(out) > max {
		out = out[:max]
	}
	names := make([]string, len(out))
	for i, t := range out {
		names[i] = t.sym.File + ":" + t.sym.Name
	}
	record(s.rc, "selected functions", 0, map[string]any{"functions": names, "skipped": skipped,
		"base": s.baseSHA, "head": s.headSHA})
	return out, nil
}

func (s *session) fuzz(ctx context.Context, t target, count int) (*core.Finding, error) {
	start := time.Now()
	seeds, err := s.fz.FuzzSeeds(ctx, lang.FuzzRequest{Worktree: s.head.Dir, File: t.sym.File, Function: t.sym.Name, Count: count})
	if err != nil {
		return nil, fmt.Errorf("seeds for %s: %w", t.sym.Name, err)
	}
	inputs := seeds.Inputs
	llmInputs := s.llmInputs(ctx, t, seeds.Params)
	inputs = append(inputs, llmInputs...)
	if len(inputs) == 0 {
		return nil, nil
	}

	base, head, err := s.runBoth(ctx, t.sym, inputs)
	if err != nil {
		return nil, err
	}
	var regressions []int
	for i := range inputs {
		if Classify(base[i], head[i]) != "" {
			regressions = append(regressions, i)
		}
	}
	meta := map[string]any{"function": t.sym.Name, "file": t.sym.File, "inputs": len(inputs),
		"llm_inputs": len(llmInputs), "regressions": len(regressions)}
	if len(regressions) == 0 {
		record(s.rc, "no regression", time.Since(start), meta)
		return nil, nil
	}
	// Prefer a crash over an invalid output.
	pick := regressions[0]
	for _, i := range regressions {
		if Classify(base[i], head[i]) == KindCrash {
			pick = i
			break
		}
	}
	kind := Classify(base[pick], head[pick])
	same := func(b, h lang.FuzzOutcome) bool {
		if Classify(b, h) != kind {
			return false
		}
		return kind != KindCrash || h.Error.Name == head[pick].Error.Name
	}
	minIn, minBase, minHead, rounds, err := s.shrink(ctx, t.sym, inputs[pick], base[pick], head[pick], same)
	if err != nil {
		return nil, err
	}
	meta["kind"], meta["shrink_rounds"], meta["counterexample"] = kind, rounds, minHead.Display
	record(s.rc, "regression", time.Since(start), meta)
	f := s.finding(t, kind, len(inputs), len(regressions), head[pick], minIn, minBase, minHead)
	return &f, nil
}

// shrink greedily replaces the failing input with its simplest candidate
// that still regresses the same way, until no candidate does.
func (s *session) shrink(ctx context.Context, sym lang.SymbolInfo, in json.RawMessage, b, h lang.FuzzOutcome,
	same func(b, h lang.FuzzOutcome) bool) (json.RawMessage, lang.FuzzOutcome, lang.FuzzOutcome, int, error) {
	rounds := 0
	for ; rounds < shrinkRounds; rounds++ {
		cands := Candidates(in, shrinkCandidates)
		if len(cands) == 0 {
			break
		}
		cb, ch, err := s.runBoth(ctx, sym, cands)
		if err != nil {
			return nil, b, h, rounds, err
		}
		found := false
		for i := range cands { // simplest first
			if same(cb[i], ch[i]) {
				in, b, h, found = cands[i], cb[i], ch[i], true
				break
			}
		}
		if !found {
			break
		}
	}
	return in, b, h, rounds, nil
}

// runBoth runs the same inputs on base and head and returns aligned outcomes.
func (s *session) runBoth(ctx context.Context, sym lang.SymbolInfo, inputs []json.RawMessage) ([]lang.FuzzOutcome, []lang.FuzzOutcome, error) {
	// Base and head live in separate worktrees, so they run concurrently.
	var (
		base, head       []lang.FuzzOutcome
		baseErr, headErr error
		wg               sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		base, baseErr = s.run(ctx, s.base, sym, inputs)
	}()
	head, headErr = s.run(ctx, s.head, sym, inputs)
	wg.Wait()
	if baseErr != nil {
		return nil, nil, fmt.Errorf("base: %w", baseErr)
	}
	if headErr != nil {
		return nil, nil, fmt.Errorf("head: %w", headErr)
	}
	return base, head, nil
}

func (s *session) run(ctx context.Context, wt *git.Worktree, sym lang.SymbolInfo, inputs []json.RawMessage) ([]lang.FuzzOutcome, error) {
	code, err := s.fz.FuzzHarness(ctx, lang.FuzzRequest{Worktree: wt.Dir, File: sym.File, Function: sym.Name, Inputs: inputs})
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	res, err := s.rc.Lang.ExecSnippet(rctx, wt.Dir, code)
	if err != nil {
		return nil, err
	}
	s.executed.Add(int64(len(inputs)))
	outs, perr := lang.ParseFuzzOutput(res.Stdout)
	if perr != nil {
		return nil, perr
	}
	if res.TimedOut {
		return nil, fmt.Errorf("harness timed out after %d of %d inputs (a hang is not attributed to one input)", len(outs), len(inputs))
	}
	if len(outs) != len(inputs) {
		return nil, fmt.Errorf("harness reported %d of %d inputs (exit %d): %s", len(outs), len(inputs), res.ExitCode, truncate(res.Stderr, 500))
	}
	aligned := make([]lang.FuzzOutcome, len(inputs))
	for _, o := range outs {
		if o.I < 0 || o.I >= len(inputs) {
			return nil, fmt.Errorf("harness reported unknown input %d", o.I)
		}
		aligned[o.I] = o
	}
	return aligned, nil
}

const inputsSystem = `You generate adversarial edge-case inputs for differential fuzzing of one function.
Encode values as JSON; for values JSON cannot hold use {"$litmus":"NaN"}, {"$litmus":"Infinity"},
{"$litmus":"-Infinity"}, {"$litmus":"-0"}, {"$litmus":"undefined"},
{"$litmus":"date","iso":"<ISO-8601 or invalid>"}, {"$litmus":"bigint","value":"<decimal>"}.
Reply with only a JSON array of argument lists (each itself a JSON array, one element per parameter).`

// llmInputs asks the fast model for extra inputs. Best effort: any failure
// (no LLM, budget, bad JSON) just means seeds only. The grade never depends
// on the model: findings come from executing the inputs.
func (s *session) llmInputs(ctx context.Context, t target, params []lang.Param) []json.RawMessage {
	if s.rc.LLM == nil {
		return nil
	}
	var sig strings.Builder
	for _, p := range params {
		opt := ""
		if p.Optional {
			opt = "?"
		}
		fmt.Fprintf(&sig, "  %s%s: %s\n", p.Name, opt, p.Type)
	}
	prompt := fmt.Sprintf("Function %s in %s\nSignature: %s\nParameters:\n%sGive up to %d argument lists most likely to expose crashes, off-by-one and boundary bugs.",
		t.sym.Name, t.sym.File, t.sym.Signature, sig.String(), maxLLMInputs)
	resp, err := s.rc.LLM.Complete(ctx, llm.CompletionRequest{
		Tier: llm.TierFast, System: inputsSystem, CacheSystem: true, MaxTokens: 1500, Purpose: "difffuzz-inputs",
		Messages: []llm.Message{{Role: "user", Content: prompt}},
	})
	if err != nil {
		record(s.rc, "llm inputs unavailable", 0, map[string]any{"function": t.sym.Name, "error": err.Error()})
		return nil
	}
	text := strings.TrimSpace(resp.Content)
	if i, j := strings.Index(text, "["), strings.LastIndex(text, "]"); i >= 0 && j > i {
		text = text[i : j+1]
	}
	var lists []json.RawMessage
	if err := json.Unmarshal([]byte(text), &lists); err != nil {
		record(s.rc, "llm inputs unparsable", 0, map[string]any{"function": t.sym.Name, "error": err.Error()})
		return nil
	}
	var out []json.RawMessage
	for _, l := range lists {
		var args []json.RawMessage
		if json.Unmarshal(l, &args) == nil && len(args) <= len(params) && len(out) < maxLLMInputs {
			out = append(out, l)
		}
	}
	return out
}

func (s *session) finding(t target, kind string, total, regressed int, first lang.FuzzOutcome, in json.RawMessage, b, h lang.FuzzOutcome) core.Finding {
	line := t.sym.StartLine
	if len(t.added) > 0 {
		line = t.added[0]
	}
	var title, what, sev, idKey = "", "", core.SeverityHigh, kind
	switch kind {
	case KindCrash:
		title = fmt.Sprintf("`%s` throws %s on head; base returns a value", truncate(h.Display, 80), h.Error.Name)
		what = fmt.Sprintf("throws `%s: %s`", h.Error.Name, truncate(h.Error.Message, 200))
		idKey = kind + ":" + h.Error.Name
	default:
		sev = core.SeverityMedium
		title = fmt.Sprintf("`%s` returns %s on head; base returns a valid value", truncate(h.Display, 80), DisplayValue(h.Value))
		what = "returns `" + DisplayValue(h.Value) + "`"
	}
	body := fmt.Sprintf("Differential fuzzing ran %s on %d inputs against both base and head: %d input(s) that base handles regress on head. "+
		"Minimal counterexample: `%s` — head %s; base returns `%s`.", "`"+t.sym.Name+"`", total, regressed,
		h.Display, what, truncate(string(b.Value), 200))
	if first.Display != h.Display {
		body += fmt.Sprintf(" (Shrunk from `%s`.)", truncate(first.Display, 120))
	}
	var proof strings.Builder
	fmt.Fprintf(&proof, "function %s (%s:%d-%d), %d inputs on base %s and head %s; %d regressed\n",
		t.sym.Name, t.sym.File, t.sym.StartLine, t.sym.EndLine, total, short(s.baseSHA), short(s.headSHA), regressed)
	fmt.Fprintf(&proof, "counterexample: %s   args=%s\n", h.Display, string(in))
	fmt.Fprintf(&proof, "base: ok, value=%s\n", truncate(string(b.Value), 300))
	if h.OK {
		fmt.Fprintf(&proof, "head: ok, value=%s", truncate(string(h.Value), 300))
	} else {
		fmt.Fprintf(&proof, "head: throws %s: %s", h.Error.Name, truncate(h.Error.Message, 300))
	}
	return core.Finding{
		ID:         fmt.Sprintf("difffuzz:%s:%s:%s", t.sym.File, t.sym.Name, idKey),
		Analyzer:   Name,
		Grade:      core.GradeProven, // reproduced by executing base and head on the same input
		Severity:   sev,
		File:       t.sym.File,
		StartLine:  line,
		EndLine:    line,
		Title:      title,
		Body:       body,
		Proof:      proof.String(),
		Confidence: 1,
	}
}

func record(rc *analyzer.ReviewContext, msg string, d time.Duration, meta map[string]any) {
	if rc.Trace != nil {
		rc.Trace.Record("analyzer", Name, msg, d, meta)
	}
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
