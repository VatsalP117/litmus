package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/evalcase"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/review"
	"github.com/vatsalpatel/litmus/internal/verifier"
)

func f(id, an, file string, start, end int, g core.EvidenceGrade) core.Finding {
	return core.Finding{ID: id, Analyzer: an, File: file, StartLine: start, EndLine: end, Grade: g, Severity: core.SeverityHigh}
}

func TestScoreCase(t *testing.T) {
	exp := []evalcase.Expectation{
		{File: "a.ts", Line: 10, Analyzer: "mutation", Grade: "PROVEN"},
		{File: "b.ts", Line: 20, EndLine: 22},
		{File: "c.ts"}, // anywhere in the file
	}
	for _, tc := range []struct {
		name     string
		findings []core.Finding
		dropped  []string
		want     Score
		matched  []bool
	}{
		{"nothing reported", nil, nil, Score{Expected: 3, Missed: 3}, []bool{false, false, false}},
		{"exact hits", []core.Finding{
			f("1", "mutation", "a.ts", 10, 10, core.GradeProven),
			f("2", "difffuzz", "b.ts", 21, 21, core.GradeProven),
			f("3", "invariants", "c.ts", 99, 99, core.GradeObserved),
		}, nil, Score{Expected: 3, Caught: 3, Findings: 3, Correct: 3}, []bool{true, true, true}},
		{"within tolerance", []core.Finding{
			f("1", "mutation", "a.ts", 13, 13, core.GradeProven),
			f("2", "x", "b.ts", 15, 17, core.GradeInferred), // range ends 3 before 20
		}, nil, Score{Expected: 3, Caught: 2, Missed: 1, Findings: 2, Correct: 2}, []bool{true, true, false}},
		{"outside tolerance, wrong analyzer, wrong grade", []core.Finding{
			f("1", "mutation", "a.ts", 14, 14, core.GradeProven),
			f("2", "difffuzz", "a.ts", 10, 10, core.GradeProven),
			f("3", "mutation", "a.ts", 10, 10, core.GradeObserved),
		}, nil, Score{Expected: 3, Missed: 3, Findings: 3, FalsePos: 3}, []bool{false, false, false}},
		{"two accurate comments on one bug are not false positives", []core.Finding{
			f("1", "mutation", "a.ts", 10, 10, core.GradeProven),
			f("2", "mutation", "a.ts", 11, 11, core.GradeProven),
		}, nil, Score{Expected: 3, Caught: 1, Missed: 2, Findings: 2, Correct: 2}, []bool{true, false, false}},
		{"skeptic should have dropped", []core.Finding{
			f("1", "invariants", "health.ts", 4, 4, core.GradeObserved),
		}, []string{"health.ts"}, Score{Expected: 3, Missed: 3, Findings: 1, FalsePos: 1}, []bool{false, false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ers, frs := ScoreCase(exp, tc.dropped, tc.findings, nil, DefaultTolerance)
			if s != tc.want {
				t.Fatalf("score = %+v, want %+v", s, tc.want)
			}
			for i, er := range ers {
				if er.Matched != tc.matched[i] {
					t.Errorf("expectation %d matched = %v", i, er.Matched)
				}
			}
			for _, fr := range frs {
				if !fr.Correct && fr.Reason == "" {
					t.Errorf("false positive %s has no reason", fr.ID)
				}
			}
		})
	}
	// The nearest finding satisfies an expectation.
	_, ers, _ := ScoreCase(exp[:1], nil, []core.Finding{
		f("far", "mutation", "a.ts", 13, 13, core.GradeProven),
		f("near", "mutation", "a.ts", 9, 9, core.GradeProven),
	}, nil, DefaultTolerance)
	if ers[0].FindingID != "near" {
		t.Errorf("matched %s, want near", ers[0].FindingID)
	}
	// Clean case: every finding is a false positive.
	s, _, frs := ScoreCase(nil, nil, []core.Finding{f("1", "m", "a.ts", 1, 1, core.GradeProven)}, []string{"1"}, 3)
	if s.FalsePos != 1 || s.Recall() != nil || *s.Precision() != 0 || !frs[0].Unverified {
		t.Errorf("clean score = %+v %+v", s, frs)
	}
}

func TestPercentile(t *testing.T) {
	v := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if p := percentile(v, 0.5); p != 5 {
		t.Errorf("p50 = %d", p)
	}
	if p := percentile(v, 0.95); p != 10 {
		t.Errorf("p95 = %d", p)
	}
	if p := percentile(nil, 0.5); p != 0 {
		t.Errorf("empty p50 = %d", p)
	}
}

func writeCase(t *testing.T, dir, name, manifest string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, body := range files {
		p := filepath.Join(dir, name, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name, "trap.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeSuite has a bug case, a clean case, an unavailable replay and a case
// whose review errors.
func fakeSuite(t *testing.T) string {
	dir := t.TempDir()
	files := map[string]string{"base/src/a.ts": "export const a = 1;\n", "pr/src/a.ts": "export const a = 2;\n"}
	writeCase(t, dir, "bug", `{"name":"bug","description":"d","base":"base","pr":"pr",
		"expect":{"kept":[{"file":"src/a.ts","line":1,"analyzer":"mutation"}]}}`, files)
	writeCase(t, dir, "clean", `{"name":"clean","description":"d","base":"base","pr":"pr","expect":{"kept":[]}}`, files)
	writeCase(t, dir, "broken", `{"name":"broken","description":"d","base":"base","pr":"pr",
		"expect":{"kept":[{"file":"src/a.ts"}]}}`, files)
	sha := strings.Repeat("c", 40)
	writeCase(t, dir, "gone", `{"name":"gone","description":"d","source":{"repo":"https://example.invalid/r","base":"`+sha+`","head":"`+sha+`"},"expect":{"kept":[]}}`, nil)
	return dir
}

func fakeReview(ctx context.Context, o review.Options) (*review.Result, error) {
	// Each case is a real materialized repo on branch pr.
	out, err := exec.Command("git", "-C", o.RepoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "pr" || o.Base != "main" || o.Head != "pr" || !o.MergeBase || !o.NoLLM {
		return nil, errors.New("unexpected review options")
	}
	// The case's temp dir is litmus-eval-<name>-<random>.
	name := strings.TrimPrefix(filepath.Base(filepath.Dir(o.RepoDir)), "litmus-eval-")
	name = name[:strings.LastIndex(name, "-")]
	rep := &core.ReviewReport{}
	switch name {
	case "bug":
		rep.Findings = []core.Finding{
			f("m1", "mutation", "src/a.ts", 1, 1, core.GradeProven),
			f("i1", "invariants", "src/b.ts", 3, 3, core.GradeObserved),
		}
		rep.UnverifiedIDs = []string{"i1"}
		rep.Stats.TotalCostUSD = 0.01
	case "clean":
	case "broken":
		return nil, errors.New("plugin exploded in " + o.RepoDir)
	}
	return &review.Result{Report: rep, Rejections: []verifier.Rejection{}}, nil
}

func TestRunScoresSuite(t *testing.T) {
	suite := fakeSuite(t)
	out := t.TempDir()
	opt := Options{Suite: suite, OutDir: out, CacheDir: t.TempDir(), Offline: true, NoLLM: true, Version: "test",
		RunReview: fakeReview}
	sc, err := Run(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]CaseResult{}
	for _, c := range sc.Cases {
		byName[c.Name] = c
	}
	if c := byName["gone"]; c.Status != StatusSkipped {
		t.Errorf("unavailable replay: %+v", c)
	}
	if c := byName["broken"]; c.Status != StatusError || c.Score.Missed != 1 || strings.Contains(c.Error, os.TempDir()) {
		t.Errorf("broken case: %+v", c)
	}
	if c := byName["bug"]; c.Score != (Score{Expected: 1, Caught: 1, Findings: 2, Correct: 1, FalsePos: 1}) || c.Unverified != 1 {
		t.Errorf("bug case: %+v", c)
	}
	all := sc.Summary["all"]
	if all.Cases != 4 || all.Scored != 3 || all.Skipped != 1 || all.Errors != 1 {
		t.Errorf("all = %+v", all)
	}
	// Clean cases: "clean" is silent; "gone" is skipped and not counted.
	if *all.Recall != 0.5 || *all.Precision != 0.5 || all.CleanCases != 1 || all.CleanSilent != 1 {
		t.Errorf("all metrics = %+v recall %v precision %v", all, *all.Recall, *all.Precision)
	}
	if sc.Summary["replay"].Skipped != 1 || sc.Summary["synthetic"].Cases != 3 {
		t.Errorf("per-kind summary = %+v", sc.Summary)
	}
	var mut *AnalyzerMetrics
	for i := range sc.ByAnalyzer {
		if sc.ByAnalyzer[i].Analyzer == "mutation" {
			mut = &sc.ByAnalyzer[i]
		}
	}
	if mut == nil || mut.Caught != 1 || mut.Expected != 1 || *mut.Precision != 1 {
		t.Errorf("mutation metrics = %+v", mut)
	}

	// Reproducible: a second run has the same fingerprint, and the JSON is
	// identical once the non-deterministic fields are zeroed.
	sc2, err := Run(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if sc.Fingerprint != sc2.Fingerprint || len(sc.Fingerprint) != 16 {
		t.Errorf("fingerprints %s vs %s", sc.Fingerprint, sc2.Fingerprint)
	}
	if a, b := stableJSON(t, sc), stableJSON(t, sc2); a != b {
		t.Errorf("scorecards differ:\n%s\n%s", a, b)
	}

	jsonPath, mdPath, err := sc.WriteFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	var back Scorecard
	data, _ := os.ReadFile(jsonPath)
	if err := json.Unmarshal(data, &back); err != nil || back.Schema != SchemaVersion || len(back.Cases) != 4 {
		t.Fatalf("scorecard.json: %v %+v", err, back.Schema)
	}
	md, _ := os.ReadFile(mdPath)
	for _, s := range []string{"# Litmus eval scorecard", "## Summary", "| synthetic |", "## By analyzer", "| mutation | 1 / 1 | 100% |",
		"## Cases", "| clean (clean) | synthetic | ok |", "false positive: `src/b.ts:3`", "### broken", "plugin exploded", sc.Fingerprint} {
		if !strings.Contains(string(md), s) {
			t.Errorf("markdown lacks %q:\n%s", s, md)
		}
	}
}

func stableJSON(t *testing.T, sc *Scorecard) string {
	t.Helper()
	cp := *sc
	cp.Cases = append([]CaseResult(nil), sc.Cases...)
	for i := range cp.Cases {
		cp.Cases[i].LatencyMS, cp.Cases[i].CostUSD = 0, 0
	}
	cp.Summary = map[string]Metrics{}
	for k, m := range sc.Summary {
		m.AvgLatencyMS, m.P50LatencyMS, m.P95LatencyMS, m.AvgCostUSD, m.TotalCostUSD = 0, 0, 0, 0, 0
		cp.Summary[k] = m
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", " ")
	if err := enc.Encode(cp); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Running cases concurrently must not change the scorecard: same cases, same
// order, same fingerprint as a sequential run.
func TestRunParallelMatchesSequential(t *testing.T) {
	suite, cache := fakeSuite(t), t.TempDir()
	run := func(parallel int) *Scorecard {
		t.Helper()
		sc, err := Run(context.Background(), Options{Suite: suite, CacheDir: cache, Offline: true, NoLLM: true,
			Version: "test", RunReview: fakeReview, Parallel: parallel})
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	seq := run(1)
	for _, p := range []int{0, 2, 16} {
		par := run(p)
		if par.Fingerprint != seq.Fingerprint || len(par.Cases) != len(seq.Cases) {
			t.Fatalf("parallel %d: fingerprint %s vs %s, %d vs %d cases", p, par.Fingerprint, seq.Fingerprint, len(par.Cases), len(seq.Cases))
		}
		for i := range seq.Cases {
			if par.Cases[i].Name != seq.Cases[i].Name {
				t.Errorf("parallel %d: case %d is %s, want %s", p, i, par.Cases[i].Name, seq.Cases[i].Name)
			}
		}
	}
}

func TestRunFilters(t *testing.T) {
	suite := fakeSuite(t)
	opt := Options{Suite: suite, CacheDir: t.TempDir(), Offline: true, NoLLM: true, RunReview: fakeReview}
	opt.Cases = []string{"clean"}
	sc, err := Run(context.Background(), opt)
	if err != nil || len(sc.Cases) != 1 || sc.Cases[0].Name != "clean" {
		t.Fatalf("filter by name: %v %+v", err, sc)
	}
	opt.Cases, opt.Kind = nil, "replay"
	sc, err = Run(context.Background(), opt)
	if err != nil || len(sc.Cases) != 1 || sc.Cases[0].Name != "gone" {
		t.Fatalf("filter by kind: %v %+v", err, sc)
	}
	opt.Kind = ""
	opt.Cases = []string{"nope"}
	if _, err := Run(context.Background(), opt); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("unknown case: %v", err)
	}
	opt.Cases, opt.Kind = nil, "weird"
	if _, err := Run(context.Background(), opt); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

// fixedLLM answers every call with the same text.
type fixedLLM struct{ answer string }

func (fixedLLM) Name() string                  { return "fixed" }
func (fixedLLM) ModelFor(llm.ModelTier) string { return "claude-haiku-4-5" } // priced, so the budget allows it
func (m fixedLLM) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	if req.Tier != llm.TierStrong || len(req.Tools) != 0 || !strings.Contains(req.Messages[0].Content, "src/a.ts") {
		return nil, errors.New("unexpected baseline request")
	}
	return &llm.CompletionResponse{Content: m.answer, Model: "fixed"}, nil
}

func TestRunBaseline(t *testing.T) {
	suite := fakeSuite(t)
	answer := `{"findings":[{"file":"src/a.ts","start_line":1,"end_line":1,"severity":"high","title":"changed constant"},
		{"file":"src/elsewhere.ts","start_line":3,"severity":"low","title":"not in the diff"}]}`
	opt := Options{Suite: suite, Cases: []string{"bug", "clean"}, CacheDir: t.TempDir(), Offline: true, Version: "test",
		Baseline: true, ReviewTemplate: review.Options{Provider: fixedLLM{answer}}}
	sc, err := Run(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if sc.Settings.LLM != "baseline" {
		t.Fatalf("settings = %+v", sc.Settings)
	}
	for _, c := range sc.Cases {
		if c.Status != StatusOK || c.Score.Findings != 1 {
			t.Fatalf("%s: status %s err %q findings %+v", c.Name, c.Status, c.Error, c.Findings)
		}
		if c.Findings[0].Analyzer != BaselineAnalyzer || c.Findings[0].Grade != core.GradeInferred.String() {
			t.Fatalf("%s: finding %+v", c.Name, c.Findings[0])
		}
		switch c.Name {
		case "bug": // expectation names analyzer "mutation"; baseline matches on location only
			if c.Score.Caught != 1 || c.Score.FalsePos != 0 {
				t.Fatalf("bug score %+v", c.Score)
			}
		case "clean":
			if c.Score.FalsePos != 1 {
				t.Fatalf("clean score %+v", c.Score)
			}
		}
	}
	if _, err := Run(context.Background(), Options{Suite: suite, Baseline: true, NoLLM: true}); err == nil {
		t.Fatal("baseline with --no-llm must be refused")
	}
}

// An LLM run whose provider calls failed must not be scored as a clean success.
func TestRunMarksDegradedLLMRunsAsErrors(t *testing.T) {
	suite := fakeSuite(t)
	degraded := func(ctx context.Context, o review.Options) (*review.Result, error) {
		rep := &core.ReviewReport{}
		if !o.NoLLM {
			rep.Stats.LLMErrors, rep.Stats.LLMFirstError = 3, "HTTP 429: usage limit"
		}
		return &review.Result{Report: rep}, nil
	}
	for _, noLLM := range []bool{false, true} {
		sc, err := Run(context.Background(), Options{Suite: suite, CacheDir: t.TempDir(), Offline: true,
			NoLLM: noLLM, Cases: []string{"clean"}, RunReview: degraded})
		if err != nil {
			t.Fatal(err)
		}
		c := sc.Cases[0]
		if noLLM && c.Status != StatusOK {
			t.Errorf("no-llm run: %+v", c)
		}
		if !noLLM && (c.Status != StatusError || !strings.Contains(c.Error, "3 LLM call(s) failed") || !strings.Contains(c.Error, "429")) {
			t.Errorf("degraded LLM run: %+v", c)
		}
	}
}
