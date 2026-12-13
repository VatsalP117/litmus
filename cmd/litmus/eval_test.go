package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/eval"
)

// TestPhase4OracleEval is the Phase 4 acceptance oracle: `litmus eval` runs
// the synthetic suite end to end through the real review pipeline and writes
// a JSON + Markdown scorecard, and a second run reproduces it (same
// fingerprint, identical apart from cost and latency).
func TestPhase4OracleEval(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the full synthetic suite twice")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := os.Stat(filepath.Join(root, "plugins", "lang-ts", "dist", "index.js")); err != nil {
		t.Skip("plugins/lang-ts not built")
	}
	t.Setenv("LITMUS_LANG_TS", filepath.Join(root, "plugins", "lang-ts", "dist", "index.js"))

	run := func() (*eval.Scorecard, string, string) {
		out := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := evalMain([]string{"--suite", filepath.Join(root, "evals"), "--kind", "synthetic", "--no-llm",
			"--strict", "--out", out}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("litmus eval exit %d\nstderr:\n%s\nstdout:\n%s", code, stderr.String(), stdout.String())
		}
		data, err := os.ReadFile(filepath.Join(out, "scorecard.json"))
		if err != nil {
			t.Fatal(err)
		}
		var sc eval.Scorecard
		if err := json.Unmarshal(data, &sc); err != nil {
			t.Fatal(err)
		}
		md, err := os.ReadFile(filepath.Join(out, "scorecard.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "# Litmus eval scorecard") {
			t.Errorf("stdout lacks the scorecard")
		}
		for _, c := range sc.Cases {
			if _, err := os.Stat(filepath.Join(out, c.TracePath)); err != nil {
				t.Errorf("%s: trace missing: %v", c.Name, err)
			}
		}
		return &sc, string(md), stable(t, data)
	}

	sc, md, stable1 := run()
	syn := sc.Summary["synthetic"]
	if syn.Scored < 9 || syn.Errors != 0 || syn.Missed != 0 || syn.Recall == nil || *syn.Recall != 1 {
		t.Errorf("synthetic recall: %+v", syn)
	}
	if syn.CleanCases < 4 || syn.CleanSilent != syn.CleanCases {
		t.Errorf("clean PRs got comments: %d/%d silent", syn.CleanSilent, syn.CleanCases)
	}
	// With the LLM off the Skeptic cannot drop missing-auth's /health
	// exception: the only false positive, and it is reported as such.
	if syn.FalsePos != 1 {
		t.Errorf("false positives = %d, want 1 (/health, Skeptic off)", syn.FalsePos)
	}
	for _, s := range []string{"## Summary", "| synthetic | ", "## By analyzer", "| difffuzz |", "| invariants |",
		"| mutation |", "| openpr |", "health.ts", "Skeptic should have dropped"} {
		if !strings.Contains(md, s) {
			t.Errorf("scorecard.md lacks %q", s)
		}
	}

	sc2, _, stable2 := run()
	if sc.Fingerprint != sc2.Fingerprint {
		t.Errorf("fingerprint changed between runs: %s vs %s", sc.Fingerprint, sc2.Fingerprint)
	}
	if stable1 != stable2 {
		t.Errorf("scorecards differ beyond cost/latency:\n%s\n---\n%s", stable1, stable2)
	}
}

// stable drops the run-dependent fields (latency, cost) from scorecard JSON.
func stable(t *testing.T, data []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	var strip func(any)
	strip = func(x any) {
		switch x := x.(type) {
		case map[string]any:
			for k, val := range x {
				if strings.Contains(k, "latency") || strings.Contains(k, "cost_usd") {
					delete(x, k)
					continue
				}
				strip(val)
			}
		case []any:
			for _, e := range x {
				strip(e)
			}
		}
	}
	strip(v)
	b, _ := json.MarshalIndent(v, "", " ")
	return string(b)
}
