package mutation

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/difffuzz"
	"github.com/vatsalpatel/litmus/internal/lang"
)

// Divergence is an input on which a mutant behaves differently from HEAD:
// concrete evidence that the mutated line matters and that no test pins it.
type Divergence struct {
	Function string
	Call     string // the call, in the target language's syntax
	Head     string
	Mutant   string
}

// Equivalence is the outcome of differentially fuzzing HEAD against a mutant.
type Equivalence struct {
	Checked    bool // false: could not judge (no pure exported function, harness failed, ...)
	Reason     string
	Inputs     int
	Divergence *Divergence // nil with Checked: no input tells them apart
}

// minInputs is how many inputs must run on both sides to call a mutant
// equivalent.
const minInputs = 8

// equivalenceInputs is how many inputs the check asks for. Calling a mutant
// equivalent drops a finding, so it needs far more evidence than looking for
// a crash does; the calls are pure and share one process, so they are cheap.
const equivalenceInputs = 300

// CheckEquivalence runs the mutant's enclosing function on HEAD and on the
// mutant with the same type-directed inputs (seeded with the function's own
// constants). Only pure exported functions are run: fuzzing code with side
// effects is not safe. A mutant that no input distinguishes is likely
// equivalent (no test could kill it), so reporting it would be noise.
func CheckEquivalence(ctx context.Context, rc *analyzer.ReviewContext, head string, m lang.Mutant, inputs int, timeout time.Duration) Equivalence {
	fz, ok := rc.Lang.(lang.Fuzzer)
	if !ok {
		return Equivalence{Reason: "adapter cannot fuzz"}
	}
	wt, err := rc.Worktrees.Acquire(ctx, head)
	if err != nil {
		return Equivalence{Reason: err.Error()}
	}
	defer wt.Release()

	syms, err := rc.Lang.Symbols(ctx, lang.SymbolsRequest{RepoRoot: wt.Dir, ChangedFiles: []string{m.File}})
	if err != nil {
		return Equivalence{Reason: "symbols: " + err.Error()}
	}
	var fn *lang.SymbolInfo
	for i, s := range syms.Symbols {
		if s.File == m.File && s.Kind == "function" && s.StartLine <= m.Line && m.Line <= s.EndLine {
			fn = &syms.Symbols[i]
		}
	}
	switch {
	case fn == nil:
		return Equivalence{Reason: "mutated line is not inside a top-level function"}
	case !fn.Exported:
		return Equivalence{Reason: fmt.Sprintf("%s is not exported", fn.Name)}
	case !fn.PureHint:
		return Equivalence{Reason: fmt.Sprintf("%s's module does I/O; not fuzzed", fn.Name)}
	}
	req := lang.FuzzRequest{Worktree: wt.Dir, File: m.File, Function: fn.Name, Count: inputs}
	seeds, err := fz.FuzzSeeds(ctx, req)
	if err != nil {
		return Equivalence{Reason: "fuzz seeds: " + err.Error()}
	}
	req.Inputs = seeds.Inputs
	code, err := fz.FuzzHarness(ctx, req)
	if err != nil {
		return Equivalence{Reason: "fuzz harness: " + err.Error()}
	}
	run := func() ([]lang.FuzzOutcome, error) {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		res, err := rc.Lang.ExecSnippet(rctx, wt.Dir, code)
		if err != nil {
			return nil, err
		}
		if res.TimedOut {
			return nil, fmt.Errorf("harness timed out")
		}
		return lang.ParseFuzzOutput(res.Stdout)
	}
	before, err := run()
	if err != nil {
		return Equivalence{Reason: "head: " + err.Error()}
	}
	after, err := withMutant(wt.Dir, m, run)
	if err != nil {
		return Equivalence{Reason: "mutant: " + err.Error()}
	}
	byI := map[int]lang.FuzzOutcome{}
	for _, o := range after {
		byI[o.I] = o
	}
	compared := 0
	var example *Divergence // the shortest call reads best in a comment
	for _, h := range before {
		mu, ok := byI[h.I]
		if !ok {
			continue
		}
		compared++
		if !sameOutcome(h, mu) {
			if example == nil || len(h.Display) < len(example.Call) {
				example = &Divergence{Function: fn.Name, Call: h.Display, Head: describe(h), Mutant: describe(mu)}
			}
		}
	}
	if example != nil {
		return Equivalence{Checked: true, Inputs: compared, Divergence: example}
	}
	if compared < minInputs {
		return Equivalence{Reason: fmt.Sprintf("only %d input(s) ran on both sides", compared), Inputs: compared}
	}
	return Equivalence{Checked: true, Inputs: compared}
}

func sameOutcome(a, b lang.FuzzOutcome) bool {
	if a.OK != b.OK {
		return false
	}
	if a.OK {
		return bytes.Equal(plainZero(a.Value), plainZero(b.Value))
	}
	return a.Error != nil && b.Error != nil && a.Error.Name == b.Error.Name && a.Error.Message == b.Error.Message
}

// plainZero reads -0 as 0: `a > b ? a : b` and its `>=` mutant differ on
// (-0, 0), which is no reason to ask for a test.
func plainZero(v []byte) []byte {
	return bytes.ReplaceAll(bytes.TrimSpace(v), []byte(`{"$litmus":"-0"}`), []byte("0"))
}

func describe(o lang.FuzzOutcome) string {
	if !o.OK {
		if o.Error != nil {
			return fmt.Sprintf("throws %s: %s", o.Error.Name, oneLine(o.Error.Message))
		}
		return "throws"
	}
	return "returns " + difffuzz.DisplayValue(o.Value)
}
