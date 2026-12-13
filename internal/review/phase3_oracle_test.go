package review

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// scriptedModel stands in for the LLM. For killing tests it answers with
// whichever candidate test is next, so the oracle can check that only a
// test verified by execution is attached. Test scaffolding only.
type scriptedModel struct {
	mu        sync.Mutex
	killTests []string
	calls     map[string]int
}

func (m *scriptedModel) Name() string { return "scripted" }

func (m *scriptedModel) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls = map[string]int{}
	}
	m.calls[req.Purpose]++
	text := `{"verdict":"keep","reason":"stands"}`
	switch req.Purpose {
	case "mutation-killtest":
		prompt := req.Messages[0].Content
		if !strings.Contains(prompt, "total >= 100") || !strings.Contains(prompt, `"../src/pricing"`) {
			return nil, &llm.APIError{Provider: "scripted", StatusCode: 400, Body: "prompt lacks the mutant or import path"}
		}
		text = "```ts\n" + m.killTests[0] + "```"
		m.killTests = m.killTests[1:]
	case "difffuzz-inputs":
		text = `[[{"subtotal": 100, "items": 1}]]`
	}
	return &llm.CompletionResponse{Content: text, Model: "claude-sonnet-4-6",
		Usage: llm.Usage{InputTokens: 800, OutputTokens: 120}}, nil
}

const killingTest = `import assert from "node:assert/strict";
import { test } from "node:test";
import { orderTotal } from "../src/pricing";

test("the bulk discount starts at exactly $100", () => {
  assert.equal(orderTotal({ subtotal: 100, items: 1 }), 90);
});
`

func TestPhase3OracleSurvivingMutant(t *testing.T) {
	requireTSPlugin(t)
	repo, m := materializeOverlayTrap(t, "weak-tests")
	model := &scriptedModel{killTests: []string{killingTest}}
	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "main", Head: "pr", MergeBase: true, Provider: model, Log: testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep := res.Report
	var got []core.Finding
	for _, f := range rep.Findings {
		if f.Analyzer == "mutation" {
			got = append(got, f)
		}
	}
	want := m.Expect.Kept[0]
	if len(got) != 1 {
		t.Fatalf("mutation findings = %+v (summary %v)", got, rep.SummaryLines)
	}
	f := got[0]
	if f.Grade != core.GradeProven || f.File != want.File || f.StartLine != want.Line || !strings.Contains(f.ID, want.Kind) {
		t.Fatalf("finding: %+v", f)
	}
	if !strings.Contains(f.Proof, "`>=` → `>`") {
		t.Errorf("proof lacks the mutation: %s", f.Proof)
	}
	if f.Suggestion != killingTest || !strings.Contains(f.Body, "verified") {
		t.Fatalf("verified killing test not attached:\nbody: %s\nsuggestion: %q", f.Body, f.Suggestion)
	}
	if rep.Stats.MutantsSurvived != 1 || rep.Stats.MutantsTested < 2 {
		t.Errorf("stats: %+v", rep.Stats)
	}
	if model.calls["mutation-killtest"] != 1 {
		t.Errorf("killtest calls: %v", model.calls)
	}
	// The difffuzz pass ran on the same PR without reporting the intended
	// behavior change (100 -> 90) as a regression.
	for _, f := range rep.Findings {
		if f.Analyzer == "difffuzz" {
			t.Errorf("unexpected difffuzz finding: %+v", f)
		}
	}
	assertRepoUntouched(t, repo)
}

func TestPhase3UnverifiedKillingTestIsNotAttached(t *testing.T) {
	requireTSPlugin(t)
	repo, _ := materializeOverlayTrap(t, "weak-tests")
	// Passes on HEAD but does not kill the mutant (checks a $250 order again).
	weak := strings.ReplaceAll(strings.ReplaceAll(killingTest, "100", "250"), "90", "225")
	model := &scriptedModel{killTests: []string{weak}}
	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "main", Head: "pr", MergeBase: true, Provider: model, Log: testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	var f *core.Finding
	for i := range res.Report.Findings {
		if res.Report.Findings[i].Analyzer == "mutation" {
			f = &res.Report.Findings[i]
		}
	}
	if f == nil || f.Grade != core.GradeProven || f.Suggestion != "" {
		t.Fatalf("want the PROVEN survivor without a suggestion, got %+v", f)
	}
	data, _ := os.ReadFile(res.TracePath)
	if !strings.Contains(string(data), "does not kill the mutant") {
		t.Error("trace does not record why the generated test was rejected")
	}
}

func TestPhase3OracleShrunkCrash(t *testing.T) {
	requireTSPlugin(t)
	repo, m := materializeOverlayTrap(t, "edge-crash")
	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "main", Head: "pr", MergeBase: true, NoLLM: true, Log: testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []core.Finding
	for _, f := range res.Report.Findings {
		if f.Analyzer == "difffuzz" {
			got = append(got, f)
		}
	}
	want := m.Expect.Kept[0]
	if len(got) != 1 {
		t.Fatalf("difffuzz findings = %+v (summary %v)", got, res.Report.SummaryLines)
	}
	f := got[0]
	if f.Grade != core.GradeProven || f.File != want.File || f.StartLine != want.Line {
		t.Fatalf("finding: %+v", f)
	}
	ce, errName := want.Counterexample, want.Error
	if !strings.Contains(f.Title, ce) || !strings.Contains(f.Title, errName) || !strings.Contains(f.Proof, "counterexample: "+ce) {
		t.Errorf("counterexample not minimal or missing:\ntitle: %s\nproof: %s", f.Title, f.Proof)
	}
	if !strings.Contains(f.Body, "Shrunk from") {
		t.Errorf("body does not show the original failing input: %s", f.Body)
	}
	if !strings.Contains(f.Proof, "base: ok") || !strings.Contains(f.Proof, "head: throws RangeError") {
		t.Errorf("proof: %s", f.Proof)
	}
	if res.Report.Stats.FuzzInputsRun == 0 {
		t.Errorf("stats: %+v", res.Report.Stats)
	}
	assertRepoUntouched(t, repo)
}

func assertRepoUntouched(t *testing.T, repo string) {
	t.Helper()
	out, _ := exec.Command("git", "-C", repo, "status", "--porcelain=v1", "--untracked-files=all").Output()
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" && !strings.Contains(l, ".litmus/") {
			t.Errorf("user working tree changed: %q", l)
		}
	}
	wts, _ := exec.Command("git", "-C", repo, "worktree", "list").Output()
	if n := strings.Count(strings.TrimSpace(string(wts)), "\n"); n != 0 {
		t.Errorf("worktrees left behind:\n%s", wts)
	}
}
