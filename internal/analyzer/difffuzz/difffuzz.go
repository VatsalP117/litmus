package difffuzz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// Analyzer implements Priority 4: `base` vs `head` Differential Fuzzing.
// Runs identical adversarial edge-case inputs against modified exported pure functions
// in isolated `base` and `head` git worktrees, shrinks failing inputs to a minimal
// counterexample, and deterministically stamps core.GradeProven.
type Analyzer struct{}

func New() *Analyzer { return &Analyzer{} }

func (a *Analyzer) Name() string { return "difffuzz" }

func (a *Analyzer) Requires() []lang.Capability {
	return []lang.Capability{lang.CapSymbols, lang.CapExecSnippet}
}

type fuzzOutcome struct {
	Index int    `json:"index"`
	OK    bool   `json:"ok"`
	Value string `json:"value,omitempty"`
	Error string `json:"error,omitempty"`
}

func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if !rc.Config.Analyzers.DiffFuzz.Enabled || rc.Worktrees == nil {
		return nil, nil
	}
	start := time.Now()

	baseRef := rc.BaseRef
	if baseRef == "" {
		baseRef = "main"
	}
	headRef := rc.HeadRef
	if headRef == "" {
		headRef = "HEAD"
	}

	// Only fuzz modified (not brand-new, not deleted) code files so base vs head both exist.
	changedLinesByFile := make(map[string][]int)
	var candidateFiles []string
	for _, fd := range rc.Diffs {
		if fd.IsDeleted || fd.IsNew || !isCodeFile(fd.Path) || isTestFile(fd.Path) {
			continue
		}
		lines := git.ChangedAddedLines(fd)
		if len(lines) == 0 {
			continue
		}
		norm := filepath.ToSlash(fd.Path)
		changedLinesByFile[norm] = lines
		candidateFiles = append(candidateFiles, norm)
	}
	if len(candidateFiles) == 0 {
		return nil, nil
	}

	baseWT, err := rc.Worktrees.Acquire(ctx, "fuzz-base", baseRef)
	if err != nil {
		return nil, fmt.Errorf("difffuzz: acquire base worktree: %w", err)
	}
	defer baseWT.Release()

	headWT, err := rc.Worktrees.Acquire(ctx, "fuzz-head", headRef)
	if err != nil {
		return nil, fmt.Errorf("difffuzz: acquire head worktree: %w", err)
	}
	defer headWT.Release()

	baseSyms, err := rc.Lang.Symbols(ctx, lang.SymbolsRequest{
		RepoRoot:     baseWT.Path,
		ChangedFiles: candidateFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("difffuzz: base symbols: %w", err)
	}
	headSyms, err := rc.Lang.Symbols(ctx, lang.SymbolsRequest{
		RepoRoot:     headWT.Path,
		ChangedFiles: candidateFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("difffuzz: head symbols: %w", err)
	}

	baseIndex := make(map[string]lang.SymbolInfo)
	for _, s := range baseSyms.Symbols {
		if s.Exported && s.Kind == "function" {
			baseIndex[s.File+"::"+s.Name] = s
		}
	}

	var targets []lang.SymbolInfo
	for _, s := range headSyms.Symbols {
		if !s.Exported || !s.PureHint || s.Kind != "function" {
			continue
		}
		if _, existsInBase := baseIndex[s.File+"::"+s.Name]; !existsInBase {
			continue
		}
		if overlapsLines(s.StartLine, s.EndLine, changedLinesByFile[s.File]) {
			targets = append(targets, s)
		}
	}

	maxFns := rc.Config.Analyzers.DiffFuzz.MaxFunctions
	if maxFns <= 0 {
		maxFns = 5
	}
	if len(targets) > maxFns {
		targets = targets[:maxFns]
	}
	inputsPerFn := rc.Config.Analyzers.DiffFuzz.InputsPerFn
	if inputsPerFn <= 0 {
		inputsPerFn = 30
	}

	var findings []core.Finding
	seq := 0

	for _, fn := range targets {
		paramTypes := parseParamTypes(fn.Signature)
		if len(paramTypes) == 0 {
			continue
		}

		inputs := generateAdversarialInputs(paramTypes, inputsPerFn)
		if rc.LLM != nil && len(inputs) < inputsPerFn {
			extra := fetchLLMInputs(ctx, rc.LLM, fn, inputsPerFn-len(inputs))
			inputs = append(inputs, extra...)
		}
		if len(inputs) > inputsPerFn {
			inputs = inputs[:inputsPerFn]
		}
		if len(inputs) == 0 {
			continue
		}

		baseOutcomes, err := evalBatch(ctx, rc.Lang, baseWT.Path, fn.File, fn.Name, inputs)
		if err != nil {
			continue
		}
		headOutcomes, err := evalBatch(ctx, rc.Lang, headWT.Path, fn.File, fn.Name, inputs)
		if err != nil {
			continue
		}
		if rc.Stats != nil {
			rc.Stats.FuzzInputsRun.Add(int64(len(inputs)))
		}

		type divergence struct {
			input   []any
			baseRes fuzzOutcome
			headRes fuzzOutcome
			kind    string
		}
		var divs []divergence
		for i := 0; i < len(inputs) && i < len(baseOutcomes) && i < len(headOutcomes); i++ {
			b, h := baseOutcomes[i], headOutcomes[i]
			if b.OK && !h.OK {
				divs = append(divs, divergence{
					input:   inputs[i],
					baseRes: b,
					headRes: h,
					kind:    "new_crash",
				})
			} else if b.OK && h.OK && isDegenerateNumeric(h.Value) && !isDegenerateNumeric(b.Value) {
				divs = append(divs, divergence{
					input:   inputs[i],
					baseRes: b,
					headRes: h,
					kind:    "numeric_regression",
				})
			}
		}
		if len(divs) == 0 {
			continue
		}

		// Pick the shortest counterexample first, then attempt deterministic shrinking.
		sort.SliceStable(divs, func(i, j int) bool {
			return len(mustJSON(divs[i].input)) < len(mustJSON(divs[j].input))
		})
		best := divs[0]
		shrunkInput, shrunkBase, shrunkHead := shrinkCounterexample(
			ctx, rc.Lang, baseWT.Path, headWT.Path, fn.File, fn.Name, best.input, best.baseRes, best.headRes,
		)

		seq++
		inputJSON := mustJSON(shrunkInput)
		var title, body, proof string
		if !shrunkHead.OK {
			title = fmt.Sprintf("Differential fuzz crash in `%s()` on edge-case input", fn.Name)
			body = fmt.Sprintf("`%s()` throws `%s` on `head` for input `%s`, whereas `base` returned `%s` without throwing.",
				fn.Name, shrunkHead.Error, inputJSON, shrunkBase.Value)
			proof = fmt.Sprintf("%s(%s): base => %s | head => THROWS %s",
				fn.Name, formatArgsList(shrunkInput), shrunkBase.Value, shrunkHead.Error)
		} else {
			title = fmt.Sprintf("Differential fuzz numeric regression in `%s()`", fn.Name)
			body = fmt.Sprintf("`%s()` returns `%s` on `head` for input `%s`, whereas `base` returned `%s`.",
				fn.Name, shrunkHead.Value, inputJSON, shrunkBase.Value)
			proof = fmt.Sprintf("%s(%s): base => %s | head => %s",
				fn.Name, formatArgsList(shrunkInput), shrunkBase.Value, shrunkHead.Value)
		}

		findings = append(findings, core.Finding{
			ID:         fmt.Sprintf("fuzz-%d", seq),
			Analyzer:   a.Name(),
			Grade:      core.GradeProven, // Execution-verified base-vs-head crash/regression
			Severity:   core.SeverityHigh,
			File:       fn.File,
			StartLine:  fn.StartLine,
			EndLine:    fn.EndLine,
			Title:      title,
			Body:       body,
			Proof:      proof,
			Confidence: 1.0,
		})
	}

	if rc.Trace != nil {
		rc.Trace.Record("analyzer", a.Name(), "completed base-vs-head differential fuzzing", time.Since(start), map[string]any{
			"functions_fuzzed": len(targets),
			"findings_proven":  len(findings),
		})
	}
	return findings, nil
}

func evalBatch(ctx context.Context, adapter lang.LanguageAdapter, worktree, relFile, fnName string, inputs [][]any) ([]fuzzOutcome, error) {
	inputsJSON, err := json.Marshal(inputs)
	if err != nil {
		return nil, err
	}
	importPath := "./" + filepath.ToSlash(relFile)
	driver := fmt.Sprintf(`
import * as mod from %q;
const fn = mod[%q];
if (typeof fn !== "function") {
  process.stderr.write("not a function: " + %q);
  process.exit(2);
}
const rawInputs = %s;
function revive(v) {
  if (v === "__LITMUS_NAN__") return Number.NaN;
  if (v === "__LITMUS_INF__") return Number.POSITIVE_INFINITY;
  if (v === "__LITMUS_NEG_INF__") return Number.NEGATIVE_INFINITY;
  if (v === "__LITMUS_UNDEF__") return undefined;
  if (Array.isArray(v)) return v.map(revive);
  if (v && typeof v === "object") {
    const out = {};
    for (const [k, val] of Object.entries(v)) out[k] = revive(val);
    return out;
  }
  return v;
}
function serialize(v) {
  if (typeof v === "number") {
    if (Number.isNaN(v)) return "NaN";
    if (v === Infinity) return "Infinity";
    if (v === -Infinity) return "-Infinity";
  }
  if (v === undefined) return "undefined";
  try { return JSON.stringify(v); } catch { return String(v); }
}
const results = [];
for (let i = 0; i < rawInputs.length; i++) {
  const args = revive(rawInputs[i]);
  try {
    const out = await fn(...args);
    results.push({ index: i, ok: true, value: serialize(out) });
  } catch (err) {
    const msg = err instanceof Error ? (err.name + ": " + err.message) : String(err);
    results.push({ index: i, ok: false, error: msg });
  }
}
process.stdout.write(JSON.stringify(results));
`, importPath, fnName, fnName, string(inputsJSON))

	execRes, err := adapter.ExecSnippet(ctx, worktree, driver)
	if err != nil {
		return nil, err
	}
	if execRes.ExitCode != 0 {
		return nil, fmt.Errorf("fuzz driver exit %d: %s", execRes.ExitCode, strings.TrimSpace(execRes.Stderr))
	}
	var outcomes []fuzzOutcome
	if err := json.Unmarshal([]byte(strings.TrimSpace(execRes.Stdout)), &outcomes); err != nil {
		return nil, fmt.Errorf("decode fuzz outcomes: %w", err)
	}
	return outcomes, nil
}

// shrinkCounterexample attempts to simplify string/array arguments while preserving the base-vs-head divergence.
func shrinkCounterexample(
	ctx context.Context,
	adapter lang.LanguageAdapter,
	baseWT, headWT, relFile, fnName string,
	input []any,
	baseRes, headRes fuzzOutcome,
) ([]any, fuzzOutcome, fuzzOutcome) {
	bestInput := cloneSlice(input)
	bestBase, bestHead := baseRes, headRes

	var candidates [][]any
	for i, arg := range bestInput {
		switch v := arg.(type) {
		case string:
			if len(v) > 1 {
				for _, shorter := range []string{"", v[:1], v[:len(v)/2]} {
					c := cloneSlice(bestInput)
					c[i] = shorter
					candidates = append(candidates, c)
				}
			}
		case []any:
			if len(v) > 1 {
				for _, shorter := range [][]any{{}, v[:1], v[:len(v)/2]} {
					c := cloneSlice(bestInput)
					c[i] = shorter
					candidates = append(candidates, c)
				}
			}
		case float64:
			if v != 0 && v != -1 && v != 1 {
				for _, simpler := range []float64{0, -1, 1} {
					c := cloneSlice(bestInput)
					c[i] = simpler
					candidates = append(candidates, c)
				}
			}
		}
	}
	if len(candidates) == 0 {
		return bestInput, bestBase, bestHead
	}

	bOut, err1 := evalBatch(ctx, adapter, baseWT, relFile, fnName, candidates)
	hOut, err2 := evalBatch(ctx, adapter, headWT, relFile, fnName, candidates)
	if err1 != nil || err2 != nil {
		return bestInput, bestBase, bestHead
	}

	for i := 0; i < len(candidates) && i < len(bOut) && i < len(hOut); i++ {
		diverges := (bOut[i].OK && !hOut[i].OK) ||
			(bOut[i].OK && hOut[i].OK && isDegenerateNumeric(hOut[i].Value) && !isDegenerateNumeric(bOut[i].Value))
		if diverges && len(mustJSON(candidates[i])) < len(mustJSON(bestInput)) {
			bestInput = candidates[i]
			bestBase = bOut[i]
			bestHead = hOut[i]
		}
	}
	return bestInput, bestBase, bestHead
}

func parseParamTypes(sig string) []string {
	open := strings.IndexByte(sig, '(')
	closeIdx := strings.LastIndexByte(sig, ')')
	if open < 0 || closeIdx <= open {
		return nil
	}
	inner := strings.TrimSpace(sig[open+1 : closeIdx])
	if inner == "" {
		return nil
	}
	parts := splitTopLevel(inner, ',')
	types := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if colon := strings.IndexByte(p, ':'); colon >= 0 {
			t := strings.TrimSpace(p[colon+1:])
			if eq := strings.IndexByte(t, '='); eq >= 0 {
				t = strings.TrimSpace(t[:eq])
			}
			types = append(types, strings.ToLower(t))
		} else {
			types = append(types, "any")
		}
	}
	return types
}

func splitTopLevel(s string, sep byte) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			if depth > 0 {
				depth--
			}
		case sep:
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func generateAdversarialInputs(paramTypes []string, limit int) [][]any {
	edgeByParam := make([][]any, len(paramTypes))
	for i, pt := range paramTypes {
		edgeByParam[i] = edgeValuesForType(pt)
	}

	var tuples [][]any
	seen := make(map[string]bool)
	addTuple := func(args []any) {
		if len(tuples) >= limit {
			return
		}
		k := mustJSON(args)
		if !seen[k] {
			seen[k] = true
			tuples = append(tuples, args)
		}
	}

	if len(paramTypes) == 1 {
		for _, v := range edgeByParam[0] {
			addTuple([]any{v})
		}
		return tuples
	}

	// Default baseline tuple (benign value for each param), then vary each param through all edge values.
	baseline := make([]any, len(paramTypes))
	for i, pt := range paramTypes {
		baseline[i] = benignValueForType(pt)
	}
	addTuple(baseline)

	for i := range paramTypes {
		for _, v := range edgeByParam[i] {
			t := cloneSlice(baseline)
			t[i] = v
			addTuple(t)
		}
	}
	// Also pair edge values diagonally so simultaneous edge cases (e.g. ("", 0), ([], 0)) are tested.
	maxLen := 0
	for _, list := range edgeByParam {
		if len(list) > maxLen {
			maxLen = len(list)
		}
	}
	for k := 0; k < maxLen && len(tuples) < limit; k++ {
		t := make([]any, len(paramTypes))
		for i, list := range edgeByParam {
			t[i] = list[k%len(list)]
		}
		addTuple(t)
	}
	return tuples
}

func edgeValuesForType(pt string) []any {
	switch {
	case strings.Contains(pt, "[]") || strings.HasPrefix(pt, "array<"):
		if strings.Contains(pt, "string") {
			return []any{[]any{}, []any{""}, []any{"a"}, []any{"a", "b"}, []any{"🚀", "مرحبا"}}
		}
		return []any{[]any{}, []any{0}, []any{-1}, []any{1, 2, 3}, []any{"__LITMUS_NAN__"}, []any{0, 0}}
	case strings.HasPrefix(pt, "number"):
		return []any{0, -1, 1, 0.5, -0.5, "__LITMUS_NAN__", "__LITMUS_INF__", "__LITMUS_NEG_INF__", 9007199254740991}
	case strings.HasPrefix(pt, "string"):
		return []any{"", " ", "0", "-1", "hello", "   trimmed  ", "🚀🔥", "مرحبا", "a/b/../c", strings.Repeat("x", 128)}
	case strings.HasPrefix(pt, "boolean"):
		return []any{false, true}
	default:
		return []any{nil, "", 0, -1, []any{}, map[string]any{}, "__LITMUS_UNDEF__"}
	}
}

func benignValueForType(pt string) any {
	switch {
	case strings.Contains(pt, "[]") || strings.HasPrefix(pt, "array<"):
		if strings.Contains(pt, "string") {
			return []any{"alpha", "beta"}
		}
		return []any{1, 2, 3}
	case strings.HasPrefix(pt, "number"):
		return 10
	case strings.HasPrefix(pt, "string"):
		return "valid"
	case strings.HasPrefix(pt, "boolean"):
		return true
	default:
		return map[string]any{}
	}
}

func fetchLLMInputs(ctx context.Context, provider llm.Provider, fn lang.SymbolInfo, count int) [][]any {
	prompt := fmt.Sprintf("Generate %d adversarial edge-case argument tuples as a JSON array of arrays for TypeScript function `%s%s`. Return ONLY a JSON array.", count, fn.Name, fn.Signature)
	resp, err := provider.Complete(ctx, llm.CompletionRequest{
		Tier:      llm.TierFast,
		System:    "Output only valid JSON array of argument arrays for differential fuzzing.",
		Messages:  []llm.Message{{Role: "user", Content: prompt}},
		MaxTokens: 500,
	})
	if err != nil {
		if errors.Is(err, llm.ErrBudgetExceeded) {
			return nil
		}
		return nil
	}
	s := strings.TrimSpace(resp.Content)
	if i := strings.IndexByte(s, '['); i >= 0 {
		if j := strings.LastIndexByte(s, ']'); j > i {
			s = s[i : j+1]
		}
	}
	var parsed [][]any
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return nil
	}
	return parsed
}

func overlapsLines(start, end int, lines []int) bool {
	for _, ln := range lines {
		if ln >= start && ln <= end {
			return true
		}
	}
	return false
}

func isDegenerateNumeric(v string) bool {
	return v == "NaN" || v == "Infinity" || v == "-Infinity"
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

func cloneSlice(s []any) []any {
	out := make([]any, len(s))
	copy(out, s)
	return out
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func formatArgsList(args []any) string {
	parts := make([]string, 0, len(args))
	for _, a := range args {
		switch a {
		case "__LITMUS_NAN__":
			parts = append(parts, "NaN")
		case "__LITMUS_INF__":
			parts = append(parts, "Infinity")
		case "__LITMUS_NEG_INF__":
			parts = append(parts, "-Infinity")
		case "__LITMUS_UNDEF__":
			parts = append(parts, "undefined")
		default:
			parts = append(parts, mustJSON(a))
		}
	}
	return strings.Join(parts, ", ")
}
