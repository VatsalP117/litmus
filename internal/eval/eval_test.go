package eval_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/eval"
)

func TestPhase4OfflineEvalSuiteScorecard(t *testing.T) {
	suitePath, err := filepath.Abs(filepath.Join("..", "..", "evals", "suite.json"))
	if err != nil {
		t.Fatal(err)
	}

	sc, err := eval.RunSuite(context.Background(), suitePath)
	if err != nil {
		t.Fatalf("RunSuite error: %v", err)
	}

	if sc.TrapsTotal != 5 {
		t.Fatalf("expected 5 traps in suite, got %d", sc.TrapsTotal)
	}
	for _, r := range sc.Results {
		if !r.Passed {
			t.Errorf("trap %q failed: %s (findings=%+v)", r.ID, r.FailureReason, r.Findings)
		}
	}
	if sc.TrapsPassed != sc.TrapsTotal {
		t.Fatalf("expected all %d traps to pass, got %d/%d", sc.TrapsTotal, sc.TrapsPassed, sc.TrapsTotal)
	}
	if sc.Recall != 1.0 || sc.Precision != 1.0 {
		t.Fatalf("expected 100%% recall and precision on synthetic suite, got recall=%.2f precision=%.2f (TP=%d FP=%d FN=%d)",
			sc.Recall, sc.Precision, sc.TP, sc.FP, sc.FN)
	}

	md := eval.RenderMarkdown(sc)
	for _, id := range []string{"missing-auth", "clean-pr", "weak-test-mutation", "edge-case-difffuzz", "clean-merge-openpr"} {
		if !strings.Contains(md, id) {
			t.Fatalf("expected trap %q in markdown scorecard:\n%s", id, md)
		}
	}
}
